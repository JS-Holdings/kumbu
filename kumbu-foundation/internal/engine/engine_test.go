package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/source"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/memory"
)

// flakyBackend fails the first N WriteBatch calls, then delegates to memory.
type flakyBackend struct {
	*memory.Backend
	mu       sync.Mutex
	failLeft int
	batches  int
}

func (f *flakyBackend) WriteBatch(ctx context.Context, evs []store.LogEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failLeft > 0 {
		f.failLeft--
		return errors.New("disk on fire")
	}
	f.batches++
	return f.Backend.WriteBatch(ctx, evs)
}

// stubSource emits its events then blocks until cancelled.
type stubSource struct {
	name string
	evs  []store.LogEvent
}

func (s *stubSource) Name() string { return s.name }
func (s *stubSource) Run(ctx context.Context, _ source.Checkpoints, out chan<- store.LogEvent) error {
	for _, e := range s.evs {
		select {
		case out <- e:
		case <-ctx.Done():
			return nil
		}
	}
	<-ctx.Done()
	return nil
}

func mkEvents(n int, app string) []store.LogEvent {
	base := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	evs := make([]store.LogEvent, n)
	for i := range evs {
		evs[i] = store.LogEvent{
			Time: base.Add(time.Duration(i) * time.Millisecond),
			Host: "h1", App: app, Instance: "i1", Message: "line",
		}
	}
	return evs
}

func parse(t *testing.T, kq string) query.Query {
	t.Helper()
	q, err := query.Parse(kq)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestFanOutLiveAndDurable(t *testing.T) {
	be := memory.New()
	h := hub.New()
	live, cancelSub := h.Subscribe(nil, 64)
	defer cancelSub()

	e := New(be, h, []source.Source{&stubSource{name: "s", evs: mkEvents(10, "app")}},
		Config{BatchSize: 4, BatchInterval: 20 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()

	// All 10 events must reach the hub.
	got := 0
	deadline := time.After(5 * time.Second)
	for got < 10 {
		select {
		case <-live:
			got++
		case <-deadline:
			t.Fatalf("hub got %d/10", got)
		}
	}
	cancel()
	<-done

	// And all 10 must be durable after drain.
	r, err := be.Search(context.Background(), parse(t, ``))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Logs) != 10 {
		t.Fatalf("durable want 10, got %d", len(r.Logs))
	}
}

func TestNeverDropsOnStoreFailure(t *testing.T) {
	be := &flakyBackend{Backend: memory.New(), failLeft: 2}
	h := hub.New()
	e := New(be, h, []source.Source{&stubSource{name: "s", evs: mkEvents(5, "app")}},
		Config{BatchSize: 100, BatchInterval: 10 * time.Millisecond})
	// shrink the retry backoff via a tiny patch: not exposed, so rely on the
	// 1s initial backoff — keep the test tolerant.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()

	deadline := time.After(10 * time.Second)
	for {
		r, err := be.Backend.Search(context.Background(), parse(t, ``))
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Logs) == 5 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("store never converged to 5 rows after failures")
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancel()
	<-done

	// Exactly once: no duplicates from the retries.
	r, _ := be.Backend.Search(context.Background(), parse(t, ``))
	if len(r.Logs) != 5 {
		t.Fatalf("want exactly 5 rows, got %d", len(r.Logs))
	}
}

func TestCheckpointsAdvance(t *testing.T) {
	be := memory.New()
	e := New(be, hub.New(), []source.Source{&stubSource{name: "s", evs: mkEvents(3, "app")}},
		Config{BatchSize: 3, BatchInterval: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()

	want := time.Date(2026, 7, 12, 10, 0, 0, 2_000_000, time.UTC) // newest of the 3
	deadline := time.After(5 * time.Second)
	for {
		if got, ok := e.cp.Since("h1", "i1"); ok && got.Equal(want) {
			break
		}
		select {
		case <-deadline:
			got, ok := e.cp.Since("h1", "i1")
			t.Fatalf("checkpoint = %v ok=%v, want %v", got, ok, want)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	<-done

	// Persisted too (survives an aggregator restart).
	got, ok, err := be.Since(context.Background(), "h1", "i1")
	if err != nil || !ok || !got.Equal(want) {
		t.Fatalf("persisted checkpoint = %v ok=%v err=%v, want %v", got, ok, err, want)
	}
}

func TestRetentionTick(t *testing.T) {
	be := memory.New()
	old := store.LogEvent{Time: time.Now().Add(-48 * time.Hour), Host: "h", App: "a", Instance: "i", Message: "ancient"}
	if err := be.WriteBatch(context.Background(), []store.LogEvent{old}); err != nil {
		t.Fatal(err)
	}
	e := New(be, hub.New(), nil,
		Config{Retention: time.Hour, RetentionEvery: 10 * time.Millisecond, BatchInterval: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()

	deadline := time.After(5 * time.Second)
	for {
		r, _ := be.Search(context.Background(), parse(t, ``))
		if len(r.Logs) == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("retention never pruned the old line")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestAddRemoveSourceAtRuntime(t *testing.T) {
	be := memory.New()
	e := New(be, hub.New(), nil, Config{BatchSize: 2, BatchInterval: 10 * time.Millisecond})

	if err := e.AddSource(&stubSource{name: "late"}); err == nil {
		t.Fatal("AddSource before Run should fail")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()

	deadline := time.After(5 * time.Second)
	for {
		if err := e.AddSource(&stubSource{name: "late", evs: mkEvents(4, "dynamic")}); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("AddSource never succeeded after Run")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := e.AddSource(&stubSource{name: "late"}); err == nil {
		t.Fatal("duplicate source name should fail")
	}

	for {
		r, err := be.Search(context.Background(), parse(t, `{app="dynamic"}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Logs) == 4 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("dynamic source's events never became durable")
		case <-time.After(20 * time.Millisecond):
		}
	}

	if err := e.RemoveSource("late"); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveSource("late"); err == nil {
		t.Fatal("removing twice should fail")
	}
	// name is free again after removal
	if err := e.AddSource(&stubSource{name: "late"}); err != nil {
		t.Fatalf("re-add after remove: %v", err)
	}
	cancel()
	<-done
}
