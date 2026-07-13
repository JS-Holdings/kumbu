// Package config loads and validates kumbu's YAML configuration
// (DESIGN.md section 10). Opinionated defaults, minimal config: an empty (or
// absent) file means "collect the local Docker socket into ./kumbu.db".
// Validation fails fast with actionable messages — config keys are part of the
// compatibility surface.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the parsed configuration with defaults applied.
type Config struct {
	Listen        string   `yaml:"listen"`
	Store         Store    `yaml:"store"`
	Database      string   `yaml:"database"` // sugar for store: {driver: sqlite, dsn: …}
	Retention     Duration `yaml:"retention"`
	BatchSize     int      `yaml:"batch_size"`
	BatchInterval Duration `yaml:"batch_interval"`
	IdentityLabel string   `yaml:"identity_label"`
	Hosts         []Host   `yaml:"hosts"`
	Auth          Auth     `yaml:"auth"`
}

// Auth configures optional authentication (AUTH.md section 13). Off by
// default; v0.4a ships mode builtin (oidc/forward are v0.4b).
type Auth struct {
	Mode          string        `yaml:"mode"` // off (default) | builtin
	MetadataStore MetadataStore `yaml:"metadata_store"`
	Session       Session       `yaml:"session"`
	Invites       Invites       `yaml:"invites"`
}

type MetadataStore struct {
	Driver string `yaml:"driver"` // sqlite (only v0.4a driver)
	DSN    string `yaml:"dsn"`
}

type Session struct {
	TTL          Duration `yaml:"ttl"`
	CookieSecure *bool    `yaml:"cookie_secure"` // nil = true (localhost counts as a secure context)
}

type Invites struct {
	TTL Duration `yaml:"ttl"`
}

// Store selects and tunes the log backend (STORAGE.md section 11).
type Store struct {
	Driver  string         `yaml:"driver"`
	DSN     string         `yaml:"dsn"`
	Options map[string]any `yaml:"options"`
}

// Host is one Docker daemon to collect from.
type Host struct {
	Name    string `yaml:"name"`
	Address string `yaml:"address"`
}

// Duration is a yaml-parsable Go duration ("500ms", "168h").
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

// Default is the empty-config behavior.
func Default() Config {
	return Config{
		Listen:        ":8686",
		Store:         Store{Driver: "sqlite", DSN: "kumbu.db"},
		Retention:     Duration(168 * time.Hour),
		BatchSize:     500,
		BatchInterval: Duration(500 * time.Millisecond),
		IdentityLabel: "kumbu.app",
		Hosts:         []Host{{Name: "local", Address: ""}},
		Auth: Auth{
			Mode:          "off",
			MetadataStore: MetadataStore{Driver: "sqlite", DSN: "kumbu-meta.db"},
			Session:       Session{TTL: Duration(168 * time.Hour)},
			Invites:       Invites{TTL: Duration(72 * time.Hour)},
		},
	}
}

// Load reads path (empty path = pure defaults), applies defaults and the
// `database:` sugar, and validates.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("config: %w", err)
		}
		// Distinguish "key absent" from "explicit empty": decode over a shadow
		// with zeroed slices/strings, then fill gaps from defaults.
		var in Config
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("config %s: %w", path, err)
		}
		cfg = merge(cfg, in)
	}
	if cfg.Database != "" { // top-level sugar wins only if store untouched
		if cfg.Store.Driver == "" || cfg.Store.Driver == "sqlite" {
			cfg.Store = Store{Driver: "sqlite", DSN: cfg.Database}
		} else {
			return Config{}, fmt.Errorf("config: both `database` and `store.driver: %s` set — pick one", cfg.Store.Driver)
		}
	}
	return cfg, validate(cfg)
}

func merge(base, in Config) Config {
	out := base
	if in.Listen != "" {
		out.Listen = in.Listen
	}
	if in.Store.Driver != "" {
		out.Store.Driver = in.Store.Driver
	}
	if in.Store.DSN != "" {
		out.Store.DSN = in.Store.DSN
	}
	if in.Store.Options != nil {
		out.Store.Options = in.Store.Options
	}
	if in.Database != "" {
		out.Database = in.Database
	}
	if in.Retention != 0 {
		out.Retention = in.Retention
	}
	if in.BatchSize != 0 {
		out.BatchSize = in.BatchSize
	}
	if in.BatchInterval != 0 {
		out.BatchInterval = in.BatchInterval
	}
	if in.IdentityLabel != "" {
		out.IdentityLabel = in.IdentityLabel
	}
	if in.Hosts != nil {
		out.Hosts = in.Hosts
	}
	if in.Auth.Mode != "" {
		out.Auth.Mode = in.Auth.Mode
	}
	if in.Auth.MetadataStore.Driver != "" {
		out.Auth.MetadataStore.Driver = in.Auth.MetadataStore.Driver
	}
	if in.Auth.MetadataStore.DSN != "" {
		out.Auth.MetadataStore.DSN = in.Auth.MetadataStore.DSN
	}
	if in.Auth.Session.TTL != 0 {
		out.Auth.Session.TTL = in.Auth.Session.TTL
	}
	if in.Auth.Session.CookieSecure != nil {
		out.Auth.Session.CookieSecure = in.Auth.Session.CookieSecure
	}
	if in.Auth.Invites.TTL != 0 {
		out.Auth.Invites.TTL = in.Auth.Invites.TTL
	}
	return out
}

func validate(c Config) error {
	if c.Store.Driver == "" {
		return fmt.Errorf("config: store.driver is required")
	}
	if c.Store.DSN == "" {
		return fmt.Errorf("config: store.dsn is required (path for sqlite, url for others)")
	}
	if c.BatchSize < 1 {
		return fmt.Errorf("config: batch_size must be >= 1, got %d", c.BatchSize)
	}
	if c.Retention.D() < 0 {
		return fmt.Errorf("config: retention must not be negative")
	}
	if len(c.Hosts) == 0 {
		return fmt.Errorf("config: at least one host is required (use `hosts: [{name: local, address: \"\"}]`)")
	}
	switch c.Auth.Mode {
	case "off", "builtin":
	case "oidc", "forward":
		return fmt.Errorf("config: auth.mode %q arrives in v0.4b — use off or builtin", c.Auth.Mode)
	default:
		return fmt.Errorf("config: unknown auth.mode %q (off | builtin)", c.Auth.Mode)
	}
	if c.Auth.Mode == "builtin" {
		if c.Auth.MetadataStore.Driver != "sqlite" {
			return fmt.Errorf("config: auth.metadata_store.driver %q — only sqlite in v0.4a", c.Auth.MetadataStore.Driver)
		}
		if c.Auth.MetadataStore.DSN == "" {
			return fmt.Errorf("config: auth.metadata_store.dsn is required")
		}
	}
	seen := map[string]bool{}
	for i, h := range c.Hosts {
		if h.Name == "" {
			return fmt.Errorf("config: hosts[%d] needs a name", i)
		}
		if seen[h.Name] {
			return fmt.Errorf("config: duplicate host name %q", h.Name)
		}
		seen[h.Name] = true
	}
	return nil
}
