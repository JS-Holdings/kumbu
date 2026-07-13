package hub

import (
	"testing"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

func ev(app, msg string) store.LogEvent { return store.LogEvent{App: app, Message: msg} }

func TestFanOutAndFilter(t *testing.T) {
	h := New()
	all, cancelAll := Subscribe(t, h, ``)
	defer cancelAll()
	scoped, cancelScoped := Subscribe(t, h, `{app="shop"} |= "error"`)
	defer cancelScoped()

	h.Publish(ev("shop", "error: boom"))
	h.Publish(ev("shop", "all fine"))
	h.Publish(ev("other", "error: boom"))

	if got := drain(all); got != 3 {
		t.Fatalf("unfiltered subscriber want 3, got %d", got)
	}
	if got := drain(scoped); got != 1 {
		t.Fatalf("filtered subscriber want 1, got %d", got)
	}
}

func TestDropOnFullCountsAndDoesNotBlock(t *testing.T) {
	h := New()
	ch, cancel := h.Subscribe(nil, 2)
	defer cancel()
	for i := 0; i < 5; i++ {
		h.Publish(ev("a", "x")) // nobody reading; must not block
	}
	if h.Dropped() != 3 {
		t.Fatalf("dropped want 3, got %d", h.Dropped())
	}
	if got := len(ch); got != 2 {
		t.Fatalf("buffered want 2, got %d", got)
	}
}

func TestCancelUnsubscribes(t *testing.T) {
	h := New()
	_, cancel := h.Subscribe(nil, 1)
	if h.Subscribers() != 1 {
		t.Fatal("want 1 subscriber")
	}
	cancel()
	cancel() // idempotent
	if h.Subscribers() != 0 {
		t.Fatal("want 0 subscribers after cancel")
	}
	h.Publish(ev("a", "x")) // must not panic on closed channel
}

func Subscribe(t *testing.T, h *Hub, kq string) (<-chan store.LogEvent, func()) {
	t.Helper()
	q, err := query.Parse(kq)
	if err != nil {
		t.Fatalf("Parse(%q): %v", kq, err)
	}
	m, err := store.CompileMatcher(q)
	if err != nil {
		t.Fatalf("CompileMatcher: %v", err)
	}
	return h.Subscribe(m, 16)
}

func drain(ch <-chan store.LogEvent) int {
	n := 0
	for {
		select {
		case <-ch:
			n++
		default:
			return n
		}
	}
}
