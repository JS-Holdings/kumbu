package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/auth"
	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/query"
)

// WithAlerts mounts alert-rule CRUD over the metadata store. Reading rules
// needs any principal; mutations need editor or admin (viewer is read-only
// by definition). With auth off everything is open, like the rest of kumbu.
func WithAlerts(m *meta.Store) Option {
	return func(s *Server) { s.alerts = m }
}

func (s *Server) alertRoutes() {
	s.mux.HandleFunc("GET /api/alerts", s.alertsList)
	s.mux.HandleFunc("POST /api/alerts", s.alertCreate)
	s.mux.HandleFunc("PATCH /api/alerts/{id}", s.alertPatch)
	s.mux.HandleFunc("DELETE /api/alerts/{id}", s.alertDelete)
}

// canEditAlerts: editor+ under auth; everyone when auth is off.
func (s *Server) canEditAlerts(r *http.Request) bool {
	if s.auth == nil {
		return true
	}
	p := principal(r)
	return p != nil && (p.User.Role == auth.RoleAdmin || p.User.Role == auth.RoleEditor)
}

func alertJSON(a meta.Alert) map[string]any {
	out := map[string]any{
		"id": a.ID, "name": a.Name, "query": a.Query, "threshold": a.Threshold,
		"interval_secs": int(a.Interval.Seconds()), "webhook": a.Webhook,
		"enabled": a.Enabled, "last_count": a.LastCount, "created_by": a.CreatedBy,
	}
	if !a.LastFired.IsZero() {
		out["last_fired"] = a.LastFired.UnixMilli()
	}
	return out
}

func (s *Server) alertsList(w http.ResponseWriter, r *http.Request) {
	rules, err := s.alerts.Alerts(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(rules))
	for _, a := range rules {
		out = append(out, alertJSON(a))
	}
	writeJSON(w, 200, map[string]any{"alerts": out})
}

type alertIn struct {
	Name         *string
	Query        *string
	Threshold    *int
	IntervalSecs *int `json:"interval_secs"`
	Webhook      *string
	Enabled      *bool
}

func (in alertIn) apply(a *meta.Alert) error {
	if in.Name != nil {
		a.Name = strings.TrimSpace(*in.Name)
	}
	if in.Query != nil {
		if _, err := query.Parse(*in.Query); err != nil {
			return err
		}
		a.Query = *in.Query
	}
	if in.Threshold != nil {
		a.Threshold = *in.Threshold
	}
	if in.IntervalSecs != nil {
		a.Interval = time.Duration(*in.IntervalSecs) * time.Second
	}
	if in.Webhook != nil {
		w := strings.TrimSpace(*in.Webhook)
		if w != "" && !strings.HasPrefix(w, "http://") && !strings.HasPrefix(w, "https://") {
			return errStr("webhook must be an http(s) URL")
		}
		a.Webhook = w
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if a.Name == "" {
		return errStr("alert name is required")
	}
	if a.Threshold < 1 {
		return errStr("threshold must be >= 1")
	}
	if a.Interval < 30*time.Second || a.Interval > 24*time.Hour {
		return errStr("interval must be between 30s and 24h")
	}
	return nil
}

type errStr string

func (e errStr) Error() string { return string(e) }

func (s *Server) alertCreate(w http.ResponseWriter, r *http.Request) {
	if !s.canEditAlerts(r) {
		writeJSON(w, 403, map[string]string{"error": "editor role required"})
		return
	}
	var in alertIn
	if !decode(w, r, &in) {
		return
	}
	a := meta.Alert{Threshold: 1, Interval: 5 * time.Minute, Enabled: true}
	if p := principal(r); p != nil {
		a.CreatedBy = p.User.Email
	}
	if err := in.apply(&a); err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	id, err := s.alerts.CreateAlert(r.Context(), a)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	a.ID = id
	writeJSON(w, 201, alertJSON(a))
}

func (s *Server) alertPatch(w http.ResponseWriter, r *http.Request) {
	if !s.canEditAlerts(r) {
		writeJSON(w, 403, map[string]string{"error": "editor role required"})
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad alert id"})
		return
	}
	rules, err := s.alerts.Alerts(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	var cur *meta.Alert
	for i := range rules {
		if rules[i].ID == id {
			cur = &rules[i]
			break
		}
	}
	if cur == nil {
		writeJSON(w, 404, map[string]string{"error": "no such alert"})
		return
	}
	var in alertIn
	if !decode(w, r, &in) {
		return
	}
	if err := in.apply(cur); err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	if err := s.alerts.UpdateAlert(r.Context(), *cur); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, alertJSON(*cur))
}

func (s *Server) alertDelete(w http.ResponseWriter, r *http.Request) {
	if !s.canEditAlerts(r) {
		writeJSON(w, 403, map[string]string{"error": "editor role required"})
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad alert id"})
		return
	}
	if err := s.alerts.DeleteAlert(r.Context(), id); err != nil {
		writeJSON(w, 404, map[string]string{"error": "no such alert"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
