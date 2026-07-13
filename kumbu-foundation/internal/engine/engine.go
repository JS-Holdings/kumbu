// Package engine wires sources to sinks: every event is published to the hub
// immediately (live) and batched into Backend.WriteBatch (durable). The two
// paths have opposite overload policies (DESIGN.md section 6.2): the durable
// path blocks and retries — a slow store slows ingest, it never loses a line —
// while only the hub may drop, per subscriber. The engine also owns the
// retention tick and the graceful drain on shutdown.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/level"
	"github.com/js-holdings/kumbu/internal/source"
	"github.com/js-holdings/kumbu/internal/store"
)

// Config tunes batching and retention. Zero values take defaults.
type Config struct {
	BatchSize      int           // default: backend's PreferredBatch, else 500
	BatchInterval  time.Duration // default 500ms
	Retention      time.Duration // 0 = keep forever
	RetentionEvery time.Duration // default 1h; how often the prune tick runs
	QueueDepth     int           // default 4×BatchSize; the bounded durable queue
}

// Engine runs the pipeline. Sources can be added and removed while it runs
// (hosts managed from the dashboard).
type Engine struct {
	be  store.Backend
	hub *hub.Hub
	cfg Config
	cp  *cpView
	out chan store.LogEvent

	mu      sync.Mutex
	srcs    []source.Source
	cancels map[string]context.CancelFunc // source name → stop
	runCtx  context.Context               // nil until Run starts
	wg      sync.WaitGroup

	linesTotal   atomic.Int64
	batchesTotal atomic.Int64
	writeRetries atomic.Int64
}

// Stats is the observable pipeline state for /metrics (DESIGN.md section 12
// — the backpressure behaviour made visible).
type Stats struct {
	LinesTotal   int64
	BatchesTotal int64
	WriteRetries int64
	QueueLen     int
	QueueCap     int
}

func (e *Engine) Stats() Stats {
	return Stats{
		LinesTotal:   e.linesTotal.Load(),
		BatchesTotal: e.batchesTotal.Load(),
		WriteRetries: e.writeRetries.Load(),
		QueueLen:     len(e.out),
		QueueCap:     cap(e.out),
	}
}

func New(be store.Backend, h *hub.Hub, srcs []source.Source, cfg Config) *Engine {
	if cfg.BatchSize <= 0 {
		if cfg.BatchSize = be.Caps().PreferredBatch; cfg.BatchSize <= 0 {
			cfg.BatchSize = 500
		}
	}
	if cfg.BatchInterval <= 0 {
		cfg.BatchInterval = 500 * time.Millisecond
	}
	if cfg.RetentionEvery <= 0 {
		cfg.RetentionEvery = time.Hour
	}
	if cfg.QueueDepth <= 0 {
		cfg.QueueDepth = 4 * cfg.BatchSize
	}
	return &Engine{
		be: be, hub: h, cfg: cfg, cp: newCPView(be),
		srcs:    srcs,
		out:     make(chan store.LogEvent, cfg.QueueDepth),
		cancels: map[string]context.CancelFunc{},
	}
}

// AddSource starts collecting from s immediately. Fails when the engine is
// not running or the name is taken.
func (e *Engine) AddSource(s source.Source) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runCtx == nil {
		return errors.New("engine: not running")
	}
	if _, dup := e.cancels[s.Name()]; dup {
		return fmt.Errorf("engine: source %q already running", s.Name())
	}
	e.srcs = append(e.srcs, s)
	e.startLocked(s)
	return nil
}

// RemoveSource stops the named source. Its already-collected logs stay.
func (e *Engine) RemoveSource(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	cancel, ok := e.cancels[name]
	if !ok {
		return fmt.Errorf("engine: no source %q", name)
	}
	cancel()
	delete(e.cancels, name)
	for i, s := range e.srcs {
		if s.Name() == name {
			e.srcs = append(e.srcs[:i], e.srcs[i+1:]...)
			break
		}
	}
	return nil
}

// startLocked launches one source under the run context; e.mu held.
func (e *Engine) startLocked(s source.Source) {
	sctx, cancel := context.WithCancel(e.runCtx)
	e.cancels[s.Name()] = cancel
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		if err := s.Run(sctx, e.cp, e.out); err != nil && sctx.Err() == nil {
			log.Printf("kumbu: source %s stopped: %v", s.Name(), err)
		}
	}()
}

// Run blocks until ctx is cancelled, then drains: pending events are flushed
// to the store before returning.
func (e *Engine) Run(ctx context.Context) error {
	out := e.out

	e.mu.Lock()
	e.runCtx = ctx
	for _, s := range e.srcs {
		e.startLocked(s)
	}
	e.mu.Unlock()

	if e.cfg.Retention > 0 {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			e.retentionLoop(ctx)
		}()
	}

	batch := make([]store.LogEvent, 0, e.cfg.BatchSize)
	ticker := time.NewTicker(e.cfg.BatchInterval)
	defer ticker.Stop()

	flush := func(fctx context.Context) {
		if len(batch) == 0 {
			return
		}
		e.writeBlocking(fctx, batch)
		batch = batch[:0]
	}

	for {
		select {
		case ev := <-out:
			if ev.Fields == nil {
				ev.Fields = level.Fields(ev.Message)
			}
			if ev.Level == "" {
				ev.Level = level.DetectWith(ev.Message, ev.Fields)
			}
			e.hub.Publish(ev) // live first: the hub is off the write path
			e.linesTotal.Add(1)
			batch = append(batch, ev)
			if len(batch) >= e.cfg.BatchSize {
				flush(ctx)
			}
		case <-ticker.C:
			flush(ctx)
		case <-ctx.Done():
			e.wg.Wait() // sources have stopped emitting
			for {       // drain whatever is still queued
				select {
				case ev := <-out:
					batch = append(batch, ev)
					continue
				default:
				}
				break
			}
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			flush(dctx)
			return nil
		}
	}
}

// writeBlocking is the never-drop policy: retry WriteBatch with backoff until
// it succeeds or ctx dies. On success, advance checkpoints to the newest line
// per instance — atomicity note: a crash between the two repeats a few lines
// on resume, it never loses any.
func (e *Engine) writeBlocking(ctx context.Context, batch []store.LogEvent) {
	backoff := time.Second
	for {
		err := e.be.WriteBatch(ctx, batch)
		if err == nil {
			e.batchesTotal.Add(1)
			break
		}
		e.writeRetries.Add(1)
		log.Printf("kumbu: store: WriteBatch(%d) failed: %v (retrying in %s — blocking, not dropping)",
			len(batch), err, backoff)
		select {
		case <-ctx.Done():
			return // shutdown with a dead store: nothing more we can do
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	marks := map[[2]string]time.Time{}
	for _, ev := range batch {
		k := [2]string{ev.Host, ev.Instance}
		if ev.Time.After(marks[k]) {
			marks[k] = ev.Time
		}
	}
	for k, t := range marks {
		if err := e.be.Checkpoint(ctx, k[0], k[1], t); err != nil {
			log.Printf("kumbu: store: checkpoint %s/%s: %v", k[0], k[1], err)
		}
		e.cp.advance(k[0], k[1], t)
	}
}

func (e *Engine) retentionLoop(ctx context.Context) {
	tick := time.NewTicker(e.cfg.RetentionEvery)
	defer tick.Stop()
	for {
		cutoff := time.Now().Add(-e.cfg.Retention)
		if n, err := e.be.Retain(ctx, cutoff); err != nil {
			if ctx.Err() == nil {
				log.Printf("kumbu: retention: %v", err)
			}
		} else if n > 0 {
			log.Printf("kumbu: retention: pruned %d lines older than %s", n, cutoff.UTC().Format(time.RFC3339))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// cpView is the Checkpoints the sources read: this process's own high-water
// marks first (covers lines flushed this run), the store's persisted
// checkpoint as the cross-restart fallback.
type cpView struct {
	be store.Backend
	mu sync.RWMutex
	m  map[[2]string]time.Time
}

func newCPView(be store.Backend) *cpView {
	return &cpView{be: be, m: map[[2]string]time.Time{}}
}

func (v *cpView) Since(host, instance string) (time.Time, bool) {
	v.mu.RLock()
	t, ok := v.m[[2]string{host, instance}]
	v.mu.RUnlock()
	if ok {
		return t, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t, ok, err := v.be.Since(ctx, host, instance)
	if err != nil {
		return time.Time{}, false
	}
	return t, ok
}

func (v *cpView) advance(host, instance string, t time.Time) {
	v.mu.Lock()
	k := [2]string{host, instance}
	if t.After(v.m[k]) {
		v.m[k] = t
	}
	v.mu.Unlock()
}
