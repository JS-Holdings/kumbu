// Package auth is the optional built-in authentication of AUTH.md: users +
// Argon2id passwords, hashed server-revocable sessions, single-use invites,
// personal API tokens, and roles. Off by default; the API mounts it only
// when auth.mode is builtin. OIDC/forward-auth and the audit log are v0.4b.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/meta"
)

// Roles, deliberately few (AUTH.md section 8.1).
const (
	RoleAdmin  = "admin"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

func validRole(r string) bool { return r == RoleAdmin || r == RoleEditor || r == RoleViewer }

// ErrUnauthorized means no valid session/token; ErrForbidden means the
// principal lacks the role.
var (
	ErrUnauthorized = errors.New("auth: unauthorized")
	ErrForbidden    = errors.New("auth: forbidden")
)

// Principal is the authenticated caller.
type Principal struct {
	User     meta.User
	ViaToken bool // bearer token (CSRF-immune) vs session cookie
}

// Config tunes the service.
type Config struct {
	SessionTTL   time.Duration // default 168h
	InviteTTL    time.Duration // default 72h
	CookieSecure bool          // __Host- + Secure cookie (needs TLS or localhost)

	// Forward-auth (AUTH.md section 10). When set, identity comes from
	// UserHeader — but only from TrustedProxies; login/bootstrap are off.
	ForwardProxies []*net.IPNet
	UserHeader     string // e.g. X-Forwarded-Email
	RoleHeader     string // optional; value containing a role name maps to it
	DefaultRole    string // auto-provision role, default viewer
}

// Forward reports whether the service trusts a proxy for identity.
func (s *Service) Forward() bool { return len(s.cfg.ForwardProxies) > 0 }

// Service implements the flows over the metadata store.
type Service struct {
	m   *meta.Store
	cfg Config
	lim *limiter

	bootstrapToken string // one-time, in-memory; "" once an admin exists
}

// CookieName depends on Secure: the __Host- prefix is only valid with it.
func (s *Service) CookieName() string {
	if s.cfg.CookieSecure {
		return "__Host-kumbu_session"
	}
	return "kumbu_session"
}

const csrfCookie = "kumbu_csrf"

func New(m *meta.Store, cfg Config) *Service {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 168 * time.Hour
	}
	if cfg.InviteTTL <= 0 {
		cfg.InviteTTL = 72 * time.Hour
	}
	if cfg.DefaultRole == "" {
		cfg.DefaultRole = RoleViewer
	}
	return &Service{m: m, cfg: cfg, lim: newLimiter()}
}

// Audit records a control-plane event; failures are logged, never fatal.
func (s *Service) Audit(ctx context.Context, actor, action, detail, ip string) {
	if err := s.m.Audit(ctx, meta.AuditEntry{Actor: actor, Action: action, Detail: detail, IP: ip}); err != nil {
		log.Printf("kumbu: audit: %v", err)
	}
}

// --- bootstrap (AUTH.md section 5) ---

// Bootstrap ensures a first admin can exist: env credentials create one
// directly; otherwise a one-time token is generated and printed, unlocking
// POST /api/auth/bootstrap exactly once.
func (s *Service) Bootstrap(ctx context.Context, envEmail, envPassword string) error {
	n, err := s.m.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if envEmail != "" && envPassword != "" {
		if _, err := s.createUser(ctx, envEmail, "", envPassword, RoleAdmin); err != nil {
			return err
		}
		log.Printf("kumbu: auth: created initial admin %s from environment", envEmail)
		return nil
	}
	s.bootstrapToken = newToken()
	log.Printf("kumbu: auth: no users yet — create the first admin with this ONE-TIME bootstrap token:\n\n    %s\n", s.bootstrapToken)
	return nil
}

// BootstrapNeeded reports whether the first-admin screen should show.
func (s *Service) BootstrapNeeded(ctx context.Context) bool {
	n, err := s.m.CountUsers(ctx)
	return err == nil && n == 0
}

// BootstrapCreate consumes the one-time token to create the first admin.
func (s *Service) BootstrapCreate(ctx context.Context, token, email, password string) (meta.User, error) {
	if s.bootstrapToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.bootstrapToken)) != 1 {
		return meta.User{}, errors.New("invalid bootstrap token")
	}
	if n, err := s.m.CountUsers(ctx); err != nil || n > 0 {
		return meta.User{}, errors.New("an admin already exists")
	}
	u, err := s.createUser(ctx, email, "", password, RoleAdmin)
	if err != nil {
		return meta.User{}, err
	}
	s.bootstrapToken = "" // burned
	return u, nil
}

func (s *Service) createUser(ctx context.Context, email, name, password, role string) (meta.User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || !strings.Contains(email, "@") {
		return meta.User{}, errors.New("a valid email is required")
	}
	if len(password) < 8 {
		return meta.User{}, errors.New("password must be at least 8 characters")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return meta.User{}, err
	}
	u := meta.User{Email: email, Name: name, PassHash: hash, Role: role, CreatedAt: time.Now()}
	id, err := s.m.CreateUser(ctx, u)
	if err != nil {
		return meta.User{}, err
	}
	u.ID = id
	return u, nil
}

// --- sessions ---

// Login verifies credentials and mints a session, guarded by per-account and
// per-IP lockout. The raw token goes to the cookie; only its hash is stored.
func (s *Service) Login(ctx context.Context, email, password, ip string) (string, meta.User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if err := s.lim.check("u:" + email); err != nil {
		return "", meta.User{}, err
	}
	if err := s.lim.check("ip:" + ip); err != nil {
		return "", meta.User{}, err
	}
	u, err := s.m.UserByEmail(ctx, email)
	if err != nil || u.Disabled || u.PassHash == "" || !verifyPassword(password, u.PassHash) {
		s.lim.fail("u:" + email)
		s.lim.fail("ip:" + ip)
		s.Audit(ctx, "", "login_failed", email, ip)
		// One failure shape: no user-enumeration oracle.
		return "", meta.User{}, errors.New("invalid email or password")
	}
	s.lim.ok("u:" + email)
	s.lim.ok("ip:" + ip)
	tok := newToken()
	err = s.m.CreateSession(ctx, meta.Session{
		TokenHash: hashToken(tok), UserID: u.ID,
		ExpiresAt: time.Now().Add(s.cfg.SessionTTL),
	})
	if err != nil {
		return "", meta.User{}, err
	}
	s.Audit(ctx, u.Email, "login", "", ip)
	return tok, u, nil
}

func (s *Service) Logout(ctx context.Context, rawToken string) {
	_ = s.m.DeleteSession(ctx, hashToken(rawToken))
}

// Authenticate resolves a request to a principal: forward-auth headers (when
// configured and the peer is a trusted proxy), else bearer token, else
// session cookie.
func (s *Service) Authenticate(r *http.Request) (*Principal, error) {
	ctx := r.Context()
	if s.Forward() {
		return s.authenticateForward(r)
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		u, err := s.m.TokenUser(ctx, hashToken(strings.TrimPrefix(h, "Bearer ")))
		if err != nil || u.Disabled {
			return nil, ErrUnauthorized
		}
		return &Principal{User: u, ViaToken: true}, nil
	}
	if c, err := r.Cookie(s.CookieName()); err == nil {
		u, err := s.m.SessionUser(ctx, hashToken(c.Value))
		if err != nil || u.Disabled {
			return nil, ErrUnauthorized
		}
		return &Principal{User: u}, nil
	}
	return nil, ErrUnauthorized
}

// authenticateForward trusts the identity header — but only when the direct
// peer is inside trusted_proxies; anything else is unauthenticated, which is
// the whole guard against header spoofing (AUTH.md section 10). Unknown
// emails are auto-provisioned with the default role (no password — they can
// never log in directly).
func (s *Service) authenticateForward(r *http.Request) (*Principal, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	trusted := false
	for _, n := range s.cfg.ForwardProxies {
		if ip != nil && n.Contains(ip) {
			trusted = true
			break
		}
	}
	if !trusted {
		return nil, ErrUnauthorized
	}
	email := strings.TrimSpace(strings.ToLower(r.Header.Get(s.cfg.UserHeader)))
	if email == "" {
		return nil, ErrUnauthorized
	}
	ctx := r.Context()
	u, err := s.m.UserByEmail(ctx, email)
	if errors.Is(err, meta.ErrNotFound) {
		role := s.cfg.DefaultRole
		if s.cfg.RoleHeader != "" {
			if r := roleFromHeader(r.Header.Get(s.cfg.RoleHeader)); r != "" {
				role = r
			}
		}
		id, cerr := s.m.CreateUser(ctx, meta.User{Email: email, Role: role, CreatedAt: time.Now()})
		if cerr != nil {
			return nil, cerr
		}
		u, err = s.m.UserByID(ctx, id)
		s.Audit(ctx, email, "provisioned", "via forward-auth, role "+role, host)
	}
	if err != nil || u.Disabled {
		return nil, ErrUnauthorized
	}
	// The proxy is the authority — CSRF double-submit doesn't apply.
	return &Principal{User: u, ViaToken: true}, nil
}

// roleFromHeader maps a groups-style header value to the strongest role it
// names.
func roleFromHeader(v string) string {
	v = strings.ToLower(v)
	for _, r := range []string{RoleAdmin, RoleEditor, RoleViewer} {
		if strings.Contains(v, r) {
			return r
		}
	}
	return ""
}

// SetSessionCookies writes the session + CSRF cookies (CSRF is readable by
// JS on purpose — double-submit).
func (s *Service) SetSessionCookies(w http.ResponseWriter, rawToken string) {
	http.SetCookie(w, &http.Cookie{
		Name: s.CookieName(), Value: rawToken, Path: "/",
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
		MaxAge: int(s.cfg.SessionTTL.Seconds()),
	})
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: newToken(), Path: "/",
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
		MaxAge: int(s.cfg.SessionTTL.Seconds()),
	})
}

// ClearSessionCookies expires them.
func (s *Service) ClearSessionCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.CookieName(), Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	http.SetCookie(w, &http.Cookie{Name: csrfCookie, Value: "", Path: "/",
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// CheckCSRF enforces double-submit for mutating requests under cookie auth
// (bearer callers are immune by construction).
func CheckCSRF(r *http.Request, p *Principal) error {
	if p.ViaToken || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil
	}
	c, err := r.Cookie(csrfCookie)
	if err != nil || c.Value == "" ||
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.Header.Get("X-CSRF-Token"))) != 1 {
		return errors.New("auth: missing or wrong CSRF token")
	}
	return nil
}

// --- invites (AUTH.md section 6) ---

// CreateInvite mints a single-use, expiring invite; the raw token is
// returned exactly once for the link.
func (s *Service) CreateInvite(ctx context.Context, by meta.User, email, role string) (string, meta.Invite, error) {
	if !validRole(role) {
		return "", meta.Invite{}, fmt.Errorf("unknown role %q", role)
	}
	tok := newToken()
	in := meta.Invite{
		TokenHash: hashToken(tok),
		Email:     strings.TrimSpace(strings.ToLower(email)),
		Role:      role,
		ExpiresAt: time.Now().Add(s.cfg.InviteTTL),
		CreatedBy: by.ID,
	}
	id, err := s.m.CreateInvite(ctx, in)
	if err != nil {
		return "", meta.Invite{}, err
	}
	in.ID = id
	return tok, in, nil
}

// AcceptInvite burns a live invite and creates the account with the invite's
// preassigned role — acceptance can never escalate.
func (s *Service) AcceptInvite(ctx context.Context, rawToken, email, name, password string) (meta.User, error) {
	in, err := s.m.InviteByTokenHash(ctx, hashToken(rawToken))
	if err != nil {
		return meta.User{}, errors.New("invalid or expired invite")
	}
	switch {
	case !in.UsedAt.IsZero(), !in.RevokedAt.IsZero(), time.Now().After(in.ExpiresAt):
		return meta.User{}, errors.New("invalid or expired invite")
	case in.Email != "" && in.Email != strings.TrimSpace(strings.ToLower(email)):
		return meta.User{}, errors.New("this invite is pinned to a different email address")
	}
	if err := s.m.UseInvite(ctx, in.ID); err != nil {
		return meta.User{}, errors.New("invite already used")
	}
	return s.createUser(ctx, email, name, password, in.Role)
}

// --- API tokens ---

// CreateToken mints a personal token; raw value returned exactly once.
func (s *Service) CreateToken(ctx context.Context, u meta.User, name string) (string, meta.Token, error) {
	tok := "kumbu_" + newToken()
	t := meta.Token{TokenHash: hashToken(tok), UserID: u.ID, Name: name}
	id, err := s.m.CreateToken(ctx, t)
	if err != nil {
		return "", meta.Token{}, err
	}
	t.ID = id
	return tok, t, nil
}

// --- user management rules ---

// UpdateRole changes a user's role, refusing to demote the last admin.
func (s *Service) UpdateRole(ctx context.Context, id int64, role string) error {
	if !validRole(role) {
		return fmt.Errorf("unknown role %q", role)
	}
	u, err := s.m.UserByID(ctx, id)
	if err != nil {
		return err
	}
	if u.Role == RoleAdmin && role != RoleAdmin {
		if err := s.notLastAdmin(ctx); err != nil {
			return err
		}
	}
	u.Role = role
	return s.m.UpdateUser(ctx, u)
}

// SetDisabled flips account state; disabling kills sessions immediately and
// refuses to disable the last admin.
func (s *Service) SetDisabled(ctx context.Context, id int64, disabled bool) error {
	u, err := s.m.UserByID(ctx, id)
	if err != nil {
		return err
	}
	if disabled && u.Role == RoleAdmin {
		if err := s.notLastAdmin(ctx); err != nil {
			return err
		}
	}
	u.Disabled = disabled
	if err := s.m.UpdateUser(ctx, u); err != nil {
		return err
	}
	if disabled {
		_ = s.m.DeleteUserSessions(ctx, id)
	}
	return nil
}

// DeleteUser removes an account (never the last admin).
func (s *Service) DeleteUser(ctx context.Context, id int64) error {
	u, err := s.m.UserByID(ctx, id)
	if err != nil {
		return err
	}
	if u.Role == RoleAdmin {
		if err := s.notLastAdmin(ctx); err != nil {
			return err
		}
	}
	return s.m.DeleteUser(ctx, id)
}

// ChangePassword verifies the old password and sets a new one.
func (s *Service) ChangePassword(ctx context.Context, u meta.User, oldPass, newPass string) error {
	if !verifyPassword(oldPass, u.PassHash) {
		return errors.New("current password is wrong")
	}
	if len(newPass) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	hash, err := hashPassword(newPass)
	if err != nil {
		return err
	}
	u.PassHash = hash
	return s.m.UpdateUser(ctx, u)
}

func (s *Service) notLastAdmin(ctx context.Context) error {
	n, err := s.m.CountAdmins(ctx)
	if err != nil {
		return err
	}
	if n <= 1 {
		return errors.New("cannot remove the last admin")
	}
	return nil
}

// Meta exposes the store for the HTTP layer's list endpoints.
func (s *Service) Meta() *meta.Store { return s.m }

// --- token plumbing ---

// newToken is 256 bits of hex.
func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("auth: crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// hashToken is how tokens rest in the store (AUTH.md section 11).
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
