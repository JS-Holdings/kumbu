package main

import (
	"context"
	"log"
	"math/rand"
	"net/http"
	"time"

	"github.com/js-holdings/kumbu/internal/api"
	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/level"
	"github.com/js-holdings/kumbu/internal/resources"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/memory"
)

// runDemo seeds the in-memory backend with synthetic logs — including a
// container restart so the continuity feature is visible — and serves the
// API/UI, with a slow trickle of live lines so /api/stream shows life.
func runDemo(listen string) {
	if listen == "" {
		listen = ":8686"
	}
	be := memory.New()
	seed(be)
	h := hub.New()
	res := resources.NewStore()
	go trickle(be, h, res)

	srv := &http.Server{
		Addr: listen,
		Handler: api.New(be, api.WithHub(h),
			api.WithHosts([]api.HostInfo{{Name: "demo", Address: "(synthetic)"}}),
			api.WithVersion(version+" demo"), api.WithResources(res)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("kumbu demo on http://localhost%s", listen)
	log.Fatal(srv.ListenAndServe())
}

// trickle emits a synthetic live line every couple of seconds to both paths,
// mirroring what the engine does for real sources, and fakes resource samples.
func trickle(be store.Backend, h *hub.Hub, res *resources.Store) {
	rnd := rand.New(rand.NewSource(11))
	for range time.Tick(2 * time.Second) {
		for i, app := range []string{"shop-api", "postgres", "worker"} {
			res.Set(resources.Sample{
				Host: "web-1", App: app, Instance: app + "-inst", Name: app + "-1",
				CPUPercent: float64(2+i) + rnd.Float64()*3,
				MemBytes:   uint64(80+40*i)*1024*1024 + uint64(rnd.Intn(1<<24)),
				MemLimit:   2 << 30,
			})
		}
		ev := store.LogEvent{
			Time: time.Now().UTC(), Host: "web-1", App: "shop-api",
			Instance: "f3e0", Name: "shop-api-2",
			Stream:  store.StreamStdout,
			Message: "GET /api/products 200 " + itoa(7+rnd.Intn(30)) + "ms",
		}
		if rnd.Intn(8) == 0 {
			ev.Stream, ev.Message = store.StreamStderr, "ERROR: connection refused dialing redis:6379"
		}
		ev.Level = level.Detect(ev.Message)
		h.Publish(ev)
		if err := be.WriteBatch(context.Background(), []store.LogEvent{ev}); err != nil {
			log.Printf("demo write: %v", err)
		}
	}
}

func seed(be store.Backend) {
	now := time.Now().UTC()
	var evs []store.LogEvent
	add := func(dtAgo time.Duration, host, app, inst, name string, st store.Stream, msg string) {
		evs = append(evs, store.LogEvent{Time: now.Add(-dtAgo), Host: host, App: app, Instance: inst,
			Name: name, Stream: st, Level: level.Detect(msg), Message: msg})
	}
	rnd := rand.New(rand.NewSource(7))
	// shop-api: instance "a1c9" runs, then restarts as "f3e0" — SAME app key.
	for i := 200; i > 120; i-- {
		st := store.StreamStdout
		msg := "GET /api/products 200 " + itoa(8+rnd.Intn(40)) + "ms"
		if rnd.Intn(9) == 0 {
			st, msg = store.StreamStderr, "GET /api/checkout 500 payment gateway timeout after 3000ms"
		}
		add(time.Duration(i)*time.Second, "web-1", "shop-api", "a1c9", "shop-api-1", st, msg)
	}
	add(120*time.Second, "web-1", "shop-api", "a1c9", "shop-api-1", store.StreamStderr, "SIGTERM received, draining connections")
	for i := 118; i > 0; i-- { // new container after restart
		st := store.StreamStdout
		msg := "GET /api/products 200 " + itoa(7+rnd.Intn(30)) + "ms"
		if rnd.Intn(11) == 0 {
			st, msg = store.StreamStderr, "connection refused dialing redis:6379"
		}
		add(time.Duration(i)*time.Second, "web-1", "shop-api", "f3e0", "shop-api-2", st, msg)
	}
	// postgres and worker, for a multi-app view.
	for i := 200; i > 0; i -= 3 {
		add(time.Duration(i)*time.Second, "db-1", "postgres", "b7d2", "postgres-1", store.StreamStdout,
			"checkpoint complete: wrote "+itoa(100+rnd.Intn(900))+" buffers")
	}
	for i := 200; i > 0; i -= 5 {
		st, msg := store.StreamStdout, "job "+itoa(1000+rnd.Intn(9000))+" processed"
		if rnd.Intn(6) == 0 {
			st, msg = store.StreamStderr, "job failed: order not found, retrying"
		}
		add(time.Duration(i)*time.Second, "web-1", "worker", "9a4b", "worker-1", st, msg)
	}
	if err := be.WriteBatch(context.Background(), evs); err != nil {
		log.Fatal(err)
	}
	log.Printf("seeded %d log lines across 3 apps (shop-api restarted once)", len(evs))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
