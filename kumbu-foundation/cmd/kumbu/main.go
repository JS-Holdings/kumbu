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
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jsholdings/kumbu/internal/api"
	"github.com/jsholdings/kumbu/internal/config"
	"github.com/jsholdings/kumbu/internal/engine"
	"github.com/jsholdings/kumbu/internal/hub"
	"github.com/jsholdings/kumbu/internal/identity"
	"github.com/jsholdings/kumbu/internal/resources"
	"github.com/jsholdings/kumbu/internal/source"
	"github.com/jsholdings/kumbu/internal/source/docker"
	"github.com/jsholdings/kumbu/internal/store"
	_ "github.com/jsholdings/kumbu/internal/store/backends"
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
	srcs := make([]source.Source, 0, len(cfg.Hosts))
	for _, h := range cfg.Hosts {
		s, err := docker.New(h.Name, h.Address, resolver)
		if err != nil {
			return err
		}
		s.SampleResources(res)
		srcs = append(srcs, s)
	}
	cfgHosts := cfg.Hosts
	hostState := func() []api.HostInfo {
		out := make([]api.HostInfo, 0, len(srcs))
		for i, s := range srcs {
			hi := api.HostInfo{Name: s.Name(), Address: cfgHosts[i].Address}
			if st, ok := s.(source.Stateful); ok {
				state := st.State()
				hi.Connected, hi.Streams, hi.LastError = state.Connected, state.Streams, state.LastError
			}
			out = append(out, hi)
		}
		return out
	}

	h := hub.New()
	eng := engine.New(be, h, srcs, engine.Config{
		BatchSize:     cfg.BatchSize,
		BatchInterval: cfg.BatchInterval.D(),
		Retention:     cfg.Retention.D(),
	})
	engDone := make(chan struct{})
	go func() {
		defer close(engDone)
		if err := eng.Run(ctx); err != nil {
			log.Printf("kumbu: engine: %v", err)
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.New(be, api.WithHub(h), api.WithHostsFunc(hostState), api.WithVersion(version), api.WithResources(res)),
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
