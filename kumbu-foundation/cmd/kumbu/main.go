// Command kumbu (demo build) seeds the in-memory backend with synthetic logs —
// including a container restart so the continuity feature is visible — and
// serves the HTTP API + embedded UI. The production build swaps the memory
// backend for sqlite/postgres/clickhouse and adds the Docker collector.
package main

import (
	"context"
	"flag"
	"log"
	"math/rand"
	"net/http"
	"time"

	"github.com/jsholdings/kumbu/internal/api"
	"github.com/jsholdings/kumbu/internal/store"
	"github.com/jsholdings/kumbu/internal/store/memory"
)

func main() {
	addr := flag.String("listen", ":8686", "listen address")
	flag.Parse()

	be := memory.New()
	seed(be)

	srv := &http.Server{Addr: *addr, Handler: api.New(be), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("kumbu demo on http://localhost%s", *addr)
	log.Fatal(srv.ListenAndServe())
}

func seed(be store.Backend) {
	now := time.Now().UTC()
	var evs []store.LogEvent
	add := func(dtAgo time.Duration, host, app, inst, name string, st store.Stream, msg string) {
		evs = append(evs, store.LogEvent{Time: now.Add(-dtAgo), Host: host, App: app, Instance: inst, Name: name, Stream: st, Message: msg})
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
