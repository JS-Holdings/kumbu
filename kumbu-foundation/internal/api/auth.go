package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/auth"
	"github.com/js-holdings/kumbu/internal/meta"
)

// WithAuth gates every API endpoint behind the service and mounts the auth,
// user, invite and token routes (AUTH.md section 12).
func WithAuth(svc *auth.Service) Option { return func(s *Server) { s.auth = svc } }

type ctxKey int

const principalKey ctxKey = 1

func principal(r *http.Request) *auth.Principal {
	p, _ := r.Context().Value(principalKey).(*auth.Principal)
	return p
}

// publicAPI lists the endpoints reachable without a session: login, the
// bootstrap flow, invite acceptance, and nothing else.
func publicAPI(method, path string) bool {
	switch {
	case method == http.MethodPost && path == "/api/auth/login",
		path == "/api/auth/bootstrap",
		method == http.MethodPost && path == "/api/invites/accept":
		return true
	}
	return false
}

// adminAPI lists the endpoints requiring the admin role. Reads and
// self-service stay role-free; log-domain data is readable by every role.
func adminAPI(method, path string) bool {
	switch {
	case strings.HasPrefix(path, "/api/users"),
		strings.HasPrefix(path, "/api/invites") && path != "/api/invites/accept",
		path == "/api/audit",
		path == "/api/hosts" && method != http.MethodGet:
		return true
	}
	return false
}

// guard is the auth middleware: static UI stays open (it must render the
// login screen), every /api route demands a principal, mutations under
// cookie auth demand CSRF, admin routes demand the role.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gated := strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/metrics"
		if s.auth == nil || !gated || publicAPI(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		p, err := s.auth.Authenticate(r)
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": "authentication required"})
			return
		}
		if err := auth.CheckCSRF(r, p); err != nil {
			writeJSON(w, 403, map[string]string{"error": "CSRF check failed"})
			return
		}
		if adminAPI(r.Method, r.URL.Path) && p.User.Role != auth.RoleAdmin {
			writeJSON(w, 403, map[string]string{"error": "admin role required"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	})
}

func (s *Server) authRoutes() {
	s.mux.HandleFunc("POST /api/auth/login", s.login)
	s.mux.HandleFunc("POST /api/auth/logout", s.logout)
	s.mux.HandleFunc("GET /api/auth/me", s.me)
	s.mux.HandleFunc("POST /api/auth/password", s.password)
	s.mux.HandleFunc("GET /api/auth/bootstrap", s.bootstrapStatus)
	s.mux.HandleFunc("POST /api/auth/bootstrap", s.bootstrapCreate)
	s.mux.HandleFunc("GET /api/users", s.usersList)
	s.mux.HandleFunc("PATCH /api/users/{id}", s.userPatch)
	s.mux.HandleFunc("DELETE /api/users/{id}", s.userDelete)
	s.mux.HandleFunc("GET /api/invites", s.invitesList)
	s.mux.HandleFunc("POST /api/invites", s.inviteCreate)
	s.mux.HandleFunc("DELETE /api/invites/{id}", s.inviteRevoke)
	s.mux.HandleFunc("POST /api/invites/accept", s.inviteAccept)
	s.mux.HandleFunc("GET /api/tokens", s.tokensList)
	s.mux.HandleFunc("POST /api/tokens", s.tokenCreate)
	s.mux.HandleFunc("DELETE /api/tokens/{id}", s.tokenRevoke)
	s.mux.HandleFunc("GET /api/audit", s.auditList)
}

func ifStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// auditList serves the newest control-plane events (admin).
func (s *Server) auditList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	entries, err := s.auth.Meta().AuditList(r.Context(), limit)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"ts": e.Time.UnixMilli(), "actor": e.Actor, "action": e.Action,
			"detail": e.Detail, "ip": e.IP,
		})
	}
	writeJSON(w, 200, map[string]any{"audit": out})
}

// clientIP is the direct peer (rate-limit key + audit field).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad JSON body"})
		return false
	}
	return true
}

func userJSON(u meta.User) map[string]any {
	return map[string]any{
		"id": u.ID, "email": u.Email, "name": u.Name, "role": u.Role,
		"scope": u.Scope, "disabled": u.Disabled, "created_at": u.CreatedAt.UnixMilli(),
	}
}

// --- session endpoints ---

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Email, Password string }
	if !decode(w, r, &in) {
		return
	}
	tok, u, err := s.auth.Login(r.Context(), in.Email, in.Password, clientIP(r))
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": err.Error()})
		return
	}
	s.auth.SetSessionCookies(w, tok)
	writeJSON(w, 200, map[string]any{"user": userJSON(u)})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.auth.CookieName()); err == nil {
		s.auth.Logout(r.Context(), c.Value)
	}
	s.auth.ClearSessionCookies(w)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	writeJSON(w, 200, map[string]any{"user": userJSON(p.User), "via_token": p.ViaToken})
}

func (s *Server) password(w http.ResponseWriter, r *http.Request) {
	var in struct{ Old, New string }
	if !decode(w, r, &in) {
		return
	}
	if err := s.auth.ChangePassword(r.Context(), principal(r).User, in.Old, in.New); err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- bootstrap ---

func (s *Server) bootstrapStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"needed": s.auth.BootstrapNeeded(r.Context())})
}

func (s *Server) bootstrapCreate(w http.ResponseWriter, r *http.Request) {
	var in struct{ Token, Email, Password string }
	if !decode(w, r, &in) {
		return
	}
	u, err := s.auth.BootstrapCreate(r.Context(), in.Token, in.Email, in.Password)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	// Log the fresh admin straight in.
	tok, _, err := s.auth.Login(r.Context(), in.Email, in.Password, clientIP(r))
	if err == nil {
		s.auth.SetSessionCookies(w, tok)
	}
	s.auth.Audit(r.Context(), in.Email, "bootstrap", "first admin created", clientIP(r))
	writeJSON(w, 201, map[string]any{"user": userJSON(u)})
}

// --- users (admin) ---

func (s *Server) usersList(w http.ResponseWriter, r *http.Request) {
	users, err := s.auth.Meta().Users(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		out = append(out, userJSON(u))
	}
	writeJSON(w, 200, map[string]any{"users": out})
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) userPatch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad user id"})
		return
	}
	var in struct {
		Role     *string
		Disabled *bool
		Scope    *string
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Scope != nil {
		if err := ValidateScope(*in.Scope); err != nil {
			writeJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		u, err := s.auth.Meta().UserByID(r.Context(), id)
		if err != nil {
			writeJSON(w, 422, map[string]string{"error": "user not found"})
			return
		}
		u.Scope = *in.Scope
		if err := s.auth.Meta().UpdateUser(r.Context(), u); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		s.auth.Audit(r.Context(), principal(r).User.Email, "scope_changed",
			fmt.Sprintf("user %d → %q", id, *in.Scope), clientIP(r))
	}
	if in.Role != nil {
		if err := s.auth.UpdateRole(r.Context(), id, *in.Role); err != nil {
			writeJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		s.auth.Audit(r.Context(), principal(r).User.Email, "role_changed",
			fmt.Sprintf("user %d → %s", id, *in.Role), clientIP(r))
	}
	if in.Disabled != nil {
		if err := s.auth.SetDisabled(r.Context(), id, *in.Disabled); err != nil {
			writeJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		s.auth.Audit(r.Context(), principal(r).User.Email, "user_disabled",
			fmt.Sprintf("user %d disabled=%v", id, *in.Disabled), clientIP(r))
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) userDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad user id"})
		return
	}
	if id == principal(r).User.ID {
		writeJSON(w, 422, map[string]string{"error": "cannot delete yourself"})
		return
	}
	if err := s.auth.DeleteUser(r.Context(), id); err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	s.auth.Audit(r.Context(), principal(r).User.Email, "user_deleted",
		fmt.Sprintf("user %d", id), clientIP(r))
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- invites ---

func (s *Server) invitesList(w http.ResponseWriter, r *http.Request) {
	invites, err := s.auth.Meta().Invites(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(invites))
	for _, in := range invites {
		state := "pending"
		switch {
		case !in.UsedAt.IsZero():
			state = "accepted"
		case !in.RevokedAt.IsZero():
			state = "revoked"
		case time.Now().After(in.ExpiresAt):
			state = "expired"
		}
		out = append(out, map[string]any{
			"id": in.ID, "email": in.Email, "role": in.Role, "state": state,
			"expires_at": in.ExpiresAt.UnixMilli(), "created_at": in.CreatedAt.UnixMilli(),
		})
	}
	writeJSON(w, 200, map[string]any{"invites": out})
}

func (s *Server) inviteCreate(w http.ResponseWriter, r *http.Request) {
	var in struct{ Email, Role string }
	if !decode(w, r, &in) {
		return
	}
	if in.Role == "" {
		in.Role = auth.RoleViewer
	}
	tok, inv, err := s.auth.CreateInvite(r.Context(), principal(r).User, in.Email, in.Role)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	s.auth.Audit(r.Context(), principal(r).User.Email, "invite_created",
		"role "+inv.Role+ifStr(inv.Email != "", ", pinned to "+inv.Email, ""), clientIP(r))
	// The raw token appears exactly once — in this response, for the link.
	writeJSON(w, 201, map[string]any{
		"id": inv.ID, "token": tok, "role": inv.Role, "email": inv.Email,
		"expires_at": inv.ExpiresAt.UnixMilli(),
	})
}

func (s *Server) inviteRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad invite id"})
		return
	}
	if err := s.auth.Meta().RevokeInvite(r.Context(), id); err != nil {
		writeJSON(w, 422, map[string]string{"error": "invite not found or already used"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) inviteAccept(w http.ResponseWriter, r *http.Request) {
	var in struct{ Token, Email, Name, Password string }
	if !decode(w, r, &in) {
		return
	}
	u, err := s.auth.AcceptInvite(r.Context(), in.Token, in.Email, in.Name, in.Password)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	tok, _, err := s.auth.Login(r.Context(), in.Email, in.Password, clientIP(r))
	if err == nil {
		s.auth.SetSessionCookies(w, tok)
	}
	s.auth.Audit(r.Context(), u.Email, "invite_accepted", "role "+u.Role, clientIP(r))
	writeJSON(w, 201, map[string]any{"user": userJSON(u)})
}

// --- personal API tokens ---

func (s *Server) tokensList(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.auth.Meta().Tokens(r.Context(), principal(r).User.ID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		e := map[string]any{"id": t.ID, "name": t.Name, "created_at": t.CreatedAt.UnixMilli()}
		if !t.LastUsed.IsZero() {
			e["last_used"] = t.LastUsed.UnixMilli()
		}
		out = append(out, e)
	}
	writeJSON(w, 200, map[string]any{"tokens": out})
}

func (s *Server) tokenCreate(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeJSON(w, 422, map[string]string{"error": "token name is required"})
		return
	}
	raw, t, err := s.auth.CreateToken(r.Context(), principal(r).User, in.Name)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 201, map[string]any{"id": t.ID, "name": t.Name, "token": raw}) // shown once
}

func (s *Server) tokenRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "bad token id"})
		return
	}
	if err := s.auth.Meta().RevokeToken(r.Context(), principal(r).User.ID, id); err != nil {
		writeJSON(w, 422, map[string]string{"error": "token not found"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
