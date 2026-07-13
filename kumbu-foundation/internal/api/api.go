// Package api serves the HTTP/SSE surface over a store.Backend. Pure stdlib.
package api

import (
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/auth"
	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/level"
	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/resources"
	"github.com/js-holdings/kumbu/internal/store"
)

//go:embed web
var webFS embed.FS

// HostInfo is one configured source as reported by /api/hosts.
type HostInfo struct {
	Name      string `json:"name"`
	Address   string `json:"address"`
	Connected bool   `json:"connected"`
	Streams   int    `json:"streams,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Removable bool   `json:"removable,omitempty"` // added via the dashboard, not the config file
}

// Server wires HTTP routes over a backend (history) and a hub (live).
type Server struct {
	be      store.Backend
	hub     *hub.Hub
	hosts   func() []HostInfo
	hostmgr HostManager
	res     *resources.Store
	auth    *auth.Service // nil = auth off (the default)
	alerts  *meta.Store   // nil = alerting disabled
	metrics func() []Metric
	version string
	mux     *http.ServeMux
	handler http.Handler
	now     func() time.Time
}

// Option customizes a Server.
type Option func(*Server)

// WithHub enables /api/stream live tail.
func WithHub(h *hub.Hub) Option { return func(s *Server) { s.hub = h } }

// WithHosts sets a static host list for /api/hosts.
func WithHosts(hosts []HostInfo) Option {
	return func(s *Server) { s.hosts = func() []HostInfo { return hosts } }
}

// WithHostsFunc sets a live host-state provider for /api/hosts — called per
// request so connection state is always current.
func WithHostsFunc(f func() []HostInfo) Option { return func(s *Server) { s.hosts = f } }

// HostManager manages sources at runtime (add/remove hosts from the UI).
type HostManager interface {
	List() []HostInfo
	Add(name, address string) error
	Remove(name string) error
}

// WithHostManager enables POST/DELETE on /api/hosts (and uses the manager
// for listing).
func WithHostManager(m HostManager) Option {
	return func(s *Server) {
		s.hostmgr = m
		s.hosts = m.List
	}
}

// WithVersion overrides the version string in /api/health.
func WithVersion(v string) Option { return func(s *Server) { s.version = v } }

// WithResources enables /api/resources (live CPU/mem per app and host).
func WithResources(r *resources.Store) Option { return func(s *Server) { s.res = r } }

func New(be store.Backend, opts ...Option) *Server {
	s := &Server{be: be, version: "0.1.0-dev", mux: http.NewServeMux(), now: time.Now}
	for _, o := range opts {
		o(s)
	}
	s.routes()
	if s.auth != nil {
		s.authRoutes()
	}
	if s.alerts != nil {
		s.alertRoutes()
	}
	s.handler = s.guard(s.mux)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func (s *Server) routes() {
	s.mux.HandleFunc("/api/health", s.health)
	s.mux.HandleFunc("/api/hosts", s.hostsHandler)
	s.mux.HandleFunc("/api/apps", s.apps)
	s.mux.HandleFunc("/api/instances", s.instances)
	s.mux.HandleFunc("/api/logs", s.logs)
	s.mux.HandleFunc("/api/logs/histogram", s.histogram)
	s.mux.HandleFunc("/api/stream", s.stream)
	s.mux.HandleFunc("/api/resources", s.resources)
	s.mux.HandleFunc("/api/query/validate", s.validate)
	s.mux.HandleFunc("/api/query/labels", s.labels)
	s.mux.HandleFunc("/api/query/values", s.values)
	s.mux.HandleFunc("GET /metrics", s.metricsHandler)
	sub, _ := fs.Sub(webFS, "web")
	s.mux.Handle("/", http.FileServer(http.FS(sub)))
}

type logJSON struct {
	ID       int64          `json:"id"`
	TS       int64          `json:"ts"` // unix millis
	Host     string         `json:"host"`
	App      string         `json:"app"`
	Service  string         `json:"service,omitempty"`
	Instance string         `json:"instance"`
	Name     string         `json:"name"`
	Stream   string         `json:"stream"`
	Level    string         `json:"level,omitempty"`
	Fields   map[string]any `json:"fields,omitempty"`
	Message  string         `json:"message"`
}

func toJSON(e store.LogEvent) logJSON {
	return logJSON{e.ID, e.Time.UnixMilli(), e.Host, e.App, e.Service, e.Instance, e.Name, e.Stream.String(), e.Level, e.Fields, e.Message}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	c := s.be.Caps()
	out := map[string]any{
		"ok": true, "version": s.version,
		"fts": c.FullText == store.FTNative,
		"caps": map[string]any{
			"fulltext": c.FullText, "regex": c.Regex, "histogram": c.Histogram, "structured": c.Structured,
		},
	}
	if s.hosts != nil {
		out["sources"] = s.hosts()
	}
	if s.hub != nil {
		out["live"] = map[string]any{"subscribers": s.hub.Subscribers(), "dropped": s.hub.Dropped()}
	}
	writeJSON(w, 200, out)
}

func (s *Server) hostsHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		hosts := []HostInfo{}
		if s.hosts != nil {
			hosts = s.hosts()
		}
		writeJSON(w, 200, map[string]any{"hosts": hosts})
	case http.MethodPost:
		if s.hostmgr == nil {
			writeJSON(w, 501, map[string]string{"error": "host management not enabled"})
			return
		}
		var in struct{ Name, Address string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad JSON body"})
			return
		}
		if err := s.hostmgr.Add(in.Name, in.Address); err != nil {
			writeJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 201, map[string]any{"ok": true})
	case http.MethodDelete:
		if s.hostmgr == nil {
			writeJSON(w, 501, map[string]string{"error": "host management not enabled"})
			return
		}
		name := r.URL.Query().Get("name")
		if err := s.hostmgr.Remove(name); err != nil {
			writeJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// stream is the SSE live tail: the same query language, selectors and line
// filters applied in-memory against each published event (QUERY.md
// section 10). Time range/cursor/limit don't apply to "now".
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, 501, map[string]string{"error": "live tail not enabled"})
		return
	}
	q, err := query.Parse(r.URL.Query().Get("query"))
	if err != nil {
		writeJSON(w, 422, map[string]any{"error": "bad query", "detail": err.Error()})
		return
	}
	if !s.applyScope(r, &q) {
		scopeDenied(w)
		return
	}
	match, err := store.CompileMatcher(q)
	if err != nil {
		writeJSON(w, 422, map[string]any{"error": "bad query", "detail": err.Error()})
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, map[string]string{"error": "streaming unsupported"})
		return
	}

	ch, cancel := s.hub.Subscribe(match, 0)
	defer cancel()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fl.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		case e := <-ch:
			if _, err := io.WriteString(w, "data: "); err != nil {
				return
			}
			if err := enc.Encode(toJSON(e)); err != nil { // Encode appends one \n
				return
			}
			if _, err := io.WriteString(w, "\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// resources reports the live CPU/mem snapshot aggregated per app and per
// host, filtered to the principal's scope. Empty (not an error) when no
// sampler runs or samples aged out.
func (s *Server) resources(w http.ResponseWriter, r *http.Request) {
	if s.res == nil {
		writeJSON(w, 200, map[string]any{"apps": []any{}, "hosts": []any{}, "enabled": false})
		return
	}
	scope, ok := s.scopeMatcher(r)
	if !ok {
		scopeDenied(w)
		return
	}
	apps, hosts := s.res.ByApp(), s.res.ByHost()
	if scope != nil {
		apps = filterUsage(apps, func(k string) bool { return scope(store.LogEvent{App: k}) })
		hosts = filterUsage(hosts, func(k string) bool { return scope(store.LogEvent{Host: k}) })
	}
	writeJSON(w, 200, map[string]any{"apps": apps, "hosts": hosts, "enabled": true})
}

func filterUsage(in []resources.Usage, keep func(string) bool) []resources.Usage {
	out := in[:0]
	for _, u := range in {
		if keep(u.Key) {
			out = append(out, u)
		}
	}
	return out
}

func (s *Server) labels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"labels": []string{"app", "host", "instance", "service", "stream", "level"}})
}

// values serves autocomplete: distinct values for a label, prefix-filtered,
// read from the derived apps/instances tables — never a logs scan.
func (s *Server) values(w http.ResponseWriter, r *http.Request) {
	label := r.URL.Query().Get("label")
	prefix := r.URL.Query().Get("q")
	scope, okScope := s.scopeMatcher(r)
	if !okScope {
		scopeDenied(w)
		return
	}
	var vals []string
	switch label {
	case "stream":
		vals = []string{"stdout", "stderr"}
	case "level":
		vals = level.Levels
	case "app":
		apps, err := s.be.Apps(r.Context())
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		for _, a := range apps {
			if appVisible(scope, a.Key, a.Hosts) {
				vals = append(vals, a.Key)
			}
		}
	case "host":
		if s.hosts != nil {
			for _, h := range s.hosts() {
				if scope != nil && !scope(store.LogEvent{Host: h.Name}) {
					continue
				}
				vals = append(vals, h.Name)
			}
		} else {
			apps, err := s.be.Apps(r.Context())
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			seen := map[string]bool{}
			for _, a := range apps {
				for _, h := range a.Hosts {
					if !seen[h] {
						seen[h] = true
						vals = append(vals, h)
					}
				}
			}
		}
	case "instance":
		ins, err := s.be.Instances(r.Context(), r.URL.Query().Get("app"), "")
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		for _, in := range ins {
			if scope != nil && !scope(store.LogEvent{App: in.App, Host: in.Host, Instance: in.ID, Name: in.Name}) {
				continue
			}
			vals = append(vals, in.ID)
		}
	case "service":
		// Not cheaply derivable until instances record services (v0.3).
	default:
		writeJSON(w, 422, map[string]string{"error": "unknown label " + label})
		return
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if prefix == "" || strings.HasPrefix(v, prefix) {
			out = append(out, v)
		}
	}
	writeJSON(w, 200, map[string]any{"values": out})
}

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.scopeMatcher(r)
	if !ok {
		scopeDenied(w)
		return
	}
	apps, err := s.be.Apps(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		if !appVisible(scope, a.Key, a.Hosts) {
			continue
		}
		out = append(out, map[string]any{
			"key": a.Key, "hosts": a.Hosts, "instances": a.Instances,
			"first_seen": a.FirstSeen.UnixMilli(), "last_seen": a.LastSeen.UnixMilli(),
		})
	}
	writeJSON(w, 200, map[string]any{"apps": out})
}

func (s *Server) instances(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.scopeMatcher(r)
	if !ok {
		scopeDenied(w)
		return
	}
	ins, err := s.be.Instances(r.Context(), r.URL.Query().Get("app"), r.URL.Query().Get("host"))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(ins))
	for _, in := range ins {
		if scope != nil && !scope(store.LogEvent{App: in.App, Host: in.Host, Instance: in.ID, Name: in.Name}) {
			continue
		}
		out = append(out, map[string]any{"id": in.ID, "app": in.App, "host": in.Host, "name": in.Name,
			"last_seen": in.LastSeen.UnixMilli()})
	}
	writeJSON(w, 200, map[string]any{"instances": out})
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q, err := query.Parse(v.Get("query"))
	if err != nil {
		writeJSON(w, 422, map[string]any{"error": "bad query", "detail": err.Error()})
		return
	}
	if rng, err := query.ParseRange(v.Get("since"), v.Get("until"), s.now()); err == nil {
		q.Range = rng
	} else {
		writeJSON(w, 422, map[string]any{"error": "bad time range", "detail": err.Error()})
		return
	}
	if v.Get("order") == "asc" {
		q.Order = query.Asc
	}
	if n, err := strconv.Atoi(v.Get("limit")); err == nil && n > 0 {
		q.Limit = n
	}
	if b := v.Get("before"); b != "" {
		if ms, err := strconv.ParseInt(b, 10, 64); err == nil {
			if id, err := strconv.ParseInt(v.Get("before_id"), 10, 64); err == nil {
				q.Cursor = &query.Cursor{TS: time.UnixMilli(ms), ID: id}
			}
		}
	}
	if !s.applyScope(r, &q) {
		scopeDenied(w)
		return
	}
	res, err := s.be.Search(r.Context(), q)
	if err != nil {
		if err == store.ErrUnsupported {
			writeJSON(w, 422, map[string]any{"error": "unsupported by backend", "detail": err.Error()})
			return
		}
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	logs := make([]logJSON, 0, len(res.Logs))
	for _, e := range res.Logs {
		logs = append(logs, toJSON(e))
	}
	out := map[string]any{"logs": logs, "stats": map[string]any{
		"rows": res.Stats.Rows, "elapsed_ms": res.Stats.Elapsed.Milliseconds(),
		"fts": res.Stats.FTS, "plan": res.Stats.Plan,
	}}
	if res.Cursor != nil {
		out["cursor"] = map[string]any{"ts": res.Cursor.TS.UnixMilli(), "id": res.Cursor.ID}
	}
	writeJSON(w, 200, out)
}

// histogram serves the volume-over-time strip (QUERY.md section 9): the one
// fixed aggregate, never a user-writable metric expression. An unbounded
// range defaults to the last 24h so the bucket width is always defined.
func (s *Server) histogram(w http.ResponseWriter, r *http.Request) {
	if !s.be.Caps().Histogram {
		writeJSON(w, 422, map[string]string{"error": "histogram not supported by backend"})
		return
	}
	v := r.URL.Query()
	q, err := query.Parse(v.Get("query"))
	if err != nil {
		writeJSON(w, 422, map[string]any{"error": "bad query", "detail": err.Error()})
		return
	}
	now := s.now()
	rng, err := query.ParseRange(v.Get("since"), v.Get("until"), now)
	if err != nil {
		writeJSON(w, 422, map[string]any{"error": "bad time range", "detail": err.Error()})
		return
	}
	if rng.To.IsZero() {
		rng.To = now
	}
	if rng.From.IsZero() {
		rng.From = rng.To.Add(-24 * time.Hour)
	}
	q.Range = rng
	if !s.applyScope(r, &q) {
		scopeDenied(w)
		return
	}

	n := 60
	if b, err := strconv.Atoi(v.Get("buckets")); err == nil && b >= 10 && b <= 240 {
		n = b
	}
	bucket := rng.To.Sub(rng.From) / time.Duration(n)
	if bucket < time.Second {
		bucket = time.Second
	}
	bks, err := s.be.Histogram(r.Context(), q, bucket)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(bks))
	for _, b := range bks {
		out = append(out, map[string]any{"ts": b.Start.UnixMilli(), "count": b.Count})
	}
	writeJSON(w, 200, map[string]any{
		"buckets": out, "bucket_ms": bucket.Milliseconds(),
		"from": rng.From.UnixMilli(), "to": rng.To.UnixMilli(),
	})
}

func (s *Server) validate(w http.ResponseWriter, r *http.Request) {
	_, err := query.Parse(r.URL.Query().Get("query"))
	if err != nil {
		pe := &query.ParseError{}
		pos := -1
		if e, ok := err.(*query.ParseError); ok {
			pe = e
			pos = e.Pos
		}
		writeJSON(w, 200, map[string]any{"ok": false, "error": pe.Msg, "pos": pos})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
