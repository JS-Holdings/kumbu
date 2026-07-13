package clickhouse

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/storetest"
)

// startClickHouse runs a throwaway clickhouse-server via the local Docker
// daemon and returns the base DSN. Skips when Docker is unavailable.
func startClickHouse(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping dockerized clickhouse conformance")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker unavailable: skipping clickhouse conformance")
	}
	out, err := exec.Command("docker", "run", "-d", "--rm",
		"-e", "CLICKHOUSE_PASSWORD=kumbu", "-e", "CLICKHOUSE_DB=kumbu",
		"--ulimit", "nofile=262144:262144",
		"-p", "127.0.0.1:0:9000", "clickhouse/clickhouse-server:24.8-alpine").Output()
	if err != nil {
		t.Skipf("cannot start clickhouse container: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })

	port, err := exec.Command("docker", "port", id, "9000/tcp").Output()
	if err != nil {
		t.Fatalf("docker port: %v", err)
	}
	addr := strings.TrimSpace(strings.Split(string(port), "\n")[0])
	dsn := fmt.Sprintf("clickhouse://default:kumbu@%s/kumbu?dial_timeout=5s", addr)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for {
		opts, perr := ch.ParseDSN(dsn)
		if perr != nil {
			t.Fatal(perr)
		}
		conn, cerr := ch.Open(opts)
		if cerr == nil {
			if cerr = conn.Ping(ctx); cerr == nil {
				conn.Close()
				return dsn
			}
			conn.Close()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("clickhouse never became ready: %v", cerr)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// freshDB gives every conformance open() its own database, so previously
// returned backends are never disturbed.
var dbSeq int

func freshDB(t *testing.T, baseDSN string) string {
	t.Helper()
	ctx := context.Background()
	opts, err := ch.ParseDSN(baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ch.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	dbSeq++
	name := fmt.Sprintf("kumbu_test_%d", dbSeq)
	if err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	return strings.Replace(baseDSN, "/kumbu?", "/"+name+"?", 1)
}

func TestConformance(t *testing.T) {
	base := startClickHouse(t)
	storetest.RunConformance(t, func() store.Backend {
		b, err := Open(context.Background(), freshDB(t, base))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { b.Close() })
		return b
	})
}
