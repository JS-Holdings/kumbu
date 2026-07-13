// Package memory is a pure-Go, dependency-free Backend. It keeps events in RAM,
// executes the portable query AST directly, and passes the storetest
// conformance suite. It is used for --dev mode, tests, and the demo server; a
// real deployment uses the sqlite/postgres/clickhouse backends (STORAGE.md).
package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

func init() {
	store.Register("memory", func(ctx context.Context, cfg store.Config) (store.Backend, error) {
		return New(), nil
	})
}

// New returns an empty in-memory backend.
func New() *Backend { return &Backend{cp: map[string]time.Time{}} }

// Backend is an in-memory store.Backend.
type Backend struct {
	mu     sync.RWMutex
	events []store.LogEvent // kept sorted ascending by (Time, ID)
	nextID int64
	cp     map[string]time.Time
}

var _ store.Backend = (*Backend)(nil)

func (b *Backend) Migrate(context.Context) error { return nil }
func (b *Backend) Close() error                  { return nil }

func (b *Backend) Caps() store.Capabilities {
	return store.Capabilities{
		FullText:       store.FTSubstring,
		Regex:          true,
		Histogram:      true,
		Structured:     true,
		RetentionMode:  store.RetDelete,
		PreferredBatch: 1000,
	}
}

func (b *Backend) WriteBatch(_ context.Context, ev []store.LogEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range ev {
		b.nextID++
		e.ID = b.nextID
		b.events = append(b.events, e)
	}
	sort.Slice(b.events, func(i, j int) bool {
		return less(b.events[i].Time, b.events[i].ID, b.events[j].Time, b.events[j].ID)
	})
	return nil
}

func cpKey(host, inst string) string { return host + "\x00" + inst }

func (b *Backend) Checkpoint(_ context.Context, host, inst string, t time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, ok := b.cp[cpKey(host, inst)]; !ok || t.After(cur) {
		b.cp[cpKey(host, inst)] = t
	}
	return nil
}

func (b *Backend) Since(_ context.Context, host, inst string) (time.Time, bool, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	t, ok := b.cp[cpKey(host, inst)]
	return t, ok, nil
}

func (b *Backend) Retain(_ context.Context, olderThan time.Time) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := b.events[:0]
	var deleted int64
	for _, e := range b.events {
		if e.Time.Before(olderThan) {
			deleted++
			continue
		}
		kept = append(kept, e)
	}
	b.events = kept
	return deleted, nil
}

func (b *Backend) Search(_ context.Context, q query.Query) (store.Result, error) {
	start := time.Now()
	match, err := store.CompileMatcher(q)
	if err != nil {
		return store.Result{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = query.DefaultLimit
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	out := make([]store.LogEvent, 0, limit)
	step := func(e store.LogEvent) bool { // returns true to stop
		if !inRange(e, q.Range) {
			return false
		}
		if q.Cursor != nil && !beyondCursor(e, *q.Cursor, q.Order) {
			return false
		}
		if !match(e) {
			return false
		}
		out = append(out, e)
		return len(out) >= limit
	}

	if q.Order == query.Asc {
		for i := 0; i < len(b.events); i++ {
			if step(b.events[i]) {
				break
			}
		}
	} else {
		for i := len(b.events) - 1; i >= 0; i-- {
			if step(b.events[i]) {
				break
			}
		}
	}

	res := store.Result{
		Logs: out,
		Stats: store.Stats{
			Rows:    len(out),
			Elapsed: time.Since(start),
			FTS:     false,
			Plan:    planTag(q),
		},
	}
	if len(out) == limit { // a full page → more may exist
		last := out[len(out)-1]
		res.Cursor = &query.Cursor{TS: last.Time, ID: last.ID}
	}
	return res, nil
}

func (b *Backend) Histogram(_ context.Context, q query.Query, bucket time.Duration) ([]store.Bucket, error) {
	if bucket <= 0 {
		bucket = time.Minute
	}
	match, err := store.CompileMatcher(q)
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	counts := map[int64]int64{}
	for _, e := range b.events {
		if !inRange(e, q.Range) || !match(e) {
			continue
		}
		k := e.Time.UnixNano() / int64(bucket)
		counts[k]++
	}
	out := make([]store.Bucket, 0, len(counts))
	for k, c := range counts {
		out = append(out, store.Bucket{Start: time.Unix(0, k*int64(bucket)).UTC(), Count: c})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}

func (b *Backend) Apps(context.Context) ([]store.App, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	type agg struct {
		app       store.App
		hosts     map[string]bool
		instances map[string]bool
	}
	m := map[string]*agg{}
	for _, e := range b.events {
		a := m[e.App]
		if a == nil {
			a = &agg{app: store.App{Key: e.App, FirstSeen: e.Time, LastSeen: e.Time},
				hosts: map[string]bool{}, instances: map[string]bool{}}
			m[e.App] = a
		}
		if e.Time.Before(a.app.FirstSeen) {
			a.app.FirstSeen = e.Time
		}
		if e.Time.After(a.app.LastSeen) {
			a.app.LastSeen = e.Time
		}
		a.hosts[e.Host] = true
		a.instances[e.Instance] = true
	}
	out := make([]store.App, 0, len(m))
	for _, a := range m {
		for h := range a.hosts {
			a.app.Hosts = append(a.app.Hosts, h)
		}
		sort.Strings(a.app.Hosts)
		a.app.Instances = len(a.instances)
		out = append(out, a.app)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out, nil
}

func (b *Backend) Instances(_ context.Context, app, host string) ([]store.Instance, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	m := map[string]*store.Instance{}
	for _, e := range b.events {
		if app != "" && e.App != app {
			continue
		}
		if host != "" && e.Host != host {
			continue
		}
		in := m[e.Instance]
		if in == nil {
			m[e.Instance] = &store.Instance{ID: e.Instance, App: e.App, Host: e.Host, Name: e.Name, FirstSeen: e.Time, LastSeen: e.Time}
			continue
		}
		if e.Time.Before(in.FirstSeen) {
			in.FirstSeen = e.Time
		}
		if e.Time.After(in.LastSeen) {
			in.LastSeen = e.Time
		}
	}
	out := make([]store.Instance, 0, len(m))
	for _, in := range m {
		out = append(out, *in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out, nil
}

// --- helpers ---

func inRange(e store.LogEvent, r query.TimeRange) bool {
	if !r.From.IsZero() && e.Time.Before(r.From) {
		return false
	}
	if !r.To.IsZero() && !e.Time.Before(r.To) { // To exclusive
		return false
	}
	return true
}

func beyondCursor(e store.LogEvent, c query.Cursor, order query.Order) bool {
	if order == query.Asc {
		return less(c.TS, c.ID, e.Time, e.ID)
	}
	return less(e.Time, e.ID, c.TS, c.ID)
}

func less(at time.Time, aid int64, bt time.Time, bid int64) bool {
	if at.Equal(bt) {
		return aid < bid
	}
	return at.Before(bt)
}

func planTag(q query.Query) string {
	parts := make([]string, 0, 3)
	if len(q.Selectors) > 0 {
		parts = append(parts, "labels")
	}
	if !q.Range.From.IsZero() || !q.Range.To.IsZero() {
		parts = append(parts, "ts")
	}
	if len(q.Lines) > 0 {
		parts = append(parts, "scan")
	}
	if len(parts) == 0 {
		return "latest"
	}
	return strings.Join(parts, "+")
}
