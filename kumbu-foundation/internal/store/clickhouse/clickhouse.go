// Package clickhouse is the high-volume backend (STORAGE.md section 8.3):
// clickhouse-go v2 (native protocol, pure Go), a MergeTree ordered by
// (app, ts, id) with daily partitions, a tokenbf_v1 skip index on message,
// vectorized RE2 match() for regex, and large batch inserts.
//
// Deviations from the spec, stated plainly: ids are generated client-side
// (ClickHouse has no sequences; the engine is the single writer, so an
// atomic counter seeded from MAX(id) is safe), and Retain performs a real
// lightweight DELETE rather than relying only on native TTL — the
// conformance suite demands row-precise retention, and the engine's hourly
// tick makes the delete cheap. Native TTL can layer on top via options.
package clickhouse

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/js-holdings/kumbu/internal/store"
)

func init() {
	store.Register("clickhouse", func(ctx context.Context, cfg store.Config) (store.Backend, error) {
		return Open(ctx, cfg.DSN)
	})
}

// Backend is the ClickHouse store.Backend.
type Backend struct {
	conn   driver.Conn
	nextID atomic.Int64
}

var _ store.Backend = (*Backend)(nil)

// Open connects to dsn (clickhouse://…) and migrates.
func Open(ctx context.Context, dsn string) (*Backend, error) {
	opts, err := ch.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	conn, err := ch.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("clickhouse: ping: %w", err)
	}
	b := &Backend{conn: conn}
	if err := b.Migrate(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	var max int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM logs`).Scan(&max); err != nil {
		conn.Close()
		return nil, fmt.Errorf("clickhouse: seed id: %w", err)
	}
	b.nextID.Store(max)
	return b, nil
}

func (b *Backend) Close() error { return b.conn.Close() }

func (b *Backend) Caps() store.Capabilities {
	return store.Capabilities{
		FullText:       store.FTNative,
		Regex:          true,
		Histogram:      true,
		Structured:     true,
		RetentionMode:  store.RetDelete,
		PreferredBatch: 50000,
	}
}

// ddl is idempotent; ClickHouse ALTERs are additive so a simple version table
// mirrors the other backends.
var migrations = []string{
	1: `
CREATE TABLE IF NOT EXISTS logs (
  id       Int64,
  ts       Int64,
  host     String,
  app      String,
  service  String,
  instance String,
  name     String,
  stream   String,
  level    String,
  message  String,
  INDEX idx_msg message TYPE tokenbf_v1(32768, 3, 0) GRANULARITY 4
) ENGINE = MergeTree
PARTITION BY toYYYYMMDD(toDateTime(intDiv(ts, 1000000000)))
ORDER BY (app, ts, id)`,
	2: `
CREATE TABLE IF NOT EXISTS instances (
  host       String,
  id         String,
  app        String,
  name       String,
  image      String,
  first_seen Int64,
  last_seen  Int64
) ENGINE = MergeTree ORDER BY (host, id)`,
	3: `
CREATE TABLE IF NOT EXISTS checkpoints (
  host     String,
  instance String,
  ts       Int64
) ENGINE = ReplacingMergeTree(ts) ORDER BY (host, instance)`,
	4: `
ALTER TABLE logs ADD COLUMN IF NOT EXISTS fields String DEFAULT ''`,
}

func (b *Backend) Migrate(ctx context.Context) error {
	if err := b.conn.Exec(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version Int32, applied_at Int64) ENGINE = MergeTree ORDER BY version`); err != nil {
		return fmt.Errorf("clickhouse: migrations table: %w", err)
	}
	var current int32
	if err := b.conn.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	for v := int(current) + 1; v < len(migrations); v++ {
		if err := b.conn.Exec(ctx, migrations[v]); err != nil {
			return fmt.Errorf("clickhouse: migration %d: %w", v, err)
		}
		if err := b.conn.Exec(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			int32(v), time.Now().UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

func (b *Backend) WriteBatch(ctx context.Context, evs []store.LogEvent) error {
	if len(evs) == 0 {
		return nil
	}
	batch, err := b.conn.PrepareBatch(ctx,
		`INSERT INTO logs (id, ts, host, app, service, instance, name, stream, level, fields, message)`)
	if err != nil {
		return fmt.Errorf("clickhouse: prepare: %w", err)
	}
	type key struct{ host, id string }
	type span struct{ first, last int64 }
	marks := map[key]*span{}
	meta := map[key]store.LogEvent{}
	for _, e := range evs {
		id := b.nextID.Add(1)
		ns := e.Time.UnixNano()
		if err := batch.Append(id, ns, e.Host, e.App, e.Service, e.Instance,
			e.Name, e.Stream.String(), e.Level, store.MarshalFields(e.Fields), e.Message); err != nil {
			return fmt.Errorf("clickhouse: append: %w", err)
		}
		if e.Instance == "" {
			continue
		}
		k := key{e.Host, e.Instance}
		if s := marks[k]; s == nil {
			marks[k] = &span{ns, ns}
			meta[k] = e
		} else {
			if ns < s.first {
				s.first = ns
			}
			if ns > s.last {
				s.last = ns
			}
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("clickhouse: send: %w", err)
	}
	if len(marks) == 0 {
		return nil
	}
	ib, err := b.conn.PrepareBatch(ctx,
		`INSERT INTO instances (host, id, app, name, image, first_seen, last_seen)`)
	if err != nil {
		return err
	}
	for k, s := range marks {
		e := meta[k]
		if err := ib.Append(k.host, k.id, e.App, e.Name, "", s.first, s.last); err != nil {
			return err
		}
	}
	return ib.Send()
}

func (b *Backend) Checkpoint(ctx context.Context, host, instance string, t time.Time) error {
	return b.conn.Exec(ctx,
		`INSERT INTO checkpoints (host, instance, ts) VALUES (?, ?, ?)`,
		host, instance, t.UnixNano())
}

func (b *Backend) Since(ctx context.Context, host, instance string) (time.Time, bool, error) {
	var n uint64
	var ns int64
	err := b.conn.QueryRow(ctx,
		`SELECT count(), COALESCE(MAX(ts), 0) FROM checkpoints WHERE host = ? AND instance = ?`,
		host, instance).Scan(&n, &ns)
	if err != nil {
		return time.Time{}, false, err
	}
	if n == 0 {
		return time.Time{}, false, nil
	}
	return time.Unix(0, ns).UTC(), true, nil
}

// instanceAgg collapses per-batch instance rows into the latest view. The
// span aliases (fs/ls) deliberately differ from the source column names —
// ClickHouse propagates aliases into outer queries, and `MAX(x) AS x` breaks
// any outer aggregate over x.
const instanceAgg = `
SELECT host, id,
       argMax(app,  last_seen) AS app,
       argMax(name, last_seen) AS name,
       argMax(image, last_seen) AS image,
       MIN(first_seen) AS fs,
       MAX(last_seen)  AS ls
FROM instances GROUP BY host, id`

func (b *Backend) Apps(ctx context.Context) ([]store.App, error) {
	rows, err := b.conn.Query(ctx, `
SELECT app, groupUniqArray(host), MIN(fs), MAX(ls) AS newest, toInt64(COUNT(*))
FROM (`+instanceAgg+`) GROUP BY app ORDER BY newest DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.App
	for rows.Next() {
		var a store.App
		var first, last, n int64
		if err := rows.Scan(&a.Key, &a.Hosts, &first, &last, &n); err != nil {
			return nil, err
		}
		a.Instances = int(n)
		a.FirstSeen, a.LastSeen = time.Unix(0, first).UTC(), time.Unix(0, last).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

func (b *Backend) Instances(ctx context.Context, app, host string) ([]store.Instance, error) {
	rows, err := b.conn.Query(ctx, `
SELECT id, app, host, name, image, fs, ls
FROM (`+instanceAgg+`)
WHERE (? = '' OR app = ?) AND (? = '' OR host = ?)
ORDER BY ls DESC`, app, app, host, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Instance
	for rows.Next() {
		var in store.Instance
		var first, last int64
		if err := rows.Scan(&in.ID, &in.App, &in.Host, &in.Name, &in.Image, &first, &last); err != nil {
			return nil, err
		}
		in.FirstSeen, in.LastSeen = time.Unix(0, first).UTC(), time.Unix(0, last).UTC()
		out = append(out, in)
	}
	return out, rows.Err()
}

// Retain counts then lightweight-DELETEs rows older than the cutoff; whole
// expired partitions are dropped for O(1) reclaim.
func (b *Backend) Retain(ctx context.Context, olderThan time.Time) (int64, error) {
	ns := olderThan.UnixNano()
	var n uint64
	if err := b.conn.QueryRow(ctx, `SELECT count() FROM logs WHERE ts < ?`, ns).Scan(&n); err != nil {
		return 0, err
	}
	if n > 0 {
		if err := b.conn.Exec(ctx, `DELETE FROM logs WHERE ts < ?`, ns); err != nil {
			return 0, fmt.Errorf("clickhouse: retain: %w", err)
		}
	}
	_ = b.conn.Exec(ctx, `DELETE FROM instances WHERE last_seen < ?`, ns)
	_ = b.conn.Exec(ctx, `DELETE FROM checkpoints WHERE ts < ?`, ns)
	// Drop partitions that now lie entirely before the cutoff day.
	cutoffDay := time.Unix(0, ns).UTC().Format("20060102")
	rows, err := b.conn.Query(ctx, `
SELECT DISTINCT partition, partition_id FROM system.parts
WHERE database = currentDatabase() AND table = 'logs' AND active`)
	if err == nil {
		var ids []string
		for rows.Next() {
			var p, pid string
			if rows.Scan(&p, &pid) == nil && p < cutoffDay {
				ids = append(ids, pid)
			}
		}
		rows.Close()
		for _, pid := range ids {
			_ = b.conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE logs DROP PARTITION ID '%s'`, pid))
		}
	}
	return int64(n), nil
}
