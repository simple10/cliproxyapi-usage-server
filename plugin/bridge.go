package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The bridge puts web pages inside the proxy's management panel: the usage
// server's dashboard, and any extra panels set in the config. For each page
// it registers:
//
//   - a resource page (the panel shows it in an iframe). The proxy does not
//     authenticate resource pages, so a server's page must hold no data.
//   - GET and POST management routes. The proxy checks the management key on
//     these before calling us, then we forward to that page's server with its
//     own bridge token and a short timeout.
//
// If a server is down or slow, its routes return 502/504. Nothing else in the
// proxy is affected.
//
// The proxy asks for the routes again after every config reload (after
// plugin.reconfigure), so a new or changed panel needs no proxy restart.

const (
	apiRoute       = "/usage-server/api"
	dashboardRoute = "/dashboard"
	usageHeader    = "X-Usage-Bridge-Token"
	panelHeader    = "X-Bridge-Token"
	managementBase = "/v0/management"
	resourceBase   = "/v0/resource/plugins/"
	maxBodyBytes   = 32 << 20
)

// panelPage and panelAPI are the routes of one extra panel. The host drops a
// trailing "/" from resource paths and then matches them exactly, so the page
// path has none.
func panelPage(id string) string { return "/panels/" + id }
func panelAPI(id string) string  { return "/usage-server/panels/" + id + "/api" }

type bridge struct {
	name   string // used in error messages
	base   string
	token  string
	header string // the header that carries token
	client *http.Client
	tmo    time.Duration
}

func newBridge(name, base, token, header string, timeout time.Duration) *bridge {
	return &bridge{
		name:   name,
		base:   base,
		token:  token,
		header: header,
		tmo:    timeout,
		client: &http.Client{
			Timeout: timeout,
			// Never follow redirects to somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type route struct {
	Method      string `json:"Method,omitempty"`
	Path        string `json:"Path"`
	Menu        string `json:"Menu,omitempty"`
	Description string `json:"Description,omitempty"`
}

type managementRegistration struct {
	Routes    []route `json:"routes,omitempty"`
	Resources []route `json:"resources,omitempty"`
}

// routeTable maps each exact route to the one bridge that serves it. It is
// built from the config on every change and published as one atomic value,
// so a request never sees routes from one config and bridges from another.
type routeTable struct {
	reg   managementRegistration
	pages map[string]*bridge // resource path below /v0/resource/plugins/<id>
	apis  map[string]*bridge // management path below /v0/management
}

// buildRoutes returns nil when there is nothing to register.
func buildRoutes(cfg Config) *routeTable {
	if !cfg.Enabled {
		return nil
	}
	t := &routeTable{pages: map[string]*bridge{}, apis: map[string]*bridge{}}
	if cfg.ServerURL != "" {
		b := newBridge("usage server", cfg.ServerURL, cfg.BridgeToken, usageHeader, ms(cfg.BridgeTimeoutMS))
		t.add(dashboardRoute, apiRoute, cfg.MenuLabel, "Token usage and estimated cost by key, upstream, model and session.", b)
	}
	for _, p := range cfg.Panels {
		b := newBridge(p.ID, p.ServerURL, p.BridgeToken, panelHeader, ms(p.TimeoutMS))
		t.add(panelPage(p.ID), panelAPI(p.ID), p.MenuLabel, "", b)
	}
	if len(t.pages) == 0 {
		return nil
	}
	return t
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func (t *routeTable) add(page, api, menu, desc string, b *bridge) {
	t.pages[page] = b
	t.apis[api] = b
	t.reg.Routes = append(t.reg.Routes,
		route{Method: http.MethodGet, Path: api},
		route{Method: http.MethodPost, Path: api},
	)
	t.reg.Resources = append(t.reg.Resources, route{Path: page, Menu: menu, Description: desc})
}

// lookup finds the bridge for a request path from the host. Resource paths
// are /v0/resource/plugins/<plugin id>/<page>; the plugin ID comes from the
// library's file name, so it is skipped rather than assumed.
func (t *routeTable) lookup(path string) (b *bridge, page bool) {
	if rest, ok := strings.CutPrefix(path, resourceBase); ok {
		if i := strings.IndexByte(rest, '/'); i > 0 {
			if b := t.pages[strings.TrimRight(rest[i:], "/")]; b != nil {
				return b, true
			}
		}
		return nil, false
	}
	if rest, ok := strings.CutPrefix(path, managementBase); ok {
		return t.apis[strings.TrimRight(rest, "/")], false
	}
	return nil, false
}

func (s *state) managementRoutes() managementRegistration {
	if t := s.routes.Load(); t != nil {
		return t.reg
	}
	return managementRegistration{}
}

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   url.Values
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func textResponse(status int, msg string) managementResponse {
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       mustJSON(map[string]string{"error": msg}),
	}
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func (s *state) handleManagement(payload []byte) managementResponse {
	t := s.routes.Load()
	if t == nil {
		return textResponse(http.StatusServiceUnavailable, "bridge disabled")
	}
	var req managementRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return textResponse(http.StatusBadRequest, "bad request")
	}
	b, page := t.lookup(req.Path)
	switch {
	case b == nil:
		return textResponse(http.StatusNotFound, "not found")
	case page:
		return b.forward(http.MethodGet, "/ui/", nil, nil, req.Headers)
	}
	target := req.Query.Get("path")
	if !validAPIPath(target) {
		return textResponse(http.StatusBadRequest, "path must be /api/... with letters, digits, '/', '-', '_' or '.'")
	}
	q := url.Values{}
	for k, v := range req.Query {
		if k != "path" {
			q[k] = v
		}
	}
	method := strings.ToUpper(req.Method)
	if method != http.MethodGet && method != http.MethodPost {
		return textResponse(http.StatusMethodNotAllowed, "method not allowed")
	}
	return b.forward(method, target, q, req.Body, req.Headers)
}

// validAPIPath accepts only plain server API paths. It rejects traversal,
// empty segments, and any character that could change the target URL
// (query, fragment, percent-encoding, backslash, whitespace).
func validAPIPath(p string) bool {
	if !strings.HasPrefix(p, "/api/") || len(p) > 256 {
		return false
	}
	if strings.Contains(p, "..") || strings.Contains(p, "//") {
		return false
	}
	for _, c := range p {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '/', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

func isTimeout(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (b *bridge) forward(method, path string, q url.Values, body []byte, in http.Header) managementResponse {
	u := b.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.tmo)
	defer cancel()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	out, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return textResponse(http.StatusBadRequest, "bad request")
	}
	if b.token != "" {
		out.Header.Set(b.header, b.token)
	}
	if ct := in.Get("Content-Type"); ct != "" {
		out.Header.Set("Content-Type", ct)
	}
	out.Header.Set("Accept", "application/json, text/html")
	resp, err := b.client.Do(out)
	if err != nil {
		if isTimeout(ctx, err) {
			return textResponse(http.StatusGatewayTimeout, b.name+" timed out")
		}
		return textResponse(http.StatusBadGateway, b.name+" unavailable")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		if isTimeout(ctx, err) {
			return textResponse(http.StatusGatewayTimeout, b.name+" timed out")
		}
		return textResponse(http.StatusBadGateway, b.name+" read failed")
	}
	if len(data) > maxBodyBytes {
		return textResponse(http.StatusBadGateway, b.name+" response too large")
	}
	h := http.Header{}
	for _, k := range []string{"Content-Type", "Cache-Control", "Content-Security-Policy"} {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	return managementResponse{StatusCode: resp.StatusCode, Headers: h, Body: data}
}
