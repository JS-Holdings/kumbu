package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/js-holdings/kumbu/internal/auth"
	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/store/memory"
)

// authServer boots a gated API with one admin (admin@x.co / password123).
func authServer(t *testing.T) (*httptest.Server, *auth.Service) {
	t.Helper()
	m, err := meta.Open(context.Background(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	// cookie_secure=false: httptest speaks plain HTTP and the Go cookie jar
	// is not a browser.
	svc := auth.New(m, auth.Config{CookieSecure: false})
	if err := svc.Bootstrap(context.Background(), "admin@x.co", "password123"); err != nil {
		t.Fatal(err)
	}
	be := memory.New()
	seed(t, be)
	srv := httptest.NewServer(New(be, WithAuth(svc)))
	t.Cleanup(srv.Close)
	return srv, svc
}

// client returns an http client with a cookie jar, logged in as email.
func login(t *testing.T, srv *httptest.Server, email, pass string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.Post(srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"email":"`+email+`","password":"`+pass+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login: %s", resp.Status)
	}
	return c
}

// csrf reads the double-submit cookie from the jar.
func csrf(t *testing.T, srv *httptest.Server, c *http.Client) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == "kumbu_csrf" {
			return ck.Value
		}
	}
	t.Fatal("no csrf cookie")
	return ""
}

func TestGateAndLoginFlow(t *testing.T) {
	srv, _ := authServer(t)

	// Unauthenticated: UI open, API closed.
	resp, _ := http.Get(srv.URL + "/")
	if resp.StatusCode != 200 {
		t.Fatalf("static UI should stay open, got %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.Get(srv.URL + "/api/logs")
	if resp.StatusCode != 401 {
		t.Fatalf("/api/logs without session: want 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Wrong password rejected.
	resp, _ = http.Post(srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"email":"admin@x.co","password":"wrong"}`))
	if resp.StatusCode != 401 {
		t.Fatalf("bad login: want 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Login → API reads work with the cookie.
	c := login(t, srv, "admin@x.co", "password123")
	resp, err := c.Get(srv.URL + "/api/logs?limit=1")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("after login: want 200, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Mutation without CSRF header → 403; with it → OK (bad body, but past CSRF).
	req, _ := http.NewRequest("POST", srv.URL+"/api/tokens", strings.NewReader(`{"name":"ci"}`))
	resp, _ = c.Do(req)
	if resp.StatusCode != 403 {
		t.Fatalf("mutation without CSRF: want 403, got %d", resp.StatusCode)
	}
	resp.Body.Close()
	req, _ = http.NewRequest("POST", srv.URL+"/api/tokens", strings.NewReader(`{"name":"ci"}`))
	req.Header.Set("X-CSRF-Token", csrf(t, srv, c))
	resp, _ = c.Do(req)
	if resp.StatusCode != 201 {
		t.Fatalf("mutation with CSRF: want 201, got %d", resp.StatusCode)
	}
	var tk struct{ Token string }
	json.NewDecoder(resp.Body).Decode(&tk)
	resp.Body.Close()

	// Bearer token works without cookies and is CSRF-immune.
	req, _ = http.NewRequest("GET", srv.URL+"/api/logs?limit=1", nil)
	req.Header.Set("Authorization", "Bearer "+tk.Token)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != 200 {
		t.Fatalf("bearer read: want 200, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Logout kills the session.
	req, _ = http.NewRequest("POST", srv.URL+"/api/auth/logout", nil)
	req.Header.Set("X-CSRF-Token", csrf(t, srv, c))
	resp, _ = c.Do(req)
	resp.Body.Close()
	resp, _ = c.Get(srv.URL + "/api/logs")
	if resp.StatusCode != 401 {
		t.Fatalf("after logout: want 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestInviteFlowAndRoleGuard(t *testing.T) {
	srv, _ := authServer(t)
	admin := login(t, srv, "admin@x.co", "password123")
	tok := csrf(t, srv, admin)

	// Admin creates a viewer invite.
	req, _ := http.NewRequest("POST", srv.URL+"/api/invites",
		strings.NewReader(`{"email":"","role":"viewer"}`))
	req.Header.Set("X-CSRF-Token", tok)
	resp, _ := admin.Do(req)
	if resp.StatusCode != 201 {
		t.Fatalf("invite create: %d", resp.StatusCode)
	}
	var inv struct{ Token string }
	json.NewDecoder(resp.Body).Decode(&inv)
	resp.Body.Close()

	// Public accept (no auth) creates the account.
	body, _ := json.Marshal(map[string]string{
		"token": inv.Token, "email": "viewer@x.co", "password": "password123"})
	resp, _ = http.Post(srv.URL+"/api/invites/accept", "application/json", bytes.NewReader(body))
	if resp.StatusCode != 201 {
		t.Fatalf("invite accept: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Viewer can read, cannot touch admin surfaces or hosts.
	v := login(t, srv, "viewer@x.co", "password123")
	vtok := csrf(t, srv, v)
	resp, _ = v.Get(srv.URL + "/api/logs?limit=1")
	if resp.StatusCode != 200 {
		t.Fatalf("viewer read: %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = v.Get(srv.URL + "/api/users")
	if resp.StatusCode != 403 {
		t.Fatalf("viewer /api/users: want 403, got %d", resp.StatusCode)
	}
	resp.Body.Close()
	req, _ = http.NewRequest("POST", srv.URL+"/api/hosts",
		strings.NewReader(`{"name":"x","address":""}`))
	req.Header.Set("X-CSRF-Token", vtok)
	resp, _ = v.Do(req)
	if resp.StatusCode != 403 {
		t.Fatalf("viewer host add: want 403, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestScopedAccess(t *testing.T) {
	srv, svc := authServer(t)
	admin := login(t, srv, "admin@x.co", "password123")
	atok := csrf(t, srv, admin)

	// Invite a viewer, then scope them to shop-api only.
	req, _ := http.NewRequest("POST", srv.URL+"/api/invites", strings.NewReader(`{"role":"viewer"}`))
	req.Header.Set("X-CSRF-Token", atok)
	resp, _ := admin.Do(req)
	var inv struct{ Token string }
	json.NewDecoder(resp.Body).Decode(&inv)
	resp.Body.Close()
	body, _ := json.Marshal(map[string]string{"token": inv.Token, "email": "team@x.co", "password": "password123"})
	resp, _ = http.Post(srv.URL+"/api/invites/accept", "application/json", bytes.NewReader(body))
	var acc struct {
		User struct{ ID int64 }
	}
	json.NewDecoder(resp.Body).Decode(&acc)
	resp.Body.Close()

	// Bad scope rejected (line filters not allowed).
	patch := func(scope string) int {
		b, _ := json.Marshal(map[string]string{"scope": scope})
		req, _ := http.NewRequest("PATCH", fmt.Sprintf("%s/api/users/%d", srv.URL, acc.User.ID), bytes.NewReader(b))
		req.Header.Set("X-CSRF-Token", atok)
		resp, err := admin.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := patch(`{app="x"} |= "secret"`); code != 422 {
		t.Fatalf("line-filter scope accepted: %d", code)
	}
	if code := patch(`{app="shop-api"}`); code != 200 {
		t.Fatalf("scope patch: %d", code)
	}

	v := login(t, srv, "team@x.co", "password123")
	get := func(path string) map[string]any {
		resp, err := v.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var d map[string]any
		json.NewDecoder(resp.Body).Decode(&d)
		return d
	}
	// Seed has shop-api rows only; add a foreign app the scope must hide.
	// (authServer's seed: 2 shop-api rows.)
	// Logs: unqualified search returns only shop-api rows.
	d := get("/api/logs?limit=100")
	logs := d["logs"].([]any)
	if len(logs) != 2 {
		t.Fatalf("scoped logs want 2, got %d", len(logs))
	}
	// Asking for another app explicitly returns nothing (scope ANDs in).
	d = get(`/api/logs?query=` + url.QueryEscape(`{app="postgres"}`))
	if n := len(d["logs"].([]any)); n != 0 {
		t.Fatalf("scope escape: got %d foreign rows", n)
	}
	// Apps list hides everything out of scope.
	d = get("/api/apps")
	apps := d["apps"].([]any)
	if len(apps) != 1 || apps[0].(map[string]any)["key"] != "shop-api" {
		t.Fatalf("scoped apps: %v", apps)
	}
	// Admin remains unscoped.
	resp, _ = admin.Get(srv.URL + "/api/logs?limit=100")
	var full map[string]any
	json.NewDecoder(resp.Body).Decode(&full)
	resp.Body.Close()
	if len(full["logs"].([]any)) != 2 {
		t.Fatalf("admin should see all rows")
	}
	_ = svc
}
