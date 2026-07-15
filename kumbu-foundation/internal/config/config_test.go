package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kumbu.yml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEmptyConfigIsLocalDefaults(t *testing.T) {
	for _, path := range []string{"", write(t, "")} {
		c, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", path, err)
		}
		if c.Listen != ":8686" || c.Store.Driver != "sqlite" || c.Store.DSN != "kumbu.db" {
			t.Fatalf("defaults wrong: %+v", c)
		}
		if len(c.Hosts) != 1 || c.Hosts[0].Name != "local" || c.Hosts[0].Address != "" {
			t.Fatalf("default host wrong: %+v", c.Hosts)
		}
		if c.Retention.D() != 168*time.Hour || c.BatchSize != 500 || c.BatchInterval.D() != 500*time.Millisecond {
			t.Fatalf("default tuning wrong: %+v", c)
		}
		if c.Auth.Mode != "builtin" || c.Auth.MetadataStore.DSN != "kumbu-meta.db" {
			t.Fatalf("auth must default ON (builtin): %+v", c.Auth)
		}
	}
}

func TestFullConfig(t *testing.T) {
	c, err := Load(write(t, `
listen: ":9000"
store:
  driver: sqlite
  dsn: /data/kumbu.db
retention: "24h"
batch_size: 100
batch_interval: "250ms"
identity_label: my.app
hosts:
  - { name: local, address: "" }
  - { name: web-1, address: "tcp://10.0.0.11:2375" }
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9000" || c.Store.DSN != "/data/kumbu.db" || c.Retention.D() != 24*time.Hour {
		t.Fatalf("parsed wrong: %+v", c)
	}
	if c.IdentityLabel != "my.app" || len(c.Hosts) != 2 || c.Hosts[1].Address != "tcp://10.0.0.11:2375" {
		t.Fatalf("parsed wrong: %+v", c)
	}
}

func TestDatabaseSugar(t *testing.T) {
	c, err := Load(write(t, `database: /tmp/x.db`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Store.Driver != "sqlite" || c.Store.DSN != "/tmp/x.db" {
		t.Fatalf("sugar not applied: %+v", c.Store)
	}
	if _, err := Load(write(t, "database: /tmp/x.db\nstore: { driver: postgres, dsn: 'postgres://x' }")); err == nil {
		t.Fatal("conflicting database+store should fail")
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]string{
		"unknown key":    `nonsense: true`,
		"bad duration":   `retention: "1 fortnight"`,
		"zero batch":     `batch_size: -1`,
		"nameless host":  `hosts: [{ address: "" }]`,
		"duplicate host": `hosts: [{name: a, address: ""}, {name: a, address: ""}]`,
	}
	for name, content := range cases {
		if _, err := Load(write(t, content)); err == nil {
			t.Errorf("%s: expected error for %q", name, content)
		} else if !strings.Contains(err.Error(), "config") && !strings.Contains(err.Error(), "field") && !strings.Contains(err.Error(), "duration") {
			t.Errorf("%s: unactionable error: %v", name, err)
		}
	}
}
