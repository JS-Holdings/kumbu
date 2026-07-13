// Package sqlite is the default kumbu backend: embedded, one file, pure Go
// (modernc.org/sqlite, no CGO). WAL mode, FTS5 with automatic LIKE fallback,
// an RE2 regexp() scalar, keyset pagination, Delete-mode retention.
// See DESIGN.md section 6.1, STORAGE.md section 8.1, QUERY.md section 5.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/js-holdings/kumbu/internal/store"
	sqlite3 "modernc.org/sqlite"
)

func init() {
	sqlite3.MustRegisterDeterministicScalarFunction("regexp", 2, regexpFn)
	store.Register("sqlite", func(ctx context.Context, cfg store.Config) (store.Backend, error) {
		return Open(ctx, cfg.DSN)
	})
}

// Backend is the SQLite store.Backend.
type Backend struct {
	db  *sql.DB
	wmu sync.Mutex // SQLite has one writer; serialize write transactions
	fts bool       // FTS5 available in this build/database
}

var _ store.Backend = (*Backend)(nil)

// Open opens (creating if needed) the database at path and migrates it.
func Open(ctx context.Context, path string) (*Backend, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(runtime.NumCPU() + 1)
	b := &Backend{db: db}
	if err := b.Migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return b, nil
}

// dsn appends the per-connection pragmas so every pooled connection is
// configured identically (DESIGN.md section 6.1).
func dsn(path string) string {
	pragmas := "_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(10000)" +
		"&_pragma=auto_vacuum(INCREMENTAL)"
	if strings.Contains(path, "?") {
		return path + "&" + pragmas
	}
	if !strings.HasPrefix(path, "file:") {
		path = "file:" + path
	}
	return path + "?" + pragmas
}

// migrations are versioned, forward-only and idempotent (STORAGE.md
// section 9). FTS objects are created separately so a build without FTS5
// degrades to LIKE instead of failing.
var migrations = []string{
	1: `
CREATE TABLE IF NOT EXISTS logs (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  ts       INTEGER NOT NULL,             -- unix nanos
  host     TEXT NOT NULL DEFAULT '',
  app      TEXT NOT NULL DEFAULT '',
  service  TEXT NOT NULL DEFAULT '',
  instance TEXT NOT NULL DEFAULT '',
  name     TEXT NOT NULL DEFAULT '',
  stream   TEXT NOT NULL DEFAULT 'stdout',
  message  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_logs_app_ts      ON logs(app, ts);
CREATE INDEX IF NOT EXISTS idx_logs_host_ts     ON logs(host, ts);
CREATE INDEX IF NOT EXISTS idx_logs_instance_ts ON logs(instance, ts);
CREATE INDEX IF NOT EXISTS idx_logs_ts_id       ON logs(ts, id);
CREATE TABLE IF NOT EXISTS instances (
  host       TEXT NOT NULL,
  id         TEXT NOT NULL,
  app        TEXT NOT NULL DEFAULT '',
  name       TEXT NOT NULL DEFAULT '',
  image      TEXT NOT NULL DEFAULT '',
  first_seen INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  PRIMARY KEY (host, id)
);
CREATE INDEX IF NOT EXISTS idx_instances_app ON instances(app);
CREATE TABLE IF NOT EXISTS checkpoints (
  host     TEXT NOT NULL,
  instance TEXT NOT NULL,
  ts       INTEGER NOT NULL,
  PRIMARY KEY (host, instance)
);`,
	2: `
ALTER TABLE logs ADD COLUMN level TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_logs_level_ts ON logs(level, ts);`,
	3: `
ALTER TABLE logs ADD COLUMN fields TEXT NOT NULL DEFAULT '';`,
}

const ftsDDL = `
CREATE VIRTUAL TABLE IF NOT EXISTS logs_fts USING fts5(message, content='logs', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS logs_fts_ai AFTER INSERT ON logs BEGIN
  INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;
CREATE TRIGGER IF NOT EXISTS logs_fts_ad AFTER DELETE ON logs BEGIN
  INSERT INTO logs_fts(logs_fts, rowid, message) VALUES ('delete', old.id, old.message);
END;`

func (b *Backend) Migrate(ctx context.Context) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if _, err := b.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("sqlite: migrations table: %w", err)
	}
	var current int
	if err := b.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	for v := current + 1; v < len(migrations); v++ {
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("sqlite: migration %d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`,
			v, time.Now().UnixNano()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	// FTS is best-effort: builds without FTS5 fall back to LIKE and say so
	// via Caps (the ftsEnabled flag of DESIGN.md section 6.1).
	if _, err := b.db.ExecContext(ctx, ftsDDL); err == nil {
		b.fts = true
	}
	return nil
}

func (b *Backend) Caps() store.Capabilities {
	ft := store.FTSubstring
	if b.fts {
		ft = store.FTNative
	}
	return store.Capabilities{
		FullText:       ft,
		Regex:          true,
		Histogram:      true,
		Structured:     true,
		RetentionMode:  store.RetDelete,
		PreferredBatch: 500,
	}
}

func (b *Backend) Close() error { return b.db.Close() }

func (b *Backend) WriteBatch(ctx context.Context, evs []store.LogEvent) error {
	if len(evs) == 0 {
		return nil
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	insLog, err := tx.PrepareContext(ctx, `
INSERT INTO logs (ts, host, app, service, instance, name, stream, level, fields, message)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insLog.Close()
	insInst, err := tx.PrepareContext(ctx, `
INSERT INTO instances (host, id, app, name, image, first_seen, last_seen)
VALUES (?, ?, ?, ?, '', ?, ?)
ON CONFLICT (host, id) DO UPDATE SET
  app        = excluded.app,
  name       = excluded.name,
  first_seen = MIN(first_seen, excluded.first_seen),
  last_seen  = MAX(last_seen, excluded.last_seen)`)
	if err != nil {
		return err
	}
	defer insInst.Close()

	for _, e := range evs {
		ns := e.Time.UnixNano()
		if _, err := insLog.ExecContext(ctx,
			ns, e.Host, e.App, e.Service, e.Instance, e.Name, e.Stream.String(), e.Level,
			store.MarshalFields(e.Fields), e.Message); err != nil {
			return fmt.Errorf("sqlite: insert log: %w", err)
		}
		if e.Instance != "" {
			if _, err := insInst.ExecContext(ctx,
				e.Host, e.Instance, e.App, e.Name, ns, ns); err != nil {
				return fmt.Errorf("sqlite: upsert instance: %w", err)
			}
		}
	}
	return tx.Commit()
}

func (b *Backend) Checkpoint(ctx context.Context, host, instance string, t time.Time) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	_, err := b.db.ExecContext(ctx, `
INSERT INTO checkpoints (host, instance, ts) VALUES (?, ?, ?)
ON CONFLICT (host, instance) DO UPDATE SET ts = MAX(ts, excluded.ts)`,
		host, instance, t.UnixNano())
	return err
}

func (b *Backend) Since(ctx context.Context, host, instance string) (time.Time, bool, error) {
	var ns int64
	err := b.db.QueryRowContext(ctx,
		`SELECT ts FROM checkpoints WHERE host = ? AND instance = ?`, host, instance).Scan(&ns)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(0, ns).UTC(), true, nil
}

// Apps derives the application view from the instances table — a cheap
// aggregate over a small table, never a logs scan.
func (b *Backend) Apps(ctx context.Context) ([]store.App, error) {
	rows, err := b.db.QueryContext(ctx, `
SELECT app, GROUP_CONCAT(DISTINCT host), MIN(first_seen), MAX(last_seen), COUNT(*)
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
	rows, err := b.db.QueryContext(ctx, `
SELECT id, app, host, name, image, first_seen, last_seen
FROM instances
WHERE (? = '' OR app = ?) AND (? = '' OR host = ?)
ORDER BY last_seen DESC`, app, app, host, host)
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

func (b *Backend) Retain(ctx context.Context, olderThan time.Time) (int64, error) {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	ns := olderThan.UnixNano()
	res, err := b.db.ExecContext(ctx, `DELETE FROM logs WHERE ts < ?`, ns)
	if err != nil {
		return 0, err
	}
	deleted, _ := res.RowsAffected()
	if _, err := b.db.ExecContext(ctx, `DELETE FROM instances WHERE last_seen < ?`, ns); err != nil {
		return deleted, err
	}
	if _, err := b.db.ExecContext(ctx, `DELETE FROM checkpoints WHERE ts < ?`, ns); err != nil {
		return deleted, err
	}
	// Housekeeping: FTS merge, reclaim freed pages, truncate the WAL.
	if b.fts {
		_, _ = b.db.ExecContext(ctx, `INSERT INTO logs_fts(logs_fts) VALUES ('optimize')`)
	}
	_, _ = b.db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	_, _ = b.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return deleted, nil
}

// --- regexp() scalar ---

// reCache bounds compiled-pattern memory; queries reuse a handful of patterns.
var reCache = struct {
	sync.Mutex
	m map[string]*regexp.Regexp
}{m: map[string]*regexp.Regexp{}}

func cachedRegexp(pattern string) (*regexp.Regexp, error) {
	reCache.Lock()
	defer reCache.Unlock()
	if re, ok := reCache.m[pattern]; ok {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if len(reCache.m) >= 256 {
		reCache.m = map[string]*regexp.Regexp{}
	}
	reCache.m[pattern] = re
	return re, nil
}

// regexpFn implements regexp(pattern, text) — RE2, so linear-time by
// construction (no ReDoS).
func regexpFn(_ *sqlite3.FunctionContext, args []driver.Value) (driver.Value, error) {
	pattern, err := argString(args[0])
	if err != nil {
		return nil, err
	}
	text, err := argString(args[1])
	if err != nil {
		return nil, err
	}
	re, err := cachedRegexp(pattern)
	if err != nil {
		return nil, fmt.Errorf("regexp: %w", err)
	}
	if re.MatchString(text) {
		return int64(1), nil
	}
	return int64(0), nil
}

func argString(v driver.Value) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case nil:
		return "", nil
	default:
		return "", fmt.Errorf("regexp: unsupported argument type %T", v)
	}
}
