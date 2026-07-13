// Package hub is the in-memory live-tail pub/sub. It is intentionally dumb:
// no persistence, no ordering guarantees beyond arrival, filtering at publish
// time. Per DESIGN.md section 6.2 this is the ONLY place kumbu may drop a log
// line — per subscriber, when that subscriber's buffer is full, with a counter
// — so one laggy browser can never stall ingestion or other viewers.
package hub

import (
	"sync"
	"sync/atomic"

	"github.com/js-holdings/kumbu/internal/store"
)

// DefaultBuffer is the per-subscriber channel capacity.
const DefaultBuffer = 256

// Hub fans published events out to matching subscribers.
type Hub struct {
	mu      sync.RWMutex
	subs    map[int64]*sub
	nextID  int64
	dropped atomic.Int64
}

type sub struct {
	ch    chan store.LogEvent
	match store.Matcher
}

func New() *Hub { return &Hub{subs: map[int64]*sub{}} }

// Publish delivers e to every subscriber whose filter matches. Never blocks:
// a full subscriber buffer drops the event for that subscriber only.
func (h *Hub) Publish(e store.LogEvent) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, s := range h.subs {
		if !s.match(e) {
			continue
		}
		select {
		case s.ch <- e:
		default:
			h.dropped.Add(1)
		}
	}
}

// Subscribe registers a filtered subscriber. match nil means "everything".
// buf <= 0 uses DefaultBuffer. The cancel func unregisters and closes the
// channel; it is safe to call more than once.
func (h *Hub) Subscribe(match store.Matcher, buf int) (<-chan store.LogEvent, func()) {
	if match == nil {
		match = func(store.LogEvent) bool { return true }
	}
	if buf <= 0 {
		buf = DefaultBuffer
	}
	s := &sub{ch: make(chan store.LogEvent, buf), match: match}

	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.subs[id] = s
	h.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, id)
			h.mu.Unlock()
			close(s.ch)
		})
	}
	return s.ch, cancel
}

// Dropped reports the total lines dropped across all subscribers since start.
func (h *Hub) Dropped() int64 { return h.dropped.Load() }

// Subscribers reports the current subscriber count.
func (h *Hub) Subscribers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}
