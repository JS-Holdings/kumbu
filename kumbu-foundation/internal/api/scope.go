package api

import (
	"errors"
	"net/http"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

// Scoped access (AUTH.md section 8.2): a principal's scope is a
// selectors-only kq expression ANDed into every query AST before it reaches
// any backend. There is no read path that skips this — search, live tail,
// histogram, apps, instances, values and resources all pass through here.

// ValidateScope enforces the selectors-only rule when an admin sets a scope.
func ValidateScope(s string) error {
	if s == "" {
		return nil
	}
	q, err := query.Parse(s)
	if err != nil {
		return err
	}
	if len(q.Lines) > 0 || len(q.Fields) > 0 {
		return errors.New("a scope must contain only label selectors, e.g. {app=~\"team-a/.*\"}")
	}
	if len(q.Selectors) == 0 {
		return errors.New("a scope needs at least one selector, e.g. {app=~\"team-a/.*\"}")
	}
	return nil
}

// scopeOf returns the principal's parsed scope selectors ("" or auth-off →
// nil). An unparsable stored scope fails CLOSED: match nothing.
func (s *Server) scopeOf(r *http.Request) ([]query.Matcher, bool) {
	p := principal(r)
	if p == nil || p.User.Scope == "" {
		return nil, true
	}
	q, err := query.Parse(p.User.Scope)
	if err != nil || len(q.Selectors) == 0 {
		return nil, false
	}
	return q.Selectors, true
}

// applyScope ANDs the scope into a query. Returns false when the scope is
// broken (fail closed).
func (s *Server) applyScope(r *http.Request, q *query.Query) bool {
	sel, ok := s.scopeOf(r)
	if !ok {
		return false
	}
	q.Selectors = append(q.Selectors, sel...)
	return true
}

// scopeMatcher compiles the scope into a predicate over pseudo-events, used
// to filter derived views (apps, instances, resources). ok=false → fail
// closed; a nil matcher means unscoped.
func (s *Server) scopeMatcher(r *http.Request) (store.Matcher, bool) {
	sel, ok := s.scopeOf(r)
	if !ok {
		return nil, false
	}
	if sel == nil {
		return nil, true
	}
	m, err := store.CompileMatcher(query.Query{Selectors: sel})
	if err != nil {
		return nil, false
	}
	return m, true
}

// appVisible: an app is in scope when any of its (app, host) pairs matches.
func appVisible(m store.Matcher, key string, hosts []string) bool {
	if m == nil {
		return true
	}
	if len(hosts) == 0 {
		return m(store.LogEvent{App: key})
	}
	for _, h := range hosts {
		if m(store.LogEvent{App: key, Host: h}) {
			return true
		}
	}
	return false
}

func scopeDenied(w http.ResponseWriter) {
	writeJSON(w, 403, map[string]string{"error": "your scope is invalid — ask an admin to fix it"})
}
