package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Metric is one Prometheus sample; the provider (cmd) assembles them from
// the engine, hub and host manager so this package stays dependency-light.
type Metric struct {
	Name   string
	Help   string
	Type   string // counter | gauge
	Value  float64
	Labels map[string]string
}

// WithMetricsFunc enables GET /metrics (Prometheus text format). When auth
// is on the endpoint is gated like everything else — scrape with a bearer
// token.
func WithMetricsFunc(f func() []Metric) Option { return func(s *Server) { s.metrics = f } }

func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if s.metrics == nil {
		http.NotFound(w, r)
		return
	}
	ms := s.metrics()
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	seen := map[string]bool{}
	for _, m := range ms {
		if !seen[m.Name] {
			seen[m.Name] = true
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", m.Name, m.Help, m.Name, m.Type)
		}
		if len(m.Labels) == 0 {
			fmt.Fprintf(w, "%s %g\n", m.Name, m.Value)
			continue
		}
		keys := make([]string, 0, len(m.Labels))
		for k := range m.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, fmt.Sprintf("%s=%q", k, m.Labels[k]))
		}
		fmt.Fprintf(w, "%s{%s} %g\n", m.Name, strings.Join(pairs, ","), m.Value)
	}
}
