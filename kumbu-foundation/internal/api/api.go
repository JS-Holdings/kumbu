// Package api serves the HTTP/SSE surface over a store.Backend. Pure stdlib.
package api

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"time"

	"github.com/jsholdings/kumbu/internal/query"
	"github.com/jsholdings/kumbu/internal/store"
)

//go:embed web
var webFS embed.FS

// Server wires HTTP routes over a backend.
type Server struct {
	be  store.Backend
	mux *http.ServeMux
	now func() time.Time
}

func New(be store.Backend) *Server {
	s := &Server{be: be, mux: http.NewServeMux(), now: time.Now}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) routes() {
	s.mux.HandleFunc("/api/health", s.health)
	s.mux.HandleFunc("/api/apps", s.apps)
	s.mux.HandleFunc("/api/instances", s.instances)
	s.mux.HandleFunc("/api/logs", s.logs)
	s.mux.HandleFunc("/api/query/validate", s.validate)
	sub, _ := fs.Sub(webFS, "web")
	s.mux.Handle("/", http.FileServer(http.FS(sub)))
}

type logJSON struct {
	ID       int64  `json:"id"`
	TS       int64  `json:"ts"` // unix millis
	Host     string `json:"host"`
	App      string `json:"app"`
	Service  string `json:"service,omitempty"`
	Instance string `json:"instance"`
	Name     string `json:"name"`
	Stream   string `json:"stream"`
	Message  string `json:"message"`
}

func toJSON(e store.LogEvent) logJSON {
	return logJSON{e.ID, e.Time.UnixMilli(), e.Host, e.App, e.Service, e.Instance, e.Name, e.Stream.String(), e.Message}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	c := s.be.Caps()
	writeJSON(w, 200, map[string]any{
		"ok": true, "version": "0.1.0-dev",
		"caps": map[string]any{
			"fulltext": c.FullText, "regex": c.Regex, "histogram": c.Histogram, "structured": c.Structured,
		},
	})
}

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	apps, err := s.be.Apps(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, map[string]any{
			"key": a.Key, "hosts": a.Hosts, "instances": a.Instances,
			"first_seen": a.FirstSeen.UnixMilli(), "last_seen": a.LastSeen.UnixMilli(),
		})
	}
	writeJSON(w, 200, map[string]any{"apps": out})
}

func (s *Server) instances(w http.ResponseWriter, r *http.Request) {
	ins, err := s.be.Instances(r.Context(), r.URL.Query().Get("app"), r.URL.Query().Get("host"))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(ins))
	for _, in := range ins {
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
