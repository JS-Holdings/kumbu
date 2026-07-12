# kumbu — Storage Design

> Persistence is **pluggable**: run the embedded default and never think about
> it, or point kumbu at your own database. SQLite by default (zero-dependency,
> one file), PostgreSQL or ClickHouse when you want to bring your own.

Extends `DESIGN.md` §6 (storage) and reconciles `QUERY.md` (the query AST is the
portable contract; each backend compiles it its own way). This document owns the
backend interface, the driver model, capabilities, the reference backends, and
the conformance suite.

---

## 1. Goals

1. **Bring your own database.** The store is one interface with swappable
   implementations selected by config. No code change to switch.
2. **Zero-dependency default.** SQLite stays the default so the "one binary,
   one file, `compose up`" promise holds for the 80% case.
3. **Honest capabilities.** Backends differ. Each declares what it supports;
   the API and UI degrade *visibly*, never silently returning wrong results.
4. **Portable queries.** The `kq` language and its AST are backend-agnostic.
   Each backend compiles the AST to its own dialect and indexes.
5. **Provable correctness.** A shared conformance suite every backend must pass
   for the features it claims — so community backends can be trusted.

### Non-goals

- **A lowest-common-denominator SQL abstraction.** Rejected: it would neuter
  FTS5, `tsvector`, and skip-indexes down to `LIKE` and kill the whole point.
  Each backend owns its schema, indexes, and query execution.
- **Runtime dynamic plugins.** Go's `plugin` package is Linux-only,
  version-locked, and fragile. We use **compile-time driver registration**
  (`database/sql`-style) and say so plainly rather than pretend otherwise.

---

## 2. What's shared vs backend-owned

| Concern | Owner |
|---------|-------|
| Collection, identity, hub, live tail | Core (backend-independent) |
| Batching policy + backpressure (never drop durable) | Core / engine |
| Retention *scheduling* (when to prune) | Core / engine |
| The query language + **AST** | Core (`query` package) |
| HTTP API, capability negotiation | Core (`api`) |
| **Schema, indexes** | Backend |
| **Bulk-insert method** (tx / COPY / async batch) | Backend |
| **Search execution** (how the AST is realized) | Backend |
| **Retention mechanism** (delete / drop partition / TTL) | Backend |
| **Migrations** | Backend |

> **Scope: this is the *log* store.** Control-plane data — users, invitations,
> sessions, API tokens, audit — does **not** live in the log backend (you can't
> put mutable user rows in ClickHouse sensibly). It lives in a separate small
> **metadata store** (local SQLite by default), specified in `AUTH.md` §3. The
> `Backend` interface here is ingest + search only.

The engine hands the backend batches and an AST; the backend decides how to
store and how to answer. Everything above the interface is written once.

---

## 3. The `Backend` interface

```go
package store

// Backend is the persistence contract. One implementation per database.
type Backend interface {
    Migrate(ctx context.Context) error                 // create/upgrade schema

    WriteBatch(ctx context.Context, ev []LogEvent) error // engine pre-batches; backend bulk-inserts

    Checkpoint(ctx context.Context, host, instance string, ts time.Time) error
    Since(ctx context.Context, host, instance string) (time.Time, bool, error)

    Apps(ctx context.Context) ([]App, error)
    Instances(ctx context.Context, app, host string) ([]Instance, error)

    Search(ctx context.Context, q query.Query) (Result, error)
    Histogram(ctx context.Context, q query.Query, bucket time.Duration) ([]Bucket, error)

    Retain(ctx context.Context, olderThan time.Time) (deleted int64, err error)

    Caps() Capabilities
    Close() error
}

type Result struct {
    Logs   []LogEvent
    Cursor *query.Cursor // keyset cursor for the next page
    Stats  Stats         // rows, elapsed, mode, plan tag (see QUERY.md §8)
}
```

### Driver registration & selection

```go
// OpenFunc constructs a Backend from config.
type OpenFunc func(ctx context.Context, cfg Config) (Backend, error)

// Register makes a backend available under a driver name (call from init()).
func Register(name string, open OpenFunc)

type Config struct {
    Driver    string
    DSN       string
    Options   map[string]any // driver-specific tuning
    Retention time.Duration  // engine-wide; backend picks the mechanism
    BatchHint int            // engine's batch size; backend may raise via Caps
}
```

Backends self-register in `init()` and are wired in via blank import in a single
`backends` aggregator file (build-tag gated, §12). The engine calls
`store.Open(cfg)` and gets back a `Backend` — it never imports a concrete
backend package.

---

## 4. Capabilities & graceful degradation

Backends are not equal. Each declares what it can do; the system adapts.

```go
type Capabilities struct {
    FullText       FullTextMode  // None | Substring | Native
    Regex          bool
    Histogram      bool
    Structured     bool          // JSON field filtering (v0.3)
    RetentionMode  RetentionMode // Delete | Partition | NativeTTL
    PreferredBatch int           // backend's ideal WriteBatch size
}
```

Rules:

- `Caps()` is surfaced at `GET /api/health`, so the UI **disables affordances a
  backend can't serve** (e.g. hides the regex toggle, hides the histogram strip).
- If a query uses an unsupported feature, the compiler returns **HTTP 422** with
  a precise message (`"regex line filters are not supported by the 'mybackend'
  backend"`) — or degrades to a documented weaker form where that's safe (e.g.
  `Substring` full-text instead of `Native` tokenization). Never a silent wrong
  answer.
- `ErrUnsupported` is a sentinel; the conformance suite (§10) asserts that any
  feature absent from `Caps()` returns it rather than misbehaving.

---

## 5. Ingest: batching lives in the engine

- The **engine** batches by `batch_size` / `batch_interval`, applies the
  never-drop backpressure policy (`DESIGN.md` §6.2), and calls `WriteBatch`.
- The **backend** performs the idiomatic bulk insert: SQLite → one transaction,
  multi-row insert; Postgres → `COPY` via `pgx.CopyFrom`; ClickHouse → large
  async batch insert.
- A backend that wants bigger batches sets `Caps().PreferredBatch` (ClickHouse
  likes tens of thousands); the engine honors it within a memory bound. One
  batching policy, backend-tuned sizes.

---

## 6. Retention: three mechanisms, one schedule

The engine runs the retention *tick*; the backend chooses the *mechanism* via
`RetentionMode`:

| Mode | Backend | Mechanism | Cost |
|------|---------|-----------|------|
| `Delete` | SQLite | `DELETE … WHERE ts < ?` + incremental vacuum | O(rows deleted) |
| `Partition` | Postgres | `DROP` whole time-range partitions | O(1), no bloat |
| `NativeTTL` | ClickHouse | table `TTL ts + INTERVAL N DAY` | free (DB expires) |

For `NativeTTL`, `Retain()` is a no-op — the database enforces retention itself;
the engine only ensures the TTL is configured to match `retention`.

---

## 7. Query compilation is per-backend

This reconciles `QUERY.md`. The portable contract is the **`query.Query` AST**.
The SQL shown in `QUERY.md` §5 is specifically the **SQLite compiler**; every
backend realizes the same AST with its own dialect and index strategy:

| AST element | SQLite | PostgreSQL | ClickHouse |
|-------------|--------|------------|------------|
| label `=` / `!=` | indexed column eq | indexed column eq | primary-key column eq |
| label `=~` regex | `regexp()` scalar (RE2) | `~` / `~*` (POSIX) | `match()` (RE2) |
| time range | `(app, ts)` index | partition pruning + `BRIN(ts)` | primary-key `(…, ts)` skip |
| contains `\|=` | FTS5 `MATCH` | `tsvector` GIN (`websearch_to_tsquery`) | `tokenbf_v1` skip-index + `hasToken` |
| not-contains `!=` | FTS5 `NOT` / `NOT LIKE` | `NOT @@` / `NOT ILIKE` | `NOT hasToken` |
| regex line `\|~` | `regexp()` post-narrow | `~` post-narrow | `match()` (vectorized) |
| keyset page | `(ts,id) < (?,?)` | `(ts,id) < (?,?)` | `(ts,id) < (?,?)` |
| histogram | `ts/bucket GROUP BY` | `date_bin() GROUP BY` | `toStartOfInterval() GROUP BY` |

Same query text, same AST, same *results* (guaranteed by conformance) — each
backend just takes its own fast road there. The `plan` tag in `Stats` reports
which road ran.

---

## 8. Reference backends

### 8.1 SQLite — default, embedded

Exactly `DESIGN.md` §6.1 / `QUERY.md` §5. `modernc.org/sqlite` (pure Go), WAL,
FTS5, `regexp()` scalar, single writer, `Delete` retention. Zero external
dependencies; the database is one file.

`Caps`: FullText `Native`, Regex ✓, Histogram ✓, Structured ✓,
Retention `Delete`, PreferredBatch 500.

**Best for:** one host to a small fleet, tens of services — "just works."

### 8.2 PostgreSQL — bring your own relational DB

- Driver: `pgx` (pure Go). DSN `postgres://…`.
- Schema: `logs` **range-partitioned by `ts`** (daily by default), so retention
  is a partition `DROP`.
- Full-text: a generated `tsvector` column with a **GIN** index
  (`websearch_to_tsquery` for `|=`); optional `pg_trgm` GIN for substring/regex.
- Time: partition pruning + tiny `BRIN(ts)` inside partitions.
- Regex: POSIX `~` / `~*`.
- Ingest: `COPY` (pgx `CopyFrom`) for bulk.
- Structured (v0.3): `jsonb` fields + GIN.

`Caps`: FullText `Native`, Regex ✓, Histogram ✓, Structured ✓,
Retention `Partition`, PreferredBatch 2000.

**Best for:** teams already running Postgres, moderate volume, who want their
logs in a database they operate, back up, and can query with plain SQL.

### 8.3 ClickHouse — high volume / long retention

- Driver: `clickhouse-go` (native protocol). DSN `clickhouse://…`.
- Engine: `MergeTree ORDER BY (app, ts)`, `PARTITION BY toYYYYMMDD(ts)`.
- Full-text: `tokenbf_v1` / `ngrambf_v1` **data-skipping indexes** on `message`;
  `hasToken()` / `multiSearchAny()` for contains.
- Regex: `match()` — RE2, vectorized, cheap even over large scans.
- Time: primary key on `ts` → range scans + partition pruning.
- Ingest: large async batches (tens of thousands of rows).
- Retention: native `TTL ts + INTERVAL N DAY` — automatic, `Retain()` no-op.

`Caps`: FullText `Native`, Regex ✓, Histogram ✓, Structured ✓,
Retention `NativeTTL`, PreferredBatch 50000.

**Best for:** high sustained ingest (tens of thousands of lines/sec), long
retention, large fleets. This is the direct answer to SQLite's ceiling.

### 8.4 Community backends (interface-only, not first-party)

Welcome via the interface + conformance suite, maintained out-of-tree initially:
MySQL/MariaDB (`FULLTEXT`), OpenSearch/Elasticsearch (log-native, for teams
already running it), DuckDB (embedded analytical — a plausible future
alternative default). Listing them signals the seam is real without committing
core maintenance to each.

---

## 9. Migrations

Each backend embeds **versioned, forward-only, idempotent** migrations
(`//go:embed` SQL files, applied by a small runner or `golang-migrate`), tracked
in a `schema_migrations` table.

- `kumbu migrate` — apply pending migrations (run automatically on boot unless
  `--no-auto-migrate`).
- `kumbu store info` — print backend, schema version, and declared `Caps()`.

---

## 10. Conformance suite (`store/storetest`)

The linchpin of pluggability. `storetest` exports:

```go
func RunConformance(t *testing.T, open store.OpenFunc)
```

A black-box suite any backend must pass **for the capabilities it advertises**:

- write → read roundtrip; correct ordering (ts desc, id desc tiebreak);
- **keyset pagination**: no duplicates, no gaps across pages, stable under
  concurrent writes;
- **checkpoint resume**: `Since` returns max ts; resume yields no gap/dupe;
- **retention**: deletes strictly older-than, never newer;
- **search**: label `=`/`!=`, label regex (if `Regex`), contains, not-contains,
  regex line (if `Regex`), and combinations;
- **time range**: boundary inclusivity is identical across backends;
- **histogram** (if `Histogram`): bucket counts sum to the unbucketed total;
- **structured** (if `Structured`): field equality/comparison filters;
- **concurrency**: concurrent `WriteBatch` + `Search` produce no torn reads;
- **capability honesty**: any feature absent from `Caps()` returns
  `ErrUnsupported` — not a wrong or partial result.

CI runs it against SQLite in-process, and against Postgres and ClickHouse via
`testcontainers-go`. A new backend is "done" when `RunConformance` is green.

---

## 11. Configuration

```yaml
store:
  driver: sqlite                 # sqlite | postgres | clickhouse | <registered>
  dsn: "/data/kumbu.db"
  options: {}                    # driver-specific tuning
retention: "168h"                # engine-wide; backend chooses the mechanism
```

Examples:

```yaml
# Postgres
store:
  driver: postgres
  dsn: "postgres://kumbu:secret@10.0.0.20:5432/kumbu?sslmode=require"
  options: { partition_interval: "1d" }

# ClickHouse
store:
  driver: clickhouse
  dsn: "clickhouse://kumbu:secret@10.0.0.30:9000/kumbu"
  options: { async_insert: true }
```

Back-compat: a top-level `database: "/data/kumbu.db"` is sugar for
`store: { driver: sqlite, dsn: "/data/kumbu.db" }`.

---

## 12. Build & distribution

- **Default binary / image:** all first-party backends compiled in. `pgx` and
  `clickhouse-go` are pure Go and add only a few MB, so the default keeps the
  simplest UX — pick your DB with one config line, no special build.
- **Minimal build:** exclude what you don't want with build tags, e.g.
  `go build -tags "nopostgres,noclickhouse"` → a lean SQLite-only binary,
  restoring the smallest "one binary, one file" footprint.
- **Third-party backend:** implement `store.Backend`, call `store.Register` in
  your own `main` that imports kumbu as a library (Go has no practical runtime
  plugin story — stated honestly), then gate it on green `RunConformance`.
- **`pkg/store`:** the interface, AST types, and `storetest` are promoted from
  `internal/` to `pkg/` at v1.0 so out-of-tree backends compile against a
  stable, semver'd contract.

---

## 13. Failure & operational semantics

- **Backend unreachable at startup:** fail fast with an actionable error; don't
  silently buffer forever.
- **Backend drops mid-run (remote DB):** the durable path blocks (§6.2 never-drop),
  the engine retries with backoff and surfaces state in `/api/health` +
  `/metrics`; sources hold position via checkpoints, so on reconnect nothing is
  lost **within the source's own buffer window**.
- **Honest trade-off of remote backends:** a prolonged remote-DB outage can
  exceed what Docker retains for a container, so lines emitted during a long
  outage may be unrecoverable. The embedded SQLite backend (local disk) doesn't
  have this exposure. A future optional **local WAL spill buffer** could bound
  it for remote backends; noted, not promised.
- **Atomicity:** a `WriteBatch` is all-or-nothing per backend wherever the
  database allows.

---

## 14. Roadmap alignment

| Version | Storage |
|---------|---------|
| **v0.1** | `Backend` interface + registry + capabilities + `storetest`; **SQLite** as the sole shipped backend (proves the seam with one implementation). |
| **v0.2** | **PostgreSQL** backend (partitioning, `tsvector`/GIN, `COPY`), conformance in CI via testcontainers. |
| **v0.3** | **ClickHouse** backend (skip-indexes, native TTL); structured-field filters implemented across all three. |
| **v1.0** | `pkg/store` promoted + semver'd; a "write your own backend" guide; community-backend template repo. |

Shipping the interface + conformance suite in v0.1 — even with only SQLite — is
what makes the abstraction real rather than aspirational. The second backend
(Postgres) is the proof; the suite is the guarantee.
