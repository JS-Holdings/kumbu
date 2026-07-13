package auth

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jsholdings/kumbu/internal/meta"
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

	tok, _, err := svc.Login(ctx, "Admin@Example.com", "password123") // case-insensitive email
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.m.SessionUser(ctx, hashToken(tok))
	if err != nil || got.Email != "admin@example.com" {
		t.Fatalf("session lookup: %v %v", got, err)
	}
	if _, _, err := svc.Login(ctx, "admin@example.com", "nope"); err == nil {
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
	if _, _, err := svc.Login(ctx, "ops@example.com", "hunter22222"); err != nil {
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
	tok, u, err := svc.Login(ctx, "u@x.co", "password123")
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
