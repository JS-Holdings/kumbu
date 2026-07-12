// Package docker collects container stdout/stderr from a Docker daemon and
// emits normalized store.LogEvents with resolved identity. Lifecycle per
// DESIGN.md section 5.1: subscribe to events FIRST, then list (a container
// starting during startup is never missed); inspect each container once;
// follow its logs from the checkpoint; self-heal on disconnect with backoff.
package docker

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/jsholdings/kumbu/internal/identity"
	"github.com/jsholdings/kumbu/internal/source"
	"github.com/jsholdings/kumbu/internal/store"
)

// Source is a source.Source over one Docker daemon.
type Source struct {
	name     string
	client   *apiClient
	resolver identity.Resolver
	now      func() time.Time

	mu       sync.Mutex
	running  map[string]struct{} // instance id → streamer live
	lastSent map[string]time.Time
}

var _ source.Source = (*Source)(nil)

// New builds a source for the daemon at address ("" = local socket /
// DOCKER_HOST). Events are stamped with host name.
func New(name, address string, r identity.Resolver) (*Source, error) {
	c, err := newClient(address)
	if err != nil {
		return nil, err
	}
	if r == nil {
		r = identity.Default{}
	}
	return &Source{
		name:     name,
		client:   c,
		resolver: r,
		now:      time.Now,
		running:  map[string]struct{}{},
		lastSent: map[string]time.Time{},
	}, nil
}

func (s *Source) Name() string { return s.name }

// Run connects, streams, and reconnects with backoff until ctx is cancelled.
func (s *Source) Run(ctx context.Context, cp source.Checkpoints, out chan<- store.LogEvent) error {
	backoff := time.Second
	for {
		err := s.connect(ctx, cp, out)
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("kumbu: source %s: disconnected: %v (retrying in %s)", s.name, err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// connect runs one daemon session: events subscription, container listing,
// per-container streamers. Returns when the events stream breaks; the caller
// reconnects. All streamers share the session context, so a broken session
// cancels them and the next session resumes from checkpoints.
func (s *Source) connect(ctx context.Context, cp source.Checkpoints, out chan<- store.LogEvent) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := s.client.ping(sctx); err != nil {
		return err
	}

	// Events first, then list — the order that cannot miss a start.
	events, err := s.client.events(sctx)
	if err != nil {
		return err
	}
	defer events.Close()

	containers, err := s.client.listContainers(sctx)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	start := func(id string) {
		s.mu.Lock()
		if _, live := s.running[id]; live {
			s.mu.Unlock()
			return
		}
		s.running[id] = struct{}{}
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.running, id)
				s.mu.Unlock()
			}()
			s.stream(sctx, cp, out, id)
		}()
	}

	for _, c := range containers {
		start(c.ID)
	}

	dec := json.NewDecoder(events)
	for {
		var ev event
		if err := dec.Decode(&ev); err != nil {
			cancel()
			wg.Wait()
			return err
		}
		if ev.Type == "container" && ev.Action == "start" && ev.Actor.ID != "" {
			start(ev.Actor.ID)
		}
	}
}

// stream follows one container instance until it stops or the session dies.
// Transient log-stream errors retry within the session; a clean EOF (the
// container exited) ends the streamer — a restart raises a new start event.
func (s *Source) stream(ctx context.Context, cp source.Checkpoints, out chan<- store.LogEvent, id string) {
	info, err := s.client.inspect(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("kumbu: source %s: inspect %.12s: %v", s.name, id, err)
		}
		return
	}
	app, service := s.resolver.Resolve(identity.Meta{
		Name:   info.Name,
		Image:  info.Config.Image,
		Labels: info.Config.Labels,
	})
	name := trimSlash(info.Name)

	emit := func(stream store.Stream, line []byte) {
		if len(line) == 0 {
			return
		}
		ts, msg := splitLine(line, s.now)
		ev := store.LogEvent{
			Time: ts, Host: s.name,
			App: app, Service: service,
			Instance: id, Name: name,
			Stream: stream, Message: msg,
		}
		select {
		case out <- ev: // blocking send IS the backpressure
			s.mu.Lock()
			if ts.After(s.lastSent[id]) {
				s.lastSent[id] = ts
			}
			s.mu.Unlock()
		case <-ctx.Done():
		}
	}

	backoff := time.Second
	for ctx.Err() == nil {
		body, err := s.client.logs(ctx, id, s.since(cp, id))
		if err == nil {
			if info.Config.Tty {
				err = raw(body, emit)
			} else {
				err = demux(body, emit)
			}
			body.Close()
			if err == nil {
				return // clean EOF: the container stopped
			}
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("kumbu: source %s: logs %.12s: %v (retrying in %s)", s.name, id, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// since resumes 1ns past the newest line already handled: what this process
// has emitted (in-flight high-water mark) or, across restarts, the store's
// checkpoint — no gap, no duplicate flood.
func (s *Source) since(cp source.Checkpoints, id string) time.Time {
	var t time.Time
	if ck, ok := cp.Since(s.name, id); ok {
		t = ck
	}
	s.mu.Lock()
	if sent := s.lastSent[id]; sent.After(t) {
		t = sent
	}
	s.mu.Unlock()
	if t.IsZero() {
		return t
	}
	return t.Add(time.Nanosecond)
}

func trimSlash(name string) string {
	if len(name) > 0 && name[0] == '/' {
		return name[1:]
	}
	return name
}
