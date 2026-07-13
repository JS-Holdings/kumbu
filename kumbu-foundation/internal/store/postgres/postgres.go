// Package postgres is the bring-your-own-relational-database backend
// (STORAGE.md section 8.2): pgx (pure Go), a logs table range-partitioned by
// day so retention can drop whole partitions, a generated tsvector column
// with a GIN index for full-text, POSIX regex, and COPY for bulk ingest.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/js-holdings/kumbu/internal/store"
)

func init() {
	store.Register("postgres", func(ctx context.Context, cfg store.Config) (store.Backend, error) {
		return Open(ctx, cfg.DSN)
	})
}

// Backend is the PostgreSQL store.Backend.
type Backend struct {
	pool *pgxpool.Pool

	mu   sync.Mutex
	days map[int64]bool // partition-created cache (unix day)
}

var _ store.Backend = (*Backend)(nil)

// Open connects to dsn (postgres://…) and migrates. Fails fast when the
// database is unreachable — never buffer against a dead store.
func Open(ctx context.Context, dsn string) (*Backend, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	b := &Backend{pool: pool, days: map[int64]bool{}}
	if err := b.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return b, nil
}

func (b *Backend) Close() error { b.pool.Close(); return nil }

func (b *Backend) Caps() store.Capabilities {
	return store.Capabilities{
		FullText:       store.FTNative,
		Regex:          true,
		Histogram:      true,
		Structured:     true,
		RetentionMode:  store.RetPartition,
		PreferredBatch: 2000,
	}
}

// migrations are versioned, forward-only, idempotent. The tsvector uses the
// 'simple' configuration: no stemming, no stopwords — token semantics close
// to SQLite FTS5's unicode61, so results agree across backends.
var migrations = []string{
	1: `
CREATE SEQUENCE IF NOT EXISTS logs_id_seq;
CREATE TABLE IF NOT EXISTS logs (
  id       bigint NOT NULL DEFAULT nextval('logs_id_seq'),
  ts       bigint NOT NULL,
  host     text NOT NULL DEFAULT '',
  app      text NOT NULL DEFAULT '',
  service  text NOT NULL DEFAULT '',
  instance text NOT NULL DEFAULT '',
  name     text NOT NULL DEFAULT '',
  stream   text NOT NULL DEFAULT 'stdout',
  level    text NOT NULL DEFAULT '',
  message  text NOT NULL DEFAULT '',
  tsv      tsvector GENERATED ALWAYS AS (to_tsvector('simple', message)) STORED
) PARTITION BY RANGE (ts);
CREATE INDEX IF NOT EXISTS idx_logs_app_ts      ON logs(app, ts);
CREATE INDEX IF NOT EXISTS idx_logs_host_ts     ON logs(host, ts);
CREATE INDEX IF NOT EXISTS idx_logs_instance_ts ON logs(instance, ts);
CREATE INDEX IF NOT EXISTS idx_logs_ts_id       ON logs(ts, id);
CREATE INDEX IF NOT EXISTS idx_logs_level_ts    ON logs(level, ts);
CREATE INDEX IF NOT EXISTS idx_logs_tsv         ON logs USING GIN(tsv);
CREATE TABLE IF NOT EXISTS instances (
  host       text NOT NULL,
  id         text NOT NULL,
  app        text NOT NULL DEFAULT '',
  name       text NOT NULL DEFAULT '',
  image      text NOT NULL DEFAULT '',
  first_seen bigint NOT NULL,
  last_seen  bigint NOT NULL,
  PRIMARY KEY (host, id)
);
CREATE INDEX IF NOT EXISTS idx_instances_app ON instances(app);
CREATE TABLE IF NOT EXISTS checkpoints (
  host     text NOT NULL,
  instance text NOT NULL,
  ts       bigint NOT NULL,
  PRIMARY KEY (host, instance)
);`,
	2: `
ALTER TABLE logs ADD COLUMN IF NOT EXISTS fields jsonb;`,
}

func (b *Backend) Migrate(ctx context.Context) error {
	if _, err := b.pool.Exec(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, applied_at bigint NOT NULL)`); err != nil {
		return fmt.Errorf("postgres: migrations table: %w", err)
	}
	var current int
	if err := b.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	for v := current + 1; v < len(migrations); v++ {
		tx, err := b.pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, migrations[v]); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("postgres: migration %d: %w", v, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES ($1, $2)`,
			v, time.Now().UnixNano()); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

const dayNs = int64(24 * time.Hour)

// ensurePartitions creates the daily partitions the batch needs. Indexes on
// the parent propagate automatically.
func (b *Backend) ensurePartitions(ctx context.Context, evs []store.LogEvent) error {
	need := map[int64]bool{}
	b.mu.Lock()
	for _, e := range evs {
		d := e.Time.UnixNano() / dayNs
		if !b.days[d] {
			need[d] = true
		}
	}
	b.mu.Unlock()
	for d := range need {
		start, end := d*dayNs, (d+1)*dayNs
		name := "logs_p" + time.Unix(0, start).UTC().Format("20060102")
		if _, err := b.pool.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF logs FOR VALUES FROM (%d) TO (%d)`,
			name, start, end)); err != nil {
			return fmt.Errorf("postgres: partition %s: %w", name, err)
		}
		b.mu.Lock()
		b.days[d] = true
		b.mu.Unlock()
	}
	return nil
}

var copyCols = []string{"ts", "host", "app", "service", "instance", "name", "stream", "level", "fields", "message"}

func (b *Backend) WriteBatch(ctx context.Context, evs []store.LogEvent) error {
	if len(evs) == 0 {
		return nil
	}
	if err := b.ensurePartitions(ctx, evs); err != nil {
		return err
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	_, err = tx.CopyFrom(ctx, pgx.Identifier{"logs"}, copyCols,
		pgx.CopyFromSlice(len(evs), func(i int) ([]any, error) {
			e := evs[i]
			var fields any // nil → NULL for unstructured lines
			if f := store.MarshalFields(e.Fields); f != "" {
				fields = f
			}
			return []any{e.Time.UnixNano(), e.Host, e.App, e.Service, e.Instance,
				e.Name, e.Stream.String(), e.Level, fields, e.Message}, nil
		}))
	if err != nil {
		return fmt.Errorf("postgres: copy: %w", err)
	}

	// Instance upserts: one row per (host, instance) in the batch.
	type span struct{ first, last int64 }
	type key struct{ host, id string }
	marks := map[key]*span{}
	meta := map[key]store.LogEvent{}
	for _, e := range evs {
		if e.Instance == "" {
			continue
		}
		k := key{e.Host, e.Instance}
		ns := e.Time.UnixNano()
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
	for k, s := range marks {
		e := meta[k]
		if _, err := tx.Exec(ctx, `
INSERT INTO instances (host, id, app, name, image, first_seen, last_seen)
VALUES ($1, $2, $3, $4, '', $5, $6)
ON CONFLICT (host, id) DO UPDATE SET
  app        = EXCLUDED.app,
  name       = EXCLUDED.name,
  first_seen = LEAST(instances.first_seen, EXCLUDED.first_seen),
  last_seen  = GREATEST(instances.last_seen, EXCLUDED.last_seen)`,
			k.host, k.id, e.App, e.Name, s.first, s.last); err != nil {
			return fmt.Errorf("postgres: upsert instance: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (b *Backend) Checkpoint(ctx context.Context, host, instance string, t time.Time) error {
	_, err := b.pool.Exec(ctx, `
INSERT INTO checkpoints (host, instance, ts) VALUES ($1, $2, $3)
ON CONFLICT (host, instance) DO UPDATE SET ts = GREATEST(checkpoints.ts, EXCLUDED.ts)`,
		host, instance, t.UnixNano())
	return err
}

func (b *Backend) Since(ctx context.Context, host, instance string) (time.Time, bool, error) {
	var ns int64
	err := b.pool.QueryRow(ctx,
		`SELECT ts FROM checkpoints WHERE host = $1 AND instance = $2`, host, instance).Scan(&ns)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(0, ns).UTC(), true, nil
}

func (b *Backend) Apps(ctx context.Context) ([]store.App, error) {
	rows, err := b.pool.Query(ctx, `
SELECT app, STRING_AGG(DISTINCT host, ','), MIN(first_seen), MAX(last_seen), COUNT(*)
FROM instances GROUP BY app ORDER BY MAX(last_seen) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.App
	for rows.Next() {
		var a store.App
		var hosts string
		var first, last int64
		if err := rows.Scan(&a.Key, &hosts, &first, &last, &a.Instances); err != nil {
			return nil, err
		}
		a.Hosts = strings.Split(hosts, ",")
		a.FirstSeen, a.LastSeen = time.Unix(0, first).UTC(), time.Unix(0, last).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

func (b *Backend) Instances(ctx context.Context, app, host string) ([]store.Instance, error) {
	rows, err := b.pool.Query(ctx, `
SELECT id, app, host, name, image, first_seen, last_seen
FROM instances
WHERE ($1 = '' OR app = $1) AND ($2 = '' OR host = $2)
ORDER BY last_seen DESC`, app, host)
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

// Retain deletes rows older than the cutoff (exact, so the guarantee is
// row-precise), then drops any daily partition that now lies entirely before
// the cutoff — the O(1) reclaim that motivates partitioning.
func (b *Backend) Retain(ctx context.Context, olderThan time.Time) (int64, error) {
	ns := olderThan.UnixNano()
	tag, err := b.pool.Exec(ctx, `DELETE FROM logs WHERE ts < $1`, ns)
	if err != nil {
		return 0, err
	}
	deleted := tag.RowsAffected()
	if _, err := b.pool.Exec(ctx, `DELETE FROM instances WHERE last_seen < $1`, ns); err != nil {
		return deleted, err
	}
	if _, err := b.pool.Exec(ctx, `DELETE FROM checkpoints WHERE ts < $1`, ns); err != nil {
		return deleted, err
	}
	// Drop fully-expired (now empty) partitions.
	rows, err := b.pool.Query(ctx, `
SELECT c.relname FROM pg_inherits i
JOIN pg_class c ON c.oid = i.inhrelid
JOIN pg_class p ON p.oid = i.inhparent
WHERE p.relname = 'logs'`)
	if err != nil {
		return deleted, nil // partitions stay; rows are already gone
	}
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	rows.Close()
	cutoffDay := ns / dayNs
	for _, n := range names {
		t, err := time.Parse("20060102", strings.TrimPrefix(n, "logs_p"))
		if err != nil {
			continue
		}
		if day := t.UnixNano() / dayNs; day+1 <= cutoffDay {
			_, _ = b.pool.Exec(ctx, "DROP TABLE IF EXISTS "+n)
			b.mu.Lock()
			delete(b.days, day)
			b.mu.Unlock()
		}
	}
	return deleted, nil
}
