package auth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/meta"
)

func newSvc(t *testing.T) (*Service, *meta.Store) {
	t.Helper()
	m, err := meta.Open(context.Background(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return New(m, Config{}), m
}

func TestPasswordRoundtrip(t *testing.T) {
	h, err := hashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !verifyPassword("correct horse battery staple", h) {
		t.Fatal("right password rejected")
	}
	if verifyPassword("wrong", h) {
		t.Fatal("wrong password accepted")
	}
	if verifyPassword("anything", "garbage") {
		t.Fatal("garbage hash accepted")
	}
}

func TestBootstrapAndLogin(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()

	if !svc.BootstrapNeeded(ctx) {
		t.Fatal("fresh store should need bootstrap")
	}
	if err := svc.Bootstrap(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if svc.bootstrapToken == "" {
		t.Fatal("expected a printed bootstrap token")
	}
	if _, err := svc.BootstrapCreate(ctx, "wrong-token", "a@b.co", "password123"); err == nil {
		t.Fatal("wrong bootstrap token accepted")
	}
	u, err := svc.BootstrapCreate(ctx, svc.bootstrapToken, "admin@example.com", "password123")
	if err != nil {
		t.Fatal(err)
	}
	if u.Role != RoleAdmin {
		t.Fatalf("first user role = %s", u.Role)
	}
	if svc.bootstrapToken != "" {
		t.Fatal("bootstrap token must burn after use")
	}
	if svc.BootstrapNeeded(ctx) {
		t.Fatal("bootstrap still needed after admin exists")
	}

	tok, _, err := svc.Login(ctx, "Admin@Example.com", "password123", "1.2.3.4") // case-insensitive email
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.m.SessionUser(ctx, hashToken(tok))
	if err != nil || got.Email != "admin@example.com" {
		t.Fatalf("session lookup: %v %v", got, err)
	}
	if _, _, err := svc.Login(ctx, "admin@example.com", "nope", "1.2.3.4"); err == nil {
		t.Fatal("wrong password logged in")
	}

	svc.Logout(ctx, tok)
	if _, err := svc.m.SessionUser(ctx, hashToken(tok)); err == nil {
		t.Fatal("session survived logout")
	}
}

func TestEnvBootstrap(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	if err := svc.Bootstrap(ctx, "ops@example.com", "hunter22222"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Login(ctx, "ops@example.com", "hunter22222", "1.2.3.4"); err != nil {
		t.Fatalf("env-bootstrapped admin cannot log in: %v", err)
	}
}

func TestInviteLifecycle(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	admin, err := svc.createUser(ctx, "admin@x.co", "", "password123", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}

	tok, inv, err := svc.CreateInvite(ctx, admin, "dev@x.co", RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	// pinned email enforced
	if _, err := svc.AcceptInvite(ctx, tok, "other@x.co", "", "password123"); err == nil {
		t.Fatal("email pin not enforced")
	}
	u, err := svc.AcceptInvite(ctx, tok, "dev@x.co", "Dev", "password123")
	if err != nil {
		t.Fatal(err)
	}
	if u.Role != RoleEditor {
		t.Fatalf("invite role not applied: %s", u.Role)
	}
	// single use
	if _, err := svc.AcceptInvite(ctx, tok, "dev2@x.co", "", "password123"); err == nil {
		t.Fatal("invite accepted twice")
	}
	_ = inv

	// expired invites rejected (1ns TTL → expired by the time it's used)
	expired := New(svc.m, Config{InviteTTL: time.Nanosecond})
	tok2, _, _ := expired.CreateInvite(ctx, admin, "", RoleViewer)
	time.Sleep(time.Millisecond)
	if _, err := svc.AcceptInvite(ctx, tok2, "late@x.co", "", "password123"); err == nil {
		t.Fatal("expired invite accepted")
	}
	// revoked invites rejected
	tok3, inv3, _ := svc.CreateInvite(ctx, admin, "", RoleViewer)
	if err := svc.m.RevokeInvite(ctx, inv3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, tok3, "z@x.co", "", "password123"); err == nil {
		t.Fatal("revoked invite accepted")
	}
}

func TestLastAdminGuards(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	admin, _ := svc.createUser(ctx, "admin@x.co", "", "password123", RoleAdmin)
	viewer, _ := svc.createUser(ctx, "v@x.co", "", "password123", RoleViewer)

	if err := svc.UpdateRole(ctx, admin.ID, RoleViewer); err == nil {
		t.Fatal("demoted the last admin")
	}
	if err := svc.SetDisabled(ctx, admin.ID, true); err == nil {
		t.Fatal("disabled the last admin")
	}
	if err := svc.DeleteUser(ctx, admin.ID); err == nil {
		t.Fatal("deleted the last admin")
	}
	// promote the viewer → demoting the original admin is now fine
	if err := svc.UpdateRole(ctx, viewer.ID, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateRole(ctx, admin.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
}

func TestDisableKillsSessions(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	admin, _ := svc.createUser(ctx, "admin@x.co", "", "password123", RoleAdmin)
	_, _ = svc.createUser(ctx, "u@x.co", "", "password123", RoleViewer)
	_ = admin
	tok, u, err := svc.Login(ctx, "u@x.co", "password123", "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetDisabled(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.m.SessionUser(ctx, hashToken(tok)); err == nil {
		t.Fatal("disabled user's session still valid")
	}
}

func TestAPITokens(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	u, _ := svc.createUser(ctx, "u@x.co", "", "password123", RoleViewer)
	raw, tk, err := svc.CreateToken(ctx, u, "ci")
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.m.TokenUser(ctx, hashToken(raw))
	if err != nil || got.ID != u.ID {
		t.Fatalf("token lookup: %v %v", got, err)
	}
	if err := svc.m.RevokeToken(ctx, u.ID, tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.m.TokenUser(ctx, hashToken(raw)); err == nil {
		t.Fatal("revoked token still works")
	}
}

func TestLoginLockout(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	if _, err := svc.createUser(ctx, "u@x.co", "", "password123", RoleViewer); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < limitFreeFails; i++ {
		if _, _, err := svc.Login(ctx, "u@x.co", "wrong", "9.9.9.9"); err == nil {
			t.Fatal("wrong password accepted")
		}
	}
	// Locked now — even the RIGHT password is refused, from any IP (account
	// lock) and for any account from that IP (IP lock).
	if _, _, err := svc.Login(ctx, "u@x.co", "password123", "8.8.8.8"); err == nil ||
		!strings.Contains(err.Error(), "locked") {
		t.Fatalf("account not locked: %v", err)
	}
	if _, _, err := svc.Login(ctx, "other@x.co", "password123", "9.9.9.9"); err == nil ||
		!strings.Contains(err.Error(), "locked") {
		t.Fatalf("ip not locked: %v", err)
	}
	// Simulate the lockout elapsing.
	svc.lim.now = func() time.Time { return time.Now().Add(limitMax + time.Minute) }
	if _, _, err := svc.Login(ctx, "u@x.co", "password123", "9.9.9.9"); err != nil {
		t.Fatalf("login after lockout window: %v", err)
	}
}

func TestForwardAuth(t *testing.T) {
	svc, m := newSvc(t)
	_, cidr, _ := net.ParseCIDR("127.0.0.0/8")
	fwd := New(m, Config{
		ForwardProxies: []*net.IPNet{cidr},
		UserHeader:     "X-Forwarded-Email",
		RoleHeader:     "X-Forwarded-Groups",
	})
	_ = svc

	req := func(remote, email, groups string) *http.Request {
		r := httptest.NewRequest("GET", "/api/logs", nil)
		r.RemoteAddr = remote
		if email != "" {
			r.Header.Set("X-Forwarded-Email", email)
		}
		if groups != "" {
			r.Header.Set("X-Forwarded-Groups", groups)
		}
		return r
	}

	// Untrusted peer: header ignored entirely.
	if _, err := fwd.Authenticate(req("10.1.2.3:1234", "evil@x.co", "admin")); err == nil {
		t.Fatal("untrusted proxy trusted")
	}
	// Trusted peer, no header → unauthenticated.
	if _, err := fwd.Authenticate(req("127.0.0.1:1234", "", "")); err == nil {
		t.Fatal("empty header authenticated")
	}
	// Trusted peer + header → auto-provisioned with mapped role.
	p, err := fwd.Authenticate(req("127.0.0.1:1234", "dev@x.co", "engineering,editor"))
	if err != nil {
		t.Fatal(err)
	}
	if p.User.Email != "dev@x.co" || p.User.Role != RoleEditor {
		t.Fatalf("provisioned wrong: %+v", p.User)
	}
	// Second request reuses the same account.
	p2, err := fwd.Authenticate(req("127.0.0.1:9", "dev@x.co", ""))
	if err != nil || p2.User.ID != p.User.ID {
		t.Fatalf("re-auth: %v %v", p2, err)
	}
}

func TestAuditTrail(t *testing.T) {
	svc, m := newSvc(t)
	ctx := context.Background()
	if _, err := svc.createUser(ctx, "u@x.co", "", "password123", RoleViewer); err != nil {
		t.Fatal(err)
	}
	svc.Login(ctx, "u@x.co", "wrong", "1.1.1.1")
	svc.Login(ctx, "u@x.co", "password123", "1.1.1.1")
	entries, err := m.AuditList(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Action != "login" || entries[1].Action != "login_failed" {
		t.Fatalf("audit trail wrong: %+v", entries)
	}
	if entries[0].IP != "1.1.1.1" {
		t.Fatalf("ip not recorded: %+v", entries[0])
	}
}
