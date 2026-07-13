// Package source defines the collector seam: anything that can turn an origin
// (a Docker daemon today; journald, files, Kubernetes later) into a stream of
// normalized LogEvents. Nothing downstream knows what kind of source produced
// an event. See DESIGN.md section 5.
package source

import (
	"context"
	"time"

	"github.com/js-holdings/kumbu/internal/store"
)

// Source streams normalized events from one origin.
type Source interface {
	// Name is the logical host name (from config), stamped onto every event.
	Name() string
	// Run streams events into out until ctx is cancelled. It must resume each
	// instance from the checkpoint given by cp, and self-heal on disconnect.
	// Sends on out may block — that is the durable path's backpressure
	// (DESIGN.md section 6.2), never buffer-and-drop.
	Run(ctx context.Context, cp Checkpoints, out chan<- store.LogEvent) error
}

// Checkpoints is the read side a source needs to resume without gaps or a
// duplicate flood. The engine provides it (backed by the store plus its own
// in-flight high-water marks).
type Checkpoints interface {
	Since(host, instance string) (time.Time, bool)
}

// State is a source's connection health, for /api/hosts and the UI.
type State struct {
	Connected bool
	Streams   int    // live per-instance streamers
	LastError string // last connect/session error, "" when healthy
}

// Stateful is implemented by sources that can report their health.
type Stateful interface {
	State() State
}
