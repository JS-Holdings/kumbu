package alert

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/memory"
)

func TestAlertFiresOnceWithCooldown(t *testing.T) {
	ctx := context.Background()
	m, err := meta.Open(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	be := memory.New()

	var hits atomic.Int32
	var got Payload
	wh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		json.NewDecoder(r.Body).Decode(&got)
	}))
	defer wh.Close()

	if _, err := m.CreateAlert(ctx, meta.Alert{
		Name: "checkout errors", Query: `{app="shop"} |= "error"`,
		Threshold: 3, Interval: time.Minute, Webhook: wh.URL, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// A disabled rule must never fire.
	if _, err := m.CreateAlert(ctx, meta.Alert{
		Name: "off", Query: ``, Threshold: 1, Interval: time.Minute, Webhook: wh.URL, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}

	r := NewRunner(m, be)
	now := time.Now()
	r.now = func() time.Time { return now }

	seed := func(n int, msg string) {
		evs := make([]store.LogEvent, n)
		for i := range evs {
			evs[i] = store.LogEvent{Time: now.Add(-time.Duration(i+1) * time.Second),
				Host: "h", App: "shop", Instance: "i", Message: msg}
		}
		if err := be.WriteBatch(ctx, evs); err != nil {
			t.Fatal(err)
		}
	}

	// Below threshold → silent.
	seed(2, "error: boom")
	r.Sweep(ctx)
	if hits.Load() != 0 {
		t.Fatalf("fired below threshold")
	}
	// At threshold → fires once, with payload.
	seed(1, "error: boom")
	r.Sweep(ctx)
	if hits.Load() != 1 {
		t.Fatalf("want 1 firing, got %d", hits.Load())
	}
	if got.Alert != "checkout errors" || got.Count != 3 || got.Threshold != 3 || len(got.Lines) != 3 {
		t.Fatalf("payload wrong: %+v", got)
	}
	// Cooldown: an immediate re-sweep is silent…
	r.Sweep(ctx)
	if hits.Load() != 1 {
		t.Fatalf("cooldown violated: %d firings", hits.Load())
	}
	// …and after the window it fires again.
	now = now.Add(2 * time.Minute)
	seed(5, "error: again")
	r.Sweep(ctx)
	if hits.Load() != 2 {
		t.Fatalf("want 2 firings after window, got %d", hits.Load())
	}
}
