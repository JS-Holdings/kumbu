package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/storetest"
)

func openTemp(t *testing.T) *Backend {
	t.Helper()
	b, err := Open(context.Background(), filepath.Join(t.TempDir(), "kumbu.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func TestConformance(t *testing.T) {
	storetest.RunConformance(t, func() store.Backend { return openTemp(t) })
}

// The same conformance suite must hold on builds/databases without FTS5 —
// the automatic LIKE fallback (DESIGN.md section 6.1).
func TestConformanceLikeFallback(t *testing.T) {
	storetest.RunConformance(t, func() store.Backend {
		b := openTemp(t)
		b.fts = false
		return b
	})
}

func TestFTSAvailable(t *testing.T) {
	b := openTemp(t)
	if !b.fts {
		t.Fatal("expected FTS5 in the modernc build")
	}
	if b.Caps().FullText != store.FTNative {
		t.Fatal("caps should advertise native full-text")
	}
}

// User text must not be able to smuggle FTS5 operators (QUERY.md section 11).
func TestFTSInjection(t *testing.T) {
	b := openTemp(t)
	ctx := context.Background()
	now := time.Now().UTC()
	evs := []store.LogEvent{
		{Time: now, Host: "h", App: "a", Instance: "i", Message: `weird "quoted" AND NOT text`},
		{Time: now.Add(time.Second), Host: "h", App: "a", Instance: "i", Message: "plain line"},
	}
	if err := b.WriteBatch(ctx, evs); err != nil {
		t.Fatal(err)
	}
	q, err := query.Parse(`|= "\"quoted\" AND NOT"`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Search(ctx, q)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(r.Logs) != 1 || r.Logs[0].Message != `weird "quoted" AND NOT text` {
		t.Fatalf("phrase with operators should match literally, got %d rows", len(r.Logs))
	}
}

func TestRegexpScalar(t *testing.T) {
	b := openTemp(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := b.WriteBatch(ctx, []store.LogEvent{
		{Time: now, Host: "h", App: "web", Instance: "i", Message: `GET / HTTP/1.1" 502 12`},
		{Time: now.Add(time.Second), Host: "h", App: "web", Instance: "i", Message: `GET / HTTP/1.1" 200 9`},
	}); err != nil {
		t.Fatal(err)
	}
	q, err := query.Parse(`{app=~"w.b"} |~ " 5\\d\\d "`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Search(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Logs) != 1 {
		t.Fatalf("regex want 1, got %d", len(r.Logs))
	}
}

func TestReopenPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kumbu.db")
	ctx := context.Background()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := b.WriteBatch(ctx, []store.LogEvent{{Time: now, Host: "h", App: "a", Instance: "i", Message: "persist me"}}); err != nil {
		t.Fatal(err)
	}
	if err := b.Checkpoint(ctx, "h", "i", now); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	r, err := b2.Search(ctx, query.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Logs) != 1 || r.Logs[0].Message != "persist me" {
		t.Fatalf("want the persisted row back, got %d rows", len(r.Logs))
	}
	got, ok, err := b2.Since(ctx, "h", "i")
	if err != nil || !ok || !got.Equal(now) {
		t.Fatalf("checkpoint did not survive reopen: %v ok=%v err=%v", got, ok, err)
	}
}
