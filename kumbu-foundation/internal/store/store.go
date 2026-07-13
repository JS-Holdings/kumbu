// Package store defines the pluggable persistence contract for kumbu. One
// Backend implementation exists per database (see STORAGE.md). The query AST is
// the portable input; each backend compiles it to its own dialect. This file is
// pure standard library so it (and the in-memory backend + conformance suite)
// build and test with no external dependencies.
package store

import (
	"context"
	"errors"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
)

// ErrUnsupported is returned when a query uses a capability the backend's Caps()
// does not advertise. Backends must return this rather than a wrong result.
var ErrUnsupported = errors.New("kumbu/store: capability not supported by this backend")

// Stream distinguishes stdout from stderr.
type Stream uint8

const (
	StreamStdout Stream = iota
	StreamStderr
)

func (s Stream) String() string {
	if s == StreamStderr {
		return "stderr"
	}
	return "stdout"
}

// LogEvent is one normalized log line. (In the full system this originates in
// the source package; it lives here for the foundation build.)
type LogEvent struct {
	ID       int64
	Time     time.Time
	Host     string
	App      string // stable application key (identity.Resolver output)
	Service  string
	Instance string // concrete container id — churns across restarts
	Name     string
	Stream   Stream
	Level    string         // normalized severity ("error", "warn", …) or "" — stamped at ingest
	Fields   map[string]any // parsed JSON object when the line is structured, else nil
	Message  string
}

// App is a derived summary of one application across its instances.
type App struct {
	Key       string
	Hosts     []string
	FirstSeen time.Time
	LastSeen  time.Time
	Instances int
}

// Instance is a derived summary of one concrete container.
type Instance struct {
	ID        string
	App       string
	Host      string
	Name      string
	Image     string
	FirstSeen time.Time
	LastSeen  time.Time
}

// Stats accompany every search so speed is observable.
type Stats struct {
	Rows    int
	Elapsed time.Duration
	FTS     bool
	Plan    string
}

// Result is a page of search output.
type Result struct {
	Logs   []LogEvent
	Cursor *query.Cursor // keyset cursor for the next (older) page, if more exist
	Stats  Stats
}

// Bucket is one column of a volume histogram.
type Bucket struct {
	Start time.Time
	Count int64
}

// FullTextMode describes a backend's text search strength.
type FullTextMode uint8

const (
	FTNone FullTextMode = iota
	FTSubstring
	FTNative
)

// RetentionMode describes how a backend enforces retention.
type RetentionMode uint8

const (
	RetDelete RetentionMode = iota
	RetPartition
	RetNativeTTL
)

// Capabilities advertise what a backend supports; the API/UI degrade to match.
type Capabilities struct {
	FullText       FullTextMode
	Regex          bool
	Histogram      bool
	Structured     bool
	RetentionMode  RetentionMode
	PreferredBatch int
}

// Backend is the persistence contract. See STORAGE.md §3.
type Backend interface {
	Migrate(ctx context.Context) error
	WriteBatch(ctx context.Context, ev []LogEvent) error

	Checkpoint(ctx context.Context, host, instance string, t time.Time) error
	Since(ctx context.Context, host, instance string) (time.Time, bool, error)

	Apps(ctx context.Context) ([]App, error)
	Instances(ctx context.Context, app, host string) ([]Instance, error)

	Search(ctx context.Context, q query.Query) (Result, error)
	Histogram(ctx context.Context, q query.Query, bucket time.Duration) ([]Bucket, error)

	Retain(ctx context.Context, olderThan time.Time) (int64, error)

	Caps() Capabilities
	Close() error
}

// OpenFunc constructs a Backend from config (database/sql-style registration).
type OpenFunc func(ctx context.Context, cfg Config) (Backend, error)

// Config is passed to a backend's OpenFunc.
type Config struct {
	Driver    string
	DSN       string
	Options   map[string]any
	Retention time.Duration
	BatchHint int
}

var registry = map[string]OpenFunc{}

// Register makes a backend available under a driver name. Call from init().
func Register(name string, f OpenFunc) {
	if f == nil {
		panic("store: Register with nil OpenFunc")
	}
	if _, dup := registry[name]; dup {
		panic("store: driver already registered: " + name)
	}
	registry[name] = f
}

// Open constructs the backend named by cfg.Driver.
func Open(ctx context.Context, cfg Config) (Backend, error) {
	f, ok := registry[cfg.Driver]
	if !ok {
		return nil, errors.New("store: unknown driver " + cfg.Driver)
	}
	return f(ctx, cfg)
}
