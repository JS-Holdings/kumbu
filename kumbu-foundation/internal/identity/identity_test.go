package identity

import "testing"

func TestResolve(t *testing.T) {
	r := Default{}
	cases := []struct {
		name         string
		m            Meta
		app, service string
	}{
		{"explicit label wins", Meta{
			Name:   "/whatever-3",
			Labels: map[string]string{"kumbu.app": "payments", composeService: "api"},
		}, "payments", "api"},
		{"compose project/service", Meta{
			Name:   "/shop-api-1",
			Labels: map[string]string{composeProject: "shop", composeService: "api"},
		}, "shop/api", "api"},
		{"swarm service", Meta{
			Name:   "/stack_web.1.abcdef",
			Labels: map[string]string{swarmService: "stack_web"},
		}, "stack_web", ""},
		{"testcontainers grouped", Meta{
			Name:   "/zealous_euler",
			Image:  "postgres:16",
			Labels: map[string]string{testcontainers: "true"},
		}, "testcontainers", "postgres"},
		{"name with replica stripped", Meta{Name: "/shop-api-2"}, "shop-api", ""},
		{"name underscore replica", Meta{Name: "shop_api_10"}, "shop_api", ""},
		{"name dot replica", Meta{Name: "worker.3"}, "worker", ""},
		{"name without replica", Meta{Name: "redis"}, "redis", ""},
		{"image basename fallback", Meta{Image: "reg:5000/team/worker:3.1@sha256:deadbeef"}, "worker", ""},
		{"nothing known", Meta{}, "unknown", ""},
	}
	for _, c := range cases {
		app, service := r.Resolve(c.m)
		if app != c.app || service != c.service {
			t.Errorf("%s: Resolve = (%q,%q), want (%q,%q)", c.name, app, service, c.app, c.service)
		}
	}
}

// The invariant that defines the product: replicas and restarts of the same
// logical application resolve to one app key.
func TestContinuityInvariant(t *testing.T) {
	r := Default{}
	group := []Meta{
		{Name: "/shop-api-1"},
		{Name: "/shop-api-2"},
		{Name: "/shop-api-14"},
	}
	want, _ := r.Resolve(group[0])
	for _, m := range group[1:] {
		if got, _ := r.Resolve(m); got != want {
			t.Fatalf("continuity broken: %q resolved to %q, want %q", m.Name, got, want)
		}
	}
}

func TestCustomLabel(t *testing.T) {
	r := Default{Label: "my.app"}
	app, _ := r.Resolve(Meta{Name: "/x-1", Labels: map[string]string{"my.app": "core"}})
	if app != "core" {
		t.Fatalf("custom label: got %q", app)
	}
}

func TestStripReplicaEdges(t *testing.T) {
	cases := map[string]string{
		"api-1":   "api",
		"api-01":  "api",
		"api-":    "api-",   // trailing separator, no digits
		"api-v2":  "api-v2", // not a pure index
		"1":       "1",      // nothing before the index
		"a.b.c.9": "a.b.c",
	}
	for in, want := range cases {
		if got := StripReplica(in); got != want {
			t.Errorf("StripReplica(%q) = %q, want %q", in, got, want)
		}
	}
}
