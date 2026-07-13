package postgres

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/storetest"
)

// startPostgres runs a throwaway postgres:16-alpine via the local Docker
// daemon and returns its DSN. Skips when Docker is unavailable — CI runs this
// where Docker exists; unit runs elsewhere still cover everything else.
func startPostgres(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping dockerized postgres conformance")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker unavailable: skipping postgres conformance")
	}
	out, err := exec.Command("docker", "run", "-d", "--rm",
		"-e", "POSTGRES_PASSWORD=kumbu", "-e", "POSTGRES_DB=kumbu",
		"-p", "127.0.0.1:0:5432", "postgres:16-alpine").Output()
	if err != nil {
		t.Skipf("cannot start postgres container: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })

	port, err := exec.Command("docker", "port", id, "5432/tcp").Output()
	if err != nil {
		t.Fatalf("docker port: %v", err)
	}
	addr := strings.TrimSpace(strings.Split(string(port), "\n")[0])
	dsn := fmt.Sprintf("postgres://postgres:kumbu@%s/kumbu?sslmode=disable", addr)

	// Wait for readiness.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for {
		pool, err := pgxpool.New(ctx, dsn)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				pool.Close()
				return dsn
			}
			pool.Close()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("postgres never became ready: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// freshDB creates a brand-new database per open(), so every backend the
// conformance suite holds is isolated — open() must never disturb a
// previously returned backend.
var dbSeq int

func freshDB(t *testing.T, baseDSN string) string {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dbSeq++
	name := fmt.Sprintf("kumbu_test_%d", dbSeq)
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	return strings.Replace(baseDSN, "/kumbu?", "/"+name+"?", 1)
}

func TestConformance(t *testing.T) {
	base := startPostgres(t)
	storetest.RunConformance(t, func() store.Backend {
		b, err := Open(context.Background(), freshDB(t, base))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { b.Close() })
		return b
	})
}

// Partition-drop retention: rows on fully-expired days disappear AND their
// partitions are dropped; the boundary day is trimmed row-precisely.
func TestPartitionRetention(t *testing.T) {
	dsn := freshDB(t, startPostgres(t))
	ctx := context.Background()
	b, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	day := func(d int, h int) time.Time {
		return time.Date(2026, 7, 10+d, h, 0, 0, 0, time.UTC)
	}
	var evs []store.LogEvent
	for d := 0; d < 3; d++ {
		for h := 0; h < 2; h++ {
			evs = append(evs, store.LogEvent{Time: day(d, 8+h), Host: "h", App: "a",
				Instance: "i", Message: fmt.Sprintf("d%dh%d", d, h)})
		}
	}
	if err := b.WriteBatch(ctx, evs); err != nil {
		t.Fatal(err)
	}

	parts := func() int {
		var n int
		if err := b.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent
WHERE p.relname = 'logs'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if parts() != 3 {
		t.Fatalf("want 3 daily partitions, got %d", parts())
	}

	// Cutoff at day-2 09:00: days 0 and 1 fully expire (partitions dropped),
	// and day 2 is trimmed row-precisely — its 08:00 row goes, 09:00 stays.
	deleted, err := b.Retain(ctx, day(2, 9))
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 5 {
		t.Fatalf("deleted want 5, got %d", deleted)
	}
	if parts() != 1 {
		t.Fatalf("expired partitions not dropped: %d remain", parts())
	}
	r, err := b.Search(ctx, query.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Logs) != 1 || r.Logs[0].Message != "d2h1" {
		t.Fatalf("survivor wrong: %v", r.Logs)
	}
}
