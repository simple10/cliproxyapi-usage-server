package main

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder is a fake server that remembers every request it gets.
type recorder struct {
	mu   sync.Mutex
	hits []seenReq
}

type seenReq struct {
	path, usageToken, panelToken, auth string
}

func (rec *recorder) server(t *testing.T, name string) string {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.hits = append(rec.hits, seenReq{r.URL.Path, r.Header.Get(usageHeader), r.Header.Get(panelHeader), r.Header.Get("Authorization")})
		rec.mu.Unlock()
		_, _ = w.Write([]byte(name))
	})
	return srv.URL
}

func (rec *recorder) take() []seenReq {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	out := rec.hits
	rec.hits = nil
	return out
}

func withConfig(t *testing.T, yml string) Config {
	t.Helper()
	cfg, err := parseConfig([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	global.routes.Store(buildRoutes(cfg))
	t.Cleanup(func() { global.routes.Store(nil) })
	return cfg
}

func TestPanelsRoutingAndTokens(t *testing.T) {
	var usage, a, b recorder
	yml := "enabled: true\nserver-url: " + usage.server(t, "usage") + "\nbridge-token: usage-secret\npanels:\n" +
		"  - {id: alpha, menu-label: Alpha, server-url: " + a.server(t, "alpha") + ", bridge-token: alpha-secret}\n" +
		"  - {id: beta, server-url: " + b.server(t, "beta") + "/, bridge-token: beta-secret}\n"
	withConfig(t, yml)

	q := url.Values{"path": {"/api/status"}}
	cases := []struct {
		reqPath string
		q       url.Values
		want    string // server that must answer
		path    string // path that server must see
	}{
		{"/v0/resource/plugins/usage-server/panels/alpha", nil, "alpha", "/ui/"},
		{"/v0/resource/plugins/usage-server/panels/alpha/", nil, "alpha", "/ui/"},
		{"/v0/resource/plugins/renamed/panels/beta", nil, "beta", "/ui/"},
		{"/v0/management/usage-server/panels/alpha/api", q, "alpha", "/api/status"},
		{"/v0/management/usage-server/panels/beta/api", q, "beta", "/api/status"},
		{"/v0/resource/plugins/usage-server/dashboard", nil, "usage", "/ui/"},
		{"/v0/management/usage-server/api", q, "usage", "/api/status"},
	}
	recs := map[string]*recorder{"usage": &usage, "alpha": &a, "beta": &b}
	tokens := map[string]string{"usage": "usage-secret", "alpha": "alpha-secret", "beta": "beta-secret"}
	for _, c := range cases {
		for _, method := range []string{"GET", "POST"} {
			if c.q == nil && method == "POST" {
				continue
			}
			resp := global.handleManagement(mgmtPayload(t, method, c.reqPath, c.q, ""))
			if resp.StatusCode != 200 || string(resp.Body) != c.want {
				t.Fatalf("%s %s: %d %s, want %s", method, c.reqPath, resp.StatusCode, resp.Body, c.want)
			}
			for name, rec := range recs {
				hits := rec.take()
				if name != c.want {
					if len(hits) != 0 {
						t.Fatalf("%s %s reached %s: %+v", method, c.reqPath, name, hits)
					}
					continue
				}
				if len(hits) != 1 || hits[0].path != c.path || hits[0].auth != "" {
					t.Fatalf("%s %s: %s saw %+v", method, c.reqPath, name, hits)
				}
				h := hits[0]
				// Each server gets only its own token, only in its own header.
				if name == "usage" {
					if h.usageToken != tokens[name] || h.panelToken != "" {
						t.Fatalf("usage server headers %+v", h)
					}
				} else if h.panelToken != tokens[name] || h.usageToken != "" {
					t.Fatalf("%s headers %+v", name, h)
				}
			}
		}
	}

	for _, p := range []string{
		"/v0/resource/plugins/usage-server/panels/gamma",
		"/v0/management/usage-server/panels/gamma/api",
		"/v0/management/usage-server/panels/alpha",
		"/v0/resource/plugins/usage-server/panels",
		"/v0/resource/plugins/panels/alpha",
		"/panels/alpha",
	} {
		if resp := global.handleManagement(mgmtPayload(t, "GET", p, q, "")); resp.StatusCode != 404 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	// The usual path rules apply to panels too.
	bad := global.handleManagement(mgmtPayload(t, "GET", "/v0/management/usage-server/panels/alpha/api", url.Values{"path": {"/api/../ui/"}}, ""))
	if bad.StatusCode != 400 || len(a.take()) != 0 {
		t.Fatalf("bad path %d", bad.StatusCode)
	}
}

func TestPanelsRegistration(t *testing.T) {
	withConfig(t, "enabled: true\nserver-url: http://127.0.0.1:1\nbridge-token: x\npanels:\n"+
		"  - {id: test-broker, menu-label: Tests, server-url: 'http://127.0.0.1:18100', bridge-token: y}\n")
	reg := global.managementRoutes()
	var routes, pages []string
	for _, r := range reg.Routes {
		routes = append(routes, r.Method+" "+r.Path)
	}
	for _, r := range reg.Resources {
		pages = append(pages, r.Path+"="+r.Menu)
	}
	if got := strings.Join(routes, ","); got != "GET /usage-server/api,POST /usage-server/api,GET /usage-server/panels/test-broker/api,POST /usage-server/panels/test-broker/api" {
		t.Fatal(got)
	}
	if got := strings.Join(pages, ","); got != "/dashboard=Usage,/panels/test-broker=Tests" {
		t.Fatal(got)
	}
}

func TestPanelsWithoutUsageBridge(t *testing.T) {
	var a recorder
	withConfig(t, "enabled: true\npanels:\n  - {id: a, server-url: "+a.server(t, "a")+", bridge-token: t}\n")
	reg := global.managementRoutes()
	if len(reg.Resources) != 1 || reg.Resources[0].Path != "/panels/a" || reg.Resources[0].Menu != "a" {
		t.Fatalf("%+v", reg)
	}
	if resp := global.handleManagement(mgmtPayload(t, "GET", "/v0/resource/plugins/usage-server/panels/a", nil, "")); resp.StatusCode != 200 {
		t.Fatalf("panel %d", resp.StatusCode)
	}
	if resp := global.handleManagement(mgmtPayload(t, "GET", "/v0/resource/plugins/usage-server/dashboard", nil, "")); resp.StatusCode != 404 {
		t.Fatalf("dashboard %d", resp.StatusCode)
	}
	// Plugin disabled: nothing is registered.
	withConfig(t, "enabled: false\npanels:\n  - {id: a, server-url: http://x, bridge-token: t}\n")
	if reg := global.managementRoutes(); len(reg.Resources) != 0 {
		t.Fatalf("%+v", reg)
	}
}

func TestPanelsConfigBadEntries(t *testing.T) {
	var logs bytes.Buffer
	prev := logger.Writer()
	logger.SetOutput(&logs)
	t.Cleanup(func() { logger.SetOutput(prev) })

	yml := `enabled: true
server-url: http://usage:8080
bridge-token: usage-secret
bridge-timeout-ms: 3000
panels:
  - {id: good, server-url: "http://127.0.0.1:18100/", bridge-token: s1}
  - {id: timed, server-url: "https://h.example", bridge-token: s2, timeout-ms: 900, menu-label: " T "}
  - {id: good, server-url: "http://127.0.0.1:1", bridge-token: leak-dup}
  - {id: "bad id", server-url: "http://127.0.0.1:1", bridge-token: leak-id}
  - {id: "../x", server-url: "http://127.0.0.1:1", bridge-token: leak-dots}
  - {id: nourl, bridge-token: leak-nourl}
  - {id: ftp, server-url: "ftp://h", bridge-token: leak-ftp}
  - {id: query, server-url: "http://h/?a=1", bridge-token: leak-q}
  - {id: userinfo, server-url: "http://u:leak-pw@h", bridge-token: leak-u}
  - {id: notoken, server-url: "http://127.0.0.1:1"}
  - {id: badtype, server-url: "http://h", bridge-token: leak-type, timeout-ms: leak-timeout}
  - just-a-string
`
	cfg, err := parseConfig([]byte(yml))
	if err != nil || !cfg.Enabled || cfg.ServerURL != "http://usage:8080" {
		t.Fatalf("config lost: %v %+v", err, cfg)
	}
	want := []PanelConfig{
		{ID: "good", MenuLabel: "good", ServerURL: "http://127.0.0.1:18100", BridgeToken: "s1", TimeoutMS: 3000},
		{ID: "timed", MenuLabel: "T", ServerURL: "https://h.example", BridgeToken: "s2", TimeoutMS: 900},
	}
	if len(cfg.Panels) != len(want) {
		t.Fatalf("panels %+v", cfg.Panels)
	}
	for i := range want {
		if cfg.Panels[i] != want[i] {
			t.Fatalf("panel %d: %+v want %+v", i, cfg.Panels[i], want[i])
		}
	}
	out := logs.String()
	if n := strings.Count(out, "skipped"); n != 10 {
		t.Fatalf("%d skip lines:\n%s", n, out)
	}
	if strings.Contains(out, "leak") {
		t.Fatalf("log shows config values:\n%s", out)
	}

	// The usage dashboard still works with bad panel entries.
	routes := buildRoutes(cfg)
	if b, page := routes.lookup("/v0/resource/plugins/usage-server/dashboard"); b == nil || !page {
		t.Fatal("dashboard missing")
	}
	if b, _ := routes.lookup("/v0/management/usage-server/panels/timed/api"); b == nil || b.tmo != 900*time.Millisecond || b.header != panelHeader {
		t.Fatalf("panel bridge %+v", b)
	}

	// panels that is not a list is ignored; the rest of the config stays.
	logs.Reset()
	cfg, err = parseConfig([]byte("enabled: true\nserver-url: http://usage:8080\npanels: leak-scalar\n"))
	if err != nil || !cfg.Enabled || cfg.ServerURL == "" || len(cfg.Panels) != 0 {
		t.Fatalf("%v %+v", err, cfg)
	}
	if !strings.Contains(logs.String(), "must be a list") || strings.Contains(logs.String(), "leak") {
		t.Fatal(logs.String())
	}
	logs.Reset()
	if cfg, _ = parseConfig([]byte("enabled: true\npanels:\n")); len(cfg.Panels) != 0 || logs.Len() != 0 {
		t.Fatalf("empty panels: %+v %s", cfg.Panels, logs.String())
	}
}

// The proxy asks for routes again after each reload, so reconfigure alone
// must change what management.register returns.
func TestPanelsFollowReconfigure(t *testing.T) {
	dir := t.TempDir()
	base := "enabled: true\nspool-dir: " + dir + "\n"
	t.Cleanup(shutdown)
	call(t, "plugin.register", lifecycleRequest{ConfigYAML: []byte(base)})
	if reg := global.managementRoutes(); len(reg.Resources) != 0 {
		t.Fatalf("%+v", reg)
	}
	call(t, "plugin.reconfigure", lifecycleRequest{ConfigYAML: []byte(base + "panels:\n  - {id: p, server-url: http://127.0.0.1:1, bridge-token: t}\n")})
	if reg := global.managementRoutes(); len(reg.Resources) != 1 || reg.Resources[0].Path != "/panels/p" {
		t.Fatalf("%+v", reg)
	}
	call(t, "plugin.reconfigure", lifecycleRequest{ConfigYAML: []byte(base)})
	if reg := global.managementRoutes(); len(reg.Resources) != 0 {
		t.Fatalf("%+v", reg)
	}
}
