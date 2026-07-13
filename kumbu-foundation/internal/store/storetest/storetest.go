// Package storetest is the backend conformance suite. Any store.Backend must
// pass RunConformance for the capabilities it advertises. See STORAGE.md §10.
package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

// RunConformance exercises a backend end to end. open must return a fresh,
// empty backend each call.
func RunConformance(t *testing.T, open func() store.Backend) {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)

	// A small fixture: two apps, a restart of shop-api (two instance ids, same
	// app key → the continuity invariant), and a stderr line.
	seed := func(b store.Backend) {
		evs := []store.LogEvent{
			{Time: base.Add(1 * time.Second), Host: "web-1", App: "shop-api", Instance: "aaa", Name: "shop-api-1", Stream: store.StreamStdout, Level: "info", Message: "listening on :8080"},
			{Time: base.Add(2 * time.Second), Host: "web-1", App: "shop-api", Instance: "aaa", Name: "shop-api-1", Stream: store.StreamStderr, Level: "error", Message: "payment declined for order 12"},
			{Time: base.Add(3 * time.Second), Host: "web-1", App: "shop-api", Instance: "bbb", Name: "shop-api-2", Stream: store.StreamStdout, Level: "info", Message: "listening on :8080"}, // restart, new instance
			{Time: base.Add(4 * time.Second), Host: "db-1", App: "postgres", Instance: "ccc", Name: "postgres-1", Stream: store.StreamStdout, Message: "connection refused from 10.0.0.9"},
			{Time: base.Add(5 * time.Second), Host: "web-1", App: "shop-api", Instance: "bbb", Name: "shop-api-2", Stream: store.StreamStdout, Message: "healthz ok"},
		}
		if err := b.WriteBatch(ctx, evs); err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
	}

	search := func(b store.Backend, q string) []store.LogEvent {
		t.Helper()
		parsed, err := query.Parse(q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", q, err)
		}
		r, err := b.Search(ctx, parsed)
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		return r.Logs
	}

	t.Run("RoundtripAndOrder", func(t *testing.T) {
		b := open()
		seed(b)
		got := search(b, ``)
		if len(got) != 5 {
			t.Fatalf("want 5 rows, got %d", len(got))
		}
		for i := 1; i < len(got); i++ { // default order is Desc
			if got[i-1].Time.Before(got[i].Time) {
				t.Fatalf("not newest-first at %d", i)
			}
		}
	})

	t.Run("LabelFilters", func(t *testing.T) {
		b := open()
		seed(b)
		// Continuity: querying the app returns lines from BOTH instances.
		got := search(b, `{app="shop-api"}`)
		if len(got) != 4 {
			t.Fatalf("app=shop-api want 4, got %d", len(got))
		}
		insts := map[string]bool{}
		for _, e := range got {
			insts[e.Instance] = true
		}
		if !insts["aaa"] || !insts["bbb"] {
			t.Fatalf("continuity broken: expected both instances, got %v", insts)
		}
		if n := len(search(b, `{app!="shop-api"}`)); n != 1 {
			t.Fatalf("app!=shop-api want 1, got %d", n)
		}
		if n := len(search(b, `{stream="stderr"}`)); n != 1 {
			t.Fatalf("stream=stderr want 1, got %d", n)
		}
		if n := len(search(b, `{app=~"shop.*"}`)); n != 4 {
			t.Fatalf("app=~shop.* want 4, got %d", n)
		}
		// Level is stamped at ingest; it must roundtrip and filter.
		got = search(b, `{level="error"}`)
		if len(got) != 1 || got[0].Level != "error" {
			t.Fatalf("level=error want 1 stamped row, got %v", got)
		}
		if n := len(search(b, `{level=""}`)); n != 2 {
			t.Fatalf("unleveled rows want 2, got %d", n)
		}
	})

	t.Run("LineFilters", func(t *testing.T) {
		b := open()
		seed(b)
		if n := len(search(b, `|= "listening"`)); n != 2 {
			t.Fatalf(`|= listening want 2, got %d`, n)
		}
		if n := len(search(b, `{app="shop-api"} != "listening"`)); n != 2 {
			t.Fatalf("not-contains want 2, got %d", n)
		}
		if open().Caps().Regex {
			if n := len(search(b, `|~ "order [0-9]+"`)); n != 1 {
				t.Fatalf("regex line want 1, got %d", n)
			}
		}
		// bare text
		if n := len(search(b, `connection refused`)); n != 1 {
			t.Fatalf("bare text want 1, got %d", n)
		}
	})

	t.Run("TimeRange", func(t *testing.T) {
		b := open()
		seed(b)
		parsed, _ := query.Parse(``)
		parsed.Range = query.TimeRange{From: base.Add(2 * time.Second), To: base.Add(4 * time.Second)} // [2s,4s)
		r, err := b.Search(ctx, parsed)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Logs) != 2 {
			t.Fatalf("range [2s,4s) want 2, got %d", len(r.Logs))
		}
	})

	t.Run("KeysetPagination", func(t *testing.T) {
		b := open()
		seed(b)
		var all []store.LogEvent
		var cursor *query.Cursor
		for page := 0; page < 10; page++ {
			q := query.Query{Limit: 2, Cursor: cursor}
			r, err := b.Search(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Logs) == 0 {
				break
			}
			all = append(all, r.Logs...)
			if r.Cursor == nil {
				break
			}
			cursor = r.Cursor
		}
		if len(all) != 5 {
			t.Fatalf("paged total want 5, got %d", len(all))
		}
		seen := map[int64]bool{}
		for _, e := range all {
			if seen[e.ID] {
				t.Fatalf("duplicate id %d across pages", e.ID)
			}
			seen[e.ID] = true
		}
		for i := 1; i < len(all); i++ {
			if all[i-1].Time.Before(all[i].Time) {
				t.Fatalf("page order broken at %d", i)
			}
		}
	})

	t.Run("CheckpointResume", func(t *testing.T) {
		b := open()
		seed(b)
		if _, ok, _ := b.Since(ctx, "web-1", "bbb"); ok {
			t.Fatal("expected no checkpoint before set")
		}
		ck := base.Add(5 * time.Second)
		if err := b.Checkpoint(ctx, "web-1", "bbb", ck); err != nil {
			t.Fatal(err)
		}
		got, ok, _ := b.Since(ctx, "web-1", "bbb")
		if !ok || !got.Equal(ck) {
			t.Fatalf("Since = %v ok=%v, want %v", got, ok, ck)
		}
	})

	t.Run("Retention", func(t *testing.T) {
		b := open()
		seed(b)
		deleted, err := b.Retain(ctx, base.Add(3*time.Second)) // drop < 3s (2 rows)
		if err != nil {
			t.Fatal(err)
		}
		if deleted != 2 {
			t.Fatalf("deleted want 2, got %d", deleted)
		}
		if n := len(search(b, ``)); n != 3 {
			t.Fatalf("after retain want 3, got %d", n)
		}
	})

	t.Run("Histogram", func(t *testing.T) {
		if !open().Caps().Histogram {
			t.Skip("backend has no histogram")
		}
		b := open()
		seed(b)
		buckets, err := b.Histogram(ctx, query.Query{}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, bk := range buckets {
			total += bk.Count
		}
		if total != 5 {
			t.Fatalf("histogram total want 5, got %d", total)
		}
	})

	t.Run("Structured", func(t *testing.T) {
		if !open().Caps().Structured {
			t.Skip("backend has no structured field filtering")
		}
		b := open()
		seed(b)
		structured := []store.LogEvent{
			{Time: base.Add(10 * time.Second), Host: "web-1", App: "shop-api", Instance: "bbb", Name: "shop-api-2",
				Level: "error", Fields: map[string]any{"status": float64(502), "region": "eu", "route": "/checkout"},
				Message: `{"level":"error","status":502,"region":"eu","route":"/checkout"}`},
			{Time: base.Add(11 * time.Second), Host: "web-1", App: "shop-api", Instance: "bbb", Name: "shop-api-2",
				Level: "info", Fields: map[string]any{"status": float64(200), "region": "us", "route": "/checkout"},
				Message: `{"level":"info","status":200,"region":"us","route":"/checkout"}`},
		}
		if err := b.WriteBatch(ctx, structured); err != nil {
			t.Fatal(err)
		}
		if n := len(search(b, `{app="shop-api"} | status>=500`)); n != 1 {
			t.Fatalf("status>=500 want 1, got %d", n)
		}
		if n := len(search(b, `| status<500`)); n != 1 {
			t.Fatalf("status<500 want 1 (unstructured rows must not match), got %d", n)
		}
		if n := len(search(b, `| region="eu"`)); n != 1 {
			t.Fatalf(`region="eu" want 1, got %d`, n)
		}
		if n := len(search(b, `| region!="eu"`)); n != 1 {
			t.Fatalf(`region!="eu" want 1 (missing field must not match), got %d`, n)
		}
		if n := len(search(b, `| json | route="/checkout" | status=200`)); n != 1 {
			t.Fatalf("combined field filters want 1, got %d", n)
		}
		// Roundtrip: fields come back out.
		got := search(b, `| status>=500`)
		if len(got) != 1 || got[0].Fields["region"] != "eu" {
			t.Fatalf("fields did not roundtrip: %+v", got)
		}
		// Level sugar targets the label, not the fields.
		if n := len(search(b, `{app="shop-api"} | level="error"`)); n != 2 {
			t.Fatalf(`level sugar want 2 (fixture stderr row + structured row), got %d`, n)
		}
	})

	t.Run("Derived", func(t *testing.T) {
		b := open()
		seed(b)
		apps, _ := b.Apps(ctx)
		if len(apps) != 2 {
			t.Fatalf("apps want 2, got %d", len(apps))
		}
		for _, a := range apps {
			if a.Key == "shop-api" && a.Instances != 2 {
				t.Fatalf("shop-api instances want 2, got %d", a.Instances)
			}
		}
		insts, _ := b.Instances(ctx, "shop-api", "")
		if len(insts) != 2 {
			t.Fatalf("shop-api instances want 2, got %d", len(insts))
		}
	})
}
