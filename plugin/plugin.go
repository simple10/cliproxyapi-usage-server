package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"gopkg.in/yaml.v3"
)

// pluginName is shown in the proxy's plugin list. The plugin ID the host uses
// comes from the library's file name (usage-server.so → "usage-server").
const (
	pluginName = "usage-server"
	// schemaVersion 6 is the first host schema that returns plugin management
	// JSON bodies without HTML-escaping. We need nothing newer.
	schemaVersion = 6
)

// repoURL is shown in the proxy's plugin list. The host rejects a plugin whose
// metadata has an empty Name, Version, Author or GitHubRepository. Override it
// at build time with -ldflags "-X main.repoURL=https://github.com/<owner>/<repo>".
var repoURL = "https://example.invalid/usage-server"

// pluginVersion is stamped from the VERSION file at build time by
// scripts/build-plugin.sh (-ldflags "-X main.pluginVersion=<version>").
var pluginVersion = "0.0.0-dev"

// Config is the YAML block under plugins.configs.<id> in the proxy config.
type Config struct {
	Enabled bool `yaml:"enabled"`

	// SpoolDir is where usage records are appended as JSON lines.
	SpoolDir string `yaml:"spool-dir"`
	// MaxFileMB starts a new spool file once the current one reaches this size.
	MaxFileMB int `yaml:"max-file-mb"`
	// RetentionDays deletes closed spool files older than this.
	RetentionDays int `yaml:"retention-days"`
	// MaxTotalMB deletes the oldest closed spool files above this total size.
	MaxTotalMB int `yaml:"max-total-mb"`
	// QueueSize bounds the in-memory queue between the host and the writer.
	QueueSize int `yaml:"queue-size"`
	// FlushIntervalMS flushes buffered records at least this often.
	FlushIntervalMS int `yaml:"flush-interval-ms"`

	// ServerURL is the usage server the management bridge forwards to.
	// Empty disables the bridge routes and the dashboard menu.
	ServerURL string `yaml:"server-url"`
	// BridgeToken is sent to the server so it can trust bridged requests.
	BridgeToken string `yaml:"bridge-token"`
	// BridgeTimeoutMS bounds every bridged request.
	BridgeTimeoutMS int `yaml:"bridge-timeout-ms"`
	// MenuLabel is the label of the dashboard entry in the management panel.
	MenuLabel string `yaml:"menu-label"`

	// PanelsYAML is the raw `panels` list. Each entry is decoded on its own,
	// so one bad entry is skipped instead of failing the whole config.
	PanelsYAML yaml.Node `yaml:"panels"`
	// Panels are the valid entries of PanelsYAML.
	Panels []PanelConfig `yaml:"-"`
}

// PanelConfig is one extra page in the management panel, served by another
// local service through the same bridge rules as the usage dashboard.
type PanelConfig struct {
	ID          string `yaml:"id"`
	MenuLabel   string `yaml:"menu-label"`
	ServerURL   string `yaml:"server-url"`
	BridgeToken string `yaml:"bridge-token"`
	TimeoutMS   int    `yaml:"timeout-ms"`
}

func defaultConfig() Config {
	return Config{
		SpoolDir:        "usage-spool",
		MaxFileMB:       64,
		RetentionDays:   14,
		MaxTotalMB:      1024,
		QueueSize:       8192,
		FlushIntervalMS: 1000,
		BridgeTimeoutMS: 5000,
		MenuLabel:       "Usage",
	}
}

func parseConfig(raw []byte) (Config, error) {
	cfg := defaultConfig()
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return defaultConfig(), fmt.Errorf("parse plugin config: %w", err)
		}
	}
	d := defaultConfig()
	if cfg.SpoolDir == "" {
		cfg.SpoolDir = d.SpoolDir
	}
	if cfg.MaxFileMB <= 0 {
		cfg.MaxFileMB = d.MaxFileMB
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = d.RetentionDays
	}
	if cfg.MaxTotalMB <= 0 {
		cfg.MaxTotalMB = d.MaxTotalMB
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = d.QueueSize
	}
	if cfg.FlushIntervalMS <= 0 {
		cfg.FlushIntervalMS = d.FlushIntervalMS
	}
	if cfg.BridgeTimeoutMS <= 0 {
		cfg.BridgeTimeoutMS = d.BridgeTimeoutMS
	}
	if cfg.MenuLabel == "" {
		cfg.MenuLabel = d.MenuLabel
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.Panels = parsePanels(&cfg.PanelsYAML, cfg.BridgeTimeoutMS)
	return cfg, nil
}

var panelIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// parsePanels keeps the valid entries and logs each bad one. Log lines give
// the entry's position, never its values, because a value may be a token.
func parsePanels(node *yaml.Node, defaultTimeoutMS int) []PanelConfig {
	if node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		logger.Printf("panels (line %d): must be a list; ignored", node.Line)
		return nil
	}
	var out []PanelConfig
	seen := map[string]bool{}
	for i, item := range node.Content {
		var p PanelConfig
		if err := item.Decode(&p); err != nil {
			logger.Printf("panels[%d] (line %d): not a valid entry; skipped", i, item.Line)
			continue
		}
		p.ID = strings.TrimSpace(p.ID)
		p.ServerURL = strings.TrimRight(strings.TrimSpace(p.ServerURL), "/")
		p.MenuLabel = strings.TrimSpace(p.MenuLabel)
		if p.MenuLabel == "" {
			p.MenuLabel = p.ID
		}
		if p.TimeoutMS <= 0 {
			p.TimeoutMS = defaultTimeoutMS
		}
		var why string
		switch {
		case !panelIDPattern.MatchString(p.ID):
			why = "id must be 1-64 letters, digits or '-'"
		case seen[p.ID]:
			why = "duplicate id " + p.ID
		case !validServerURL(p.ServerURL):
			why = "server-url must be http:// or https:// with a host and no query"
		case strings.TrimSpace(p.BridgeToken) == "":
			why = "bridge-token is required"
		}
		if why != "" {
			logger.Printf("panels[%d] (line %d): %s; skipped", i, item.Line, why)
			continue
		}
		seen[p.ID] = true
		out = append(out, p)
	}
	return out
}

func validServerURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery
}

// state is the plugin's process-wide state. The host calls into the plugin
// from many goroutines at once. usage.handle runs on the host's shared usage
// dispatcher, so the hot path only does atomic loads and never takes a lock
// that a slow operation (closing a writer, a bridge call) could hold.
type state struct {
	applyMu sync.Mutex // serializes lifecycle calls only
	spool   atomic.Pointer[spoolWriter]
	routes  atomic.Pointer[routeTable]
	// exportPanics counts panics recovered at the C ABI boundary.
	exportPanics atomic.Int64
}

var global state

var logger = log.New(os.Stderr, "[usage-server plugin] ", log.LstdFlags)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func okEnvelope(result any) []byte {
	raw, err := json.Marshal(result)
	if err != nil {
		return errorEnvelope("encode_failed", err.Error())
	}
	out, _ := json.Marshal(envelope{OK: true, Result: raw})
	return out
}

func errorEnvelope(code, message string) []byte {
	out, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return out
}

// dispatch handles one host call. It never panics (callers also recover) and
// reports ok=false only for calls the host should treat as failed.
func dispatch(method string, payload []byte) ([]byte, bool) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		return lifecycle(payload), true
	case "plugin.quiesce":
		global.flush()
		return okEnvelope(struct{}{}), true
	case "plugin.shutdown":
		shutdown()
		return okEnvelope(struct{}{}), true
	case "usage.handle":
		handleUsage(payload)
		// Always succeed: a failed usage call only makes the host log noise.
		return okEnvelope(struct{}{}), true
	case "management.register":
		return okEnvelope(global.managementRoutes()), true
	case "management.handle":
		return okEnvelope(global.handleManagement(payload)), true
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), false
	}
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32         `json:"schema_version"`
	Metadata      map[string]any `json:"metadata"`
	Capabilities  map[string]any `json:"capabilities"`
}

func lifecycle(payload []byte) []byte {
	var req lifecycleRequest
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &req); err != nil {
			logger.Printf("bad lifecycle payload: %v", err)
		}
	}
	cfg, err := parseConfig(req.ConfigYAML)
	if err != nil {
		logger.Printf("%v (using defaults)", err)
	}
	global.apply(cfg)
	return okEnvelope(registration{
		SchemaVersion: schemaVersion,
		Metadata: map[string]any{
			"Name":             pluginName,
			"Version":          pluginVersion,
			"Author":           "usage-server",
			"GitHubRepository": repoURL,
			"Logo":             "",
			"ConfigFields":     []any{},
		},
		Capabilities: map[string]any{
			"usage_plugin":   true,
			"management_api": true,
		},
	})
}

// apply starts, stops or reconfigures the spool writer and the bridge. The
// new writer is published before the old one is closed, and the close runs
// without any lock the hot path uses.
func (s *state) apply(cfg Config) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	var old *spoolWriter
	s.routes.Store(buildRoutes(cfg))
	if !cfg.Enabled {
		old = s.spool.Swap(nil)
	} else {
		cur := s.spool.Load()
		if cur == nil || cur.cfgChanged(cfg) {
			w, err := newSpoolWriter(cfg)
			if err != nil {
				logger.Printf("spool disabled: %v", err)
			}
			old = s.spool.Swap(w) // w may be nil
		}
	}
	if old != nil {
		old.close()
	}
}

func (s *state) currentSpool() *spoolWriter { return s.spool.Load() }

func (s *state) flush() {
	if w := s.currentSpool(); w != nil {
		w.flushNow()
	}
}

func shutdown() {
	global.applyMu.Lock()
	defer global.applyMu.Unlock()
	global.routes.Store(nil)
	if w := global.spool.Swap(nil); w != nil {
		w.close()
	}
}
