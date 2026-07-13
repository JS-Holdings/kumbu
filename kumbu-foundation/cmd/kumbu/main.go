// Command kumbu composes the pipeline — sources → engine → {hub, store} → API
// — with signal handling and a graceful drain: on SIGINT/SIGTERM the sources
// stop, queued lines flush to the store, and the HTTP server shuts down.
// With -demo it instead serves synthetic in-memory data (no Docker needed).
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/js-holdings/kumbu/internal/alert"
	"github.com/js-holdings/kumbu/internal/api"
	"github.com/js-holdings/kumbu/internal/auth"
	"github.com/js-holdings/kumbu/internal/config"
	"github.com/js-holdings/kumbu/internal/engine"
	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/identity"
	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/resources"
	"github.com/js-holdings/kumbu/internal/store"
	_ "github.com/js-holdings/kumbu/internal/store/backends"
)

// version is stamped by the release build via -ldflags.
var version = "0.1.0-dev"

func main() {
	cfgPath := flag.String("config", "", "path to kumbu.yml (empty = defaults: local socket → ./kumbu.db)")
	listen := flag.String("listen", "", "listen address (overrides config)")
	demo := flag.Bool("demo", false, "serve synthetic in-memory data instead of collecting Docker logs")
	flag.Parse()

	if *demo {
		runDemo(*listen)
		return
	}
	if err := run(*cfgPath, *listen); err != nil {
		log.Fatalf("kumbu: %v", err)
	}
}

func run(cfgPath, listen string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if listen != "" {
		cfg.Listen = listen
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	be, err := store.Open(ctx, store.Config{
		Driver:    cfg.Store.Driver,
		DSN:       cfg.Store.DSN,
		Options:   cfg.Store.Options,
		Retention: cfg.Retention.D(),
		BatchHint: cfg.BatchSize,
	})
	if err != nil {
		return err // fail fast: an unreachable store must not buffer forever
	}
	defer be.Close()
	if err := be.Migrate(ctx); err != nil {
		return err
	}

	resolver := identity.Default{Label: cfg.IdentityLabel}
	res := resources.NewStore()
	mgr, srcs, err := newHostManager(cfg, resolver, res)
	if err != nil {
		return err
	}

	h := hub.New()
	eng := engine.New(be, h, srcs, engine.Config{
		BatchSize:     cfg.BatchSize,
		BatchInterval: cfg.BatchInterval.D(),
		Retention:     cfg.Retention.D(),
	})
	mgr.SetEngine(eng)
	engDone := make(chan struct{})
	go func() {
		defer close(engDone)
		if err := eng.Run(ctx); err != nil {
			log.Printf("kumbu: engine: %v", err)
		}
	}()

	opts := []api.Option{api.WithHub(h), api.WithHostManager(mgr), api.WithVersion(version), api.WithResources(res)}
	opts = append(opts, api.WithMetricsFunc(func() []api.Metric {
		st := eng.Stats()
		ms := []api.Metric{
			{Name: "kumbu_ingest_lines_total", Help: "Log lines ingested since start.", Type: "counter", Value: float64(st.LinesTotal)},
			{Name: "kumbu_store_batches_total", Help: "Batches written to the store.", Type: "counter", Value: float64(st.BatchesTotal)},
			{Name: "kumbu_store_write_retries_total", Help: "WriteBatch retries (backpressure events).", Type: "counter", Value: float64(st.WriteRetries)},
			{Name: "kumbu_store_queue_depth", Help: "Events waiting in the durable queue.", Type: "gauge", Value: float64(st.QueueLen)},
			{Name: "kumbu_store_queue_capacity", Help: "Durable queue capacity.", Type: "gauge", Value: float64(st.QueueCap)},
			{Name: "kumbu_live_subscribers", Help: "Active live-tail subscribers.", Type: "gauge", Value: float64(h.Subscribers())},
			{Name: "kumbu_live_dropped_total", Help: "Live-tail lines dropped (per-subscriber overflow).", Type: "counter", Value: float64(h.Dropped())},
		}
		for _, hi := range mgr.List() {
			v := 0.0
			if hi.Connected {
				v = 1
			}
			ms = append(ms,
				api.Metric{Name: "kumbu_source_connected", Help: "1 when the source's Docker daemon is reachable.", Type: "gauge", Value: v, Labels: map[string]string{"host": hi.Name}},
				api.Metric{Name: "kumbu_source_streams", Help: "Live log streams per source.", Type: "gauge", Value: float64(hi.Streams), Labels: map[string]string{"host": hi.Name}})
		}
		return ms
	}))
	// The metadata store holds alert rules (and auth data when enabled), so
	// it opens regardless of auth mode.
	ms, err := meta.Open(ctx, cfg.Auth.MetadataStore.DSN)
	if err != nil {
		return err
	}
	defer ms.Close()
	opts = append(opts, api.WithAlerts(ms))
	alerts := alert.NewRunner(ms, be)
	go alerts.Run(ctx)

	if cfg.Auth.Mode != "off" {
		secure := cfg.Auth.Session.CookieSecure == nil || *cfg.Auth.Session.CookieSecure
		acfg := auth.Config{
			SessionTTL:   cfg.Auth.Session.TTL.D(),
			InviteTTL:    cfg.Auth.Invites.TTL.D(),
			CookieSecure: secure,
		}
		if cfg.Auth.Mode == "forward" {
			for _, p := range cfg.Auth.Forward.TrustedProxies {
				_, n, err := net.ParseCIDR(p)
				if err != nil {
					return err
				}
				acfg.ForwardProxies = append(acfg.ForwardProxies, n)
			}
			acfg.UserHeader = cfg.Auth.Forward.UserHeader
			if acfg.UserHeader == "" {
				acfg.UserHeader = "X-Forwarded-Email"
			}
			acfg.RoleHeader = cfg.Auth.Forward.RoleHeader
			acfg.DefaultRole = cfg.Auth.Forward.DefaultRole
		}
		svc := auth.New(ms, acfg)
		if cfg.Auth.Mode == "builtin" {
			if err := svc.Bootstrap(ctx, os.Getenv("KUMBU_ADMIN_EMAIL"), os.Getenv("KUMBU_ADMIN_PASSWORD")); err != nil {
				return err
			}
		}
		opts = append(opts, api.WithAuth(svc))
		log.Printf("kumbu: auth enabled (%s, meta: %s)", cfg.Auth.Mode, cfg.Auth.MetadataStore.DSN)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.New(be, opts...),
		ReadHeaderTimeout: 10 * time.Second,
	}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServe() }()
	log.Printf("kumbu %s on http://localhost%s (store: %s, hosts: %d, retention: %s)",
		version, cfg.Listen, cfg.Store.Driver, len(cfg.Hosts), cfg.Retention.D())

	select {
	case err := <-srvErr:
		stop()
		<-engDone
		return err
	case <-ctx.Done():
		log.Print("kumbu: shutting down (draining)…")
		<-engDone // sources stopped, queue flushed to the store
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
