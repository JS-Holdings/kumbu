# kumbu — Design

> A persistent, searchable, **continuity-aware** Docker log aggregator.
> One Go binary. One SQLite file. No Loki, no Elasticsearch, no per-host agents.

This document is the authoritative design for building kumbu from scratch as a
maintainable open-source project. The existing prototype is a reference
implementation of roughly the v0.1 scope; where the two differ, **this document
wins** (see [Deltas from the prototype](#14-deltas-from-the-prototype)).

---

## 1. Problem & positioning

`docker logs` is ephemeral and unsearchable across time. The two common answers
each miss:

- **Dozzle** — a live *viewer*. Keeps nothing; loses history on container
  recreation and Docker log rotation.
- **Loki / ELK** — durable and searchable, but a heavy stack to run, tune, and
  babysit. Overkill for a handful of Compose VMs.

kumbu occupies the gap: **durable + searchable like Loki, operationally light
like Dozzle.** The wedge nobody else nails: *logs follow the application, not
the container ID.*

### 1.1 Scope (what kumbu is)

- Collect stdout/stderr from Docker containers across one or more hosts.
- Persist to a single embedded store with a configurable retention window.
- Full-text search over history + instant live tail.
- Group logs by a **stable application identity** that survives restarts,
  recreations, redeploys, and scaling.
- Ship as a single static binary and a small container image, with an embedded
  web UI and an HTTP/SSE API.

### 1.2 Non-goals (what kumbu is deliberately not)

- Not a metrics/tracing/APM system. Logs only.
- Not a Loki-scale platform. SQLite is the default; we do not chase
  hundred-node, 100k-line/sec ingest.
- Not multi-tenant SaaS. Single-operator / single-team tool.
- Not a log *shipper* for someone else's backend. It is the backend.
- No built-in complex RBAC. Auth is a thin layer / reverse-proxy concern.

Clear non-goals are a feature: they keep the project small, reviewable, and
honest about when you should reach for something heavier.

### 1.3 Design principles

1. **Zero-dependency by default.** The default deploy is one binary + one
   SQLite file (or `compose up`) — no external services. Bring-your-own-database
   is opt-in, never required.
2. **Pure Go.** No CGO (`modernc.org/sqlite`, `pgx`, `clickhouse-go` are all
   pure Go) → trivial cross-compile, static images, easy contribution.
3. **Interfaces at the seams.** `Source` and `Backend` are swappable
   abstractions so the project grows (journald; Postgres, ClickHouse) without a
   rewrite. The query AST is the backend-agnostic contract.
4. **Never silently drop persisted logs.** The durable path applies
   backpressure; only the live-tail path may drop under load.
5. **Opinionated defaults, minimal config.** Works with an empty config on the
   local socket.
6. **The UI is a client of the public API.** Nothing the UI does is privileged.

---

## 2. Architecture overview

```
        ┌─────────────┐   ┌─────────────┐   ┌─────────────┐
Docker  │  Source:    │   │  Source:    │   │  Source:    │   (pluggable)
hosts → │  docker A   │   │  docker B   │   │  journald…  │
        └──────┬──────┘   └──────┬──────┘   └──────┬──────┘
               │  LogEvent stream (resolved identity)
               └──────────────┬──────────────┘
                              ▼
                        ┌───────────┐
                        │  Engine   │  fan-out per event
                        └─────┬─────┘
                  publish │           │ enqueue (batched, backpressured)
                          ▼           ▼
                    ┌──────────┐ ┌──────────────────────┐
                    │   Hub    │ │  Store (SQLite/WAL,   │
                    │ (live)   │ │  FTS5, retention)     │
                    └────┬─────┘ └──────────┬───────────┘
                    SSE  │                  │ query
                         └────────┬─────────┘
                                  ▼
                            ┌───────────┐
                            │  HTTP API │──▶ embedded Web UI
                            └───────────┘
```

Data flows one way: **Sources → Engine → {Hub, Store} → API → UI.** The Engine
is the only component that knows about all of them; every other package depends
only on interfaces.

### 2.1 Component responsibilities

| Component | Responsibility | Knows about |
|-----------|----------------|-------------|
| `source`  | Turn an origin (Docker daemon) into a stream of normalized `LogEvent`s; resume from checkpoints; react to start/stop events. | `identity.Resolver`, `Checkpoints` (read) |
| `identity`| Pure function: raw instance metadata → stable `App`/`Service` key. | nothing (stdlib only) |
| `engine`  | Wire sources to sinks; batch events; for each publish to Hub (instant) and hand batches to the Backend (durable); own lifecycle + retention tick. | `Source`, `Backend`, `Hub` |
| `hub`     | In-memory pub/sub for live tail; per-subscriber filter; drop-on-backpressure. | nothing |
| `query`   | `kq` lexer/parser → portable AST; each backend compiles the AST itself. | nothing (stdlib only) |
| `store`   | `Backend` interface + registry + conformance suite; SQLite/Postgres/ClickHouse implementations. | `LogEvent`, `query.Query` |
| `api`     | HTTP + SSE surface over the Backend (history) and Hub (live); exposes backend `Caps`. | `Backend`, `Hub`, `query`, `auth` |
| `auth`    | Optional (v0.4): sessions, users, invitations, tokens, roles/scope; injects scope selector into the query AST. | `meta` store, `query` |
| `meta`    | Small control-plane store (users, invites, sessions, tokens, audit) — SQLite default, independent of the log backend. | — |
| `web`     | Embedded SPA served by `api`; pure client of the API. | HTTP API only |
| `config`  | Parse/validate YAML; defaults. | — |
| `cmd`     | Compose the above; signals; graceful shutdown. | everything |

---

## 3. Domain model

One normalized event type flows through the whole pipeline, regardless of
source.

```go
// LogEvent is a single normalized log line.
type LogEvent struct {
    Time      time.Time // event time, ns precision (from Docker's timestamp)
    Host      string    // logical host/source name from config
    App       string    // STABLE application key (identity.Resolver output)
    Service   string    // sub-component within an app (compose service, optional)
    Instance  string    // concrete instance id (container ID) — churns
    Name      string    // human instance name (container name)
    Stream    Stream    // stdout | stderr
    Message   string    // the line, trailing newline stripped
    Level     string    // normalized severity — detected at ingest (JSON field or keyword), pulled forward from v0.3
    // v0.3+: Fields map[string]any (parsed structured logs)
}

type Stream uint8
const ( StreamStdout Stream = iota; StreamStderr )
```

Derived read models the API/UI consume:

```go
type App struct {
    Key       string
    Hosts     []string
    FirstSeen time.Time
    LastSeen  time.Time
    Instances int   // distinct instance count seen
}

type Instance struct {
    ID        string
    App       string
    Host      string
    Name      string
    Image     string
    FirstSeen time.Time
    LastSeen  time.Time
}
```

**Invariant that defines the product:** two containers that are the same logical
application (a restart, a redeploy, `service-1` vs `service-2`) MUST resolve to
the same `App`. That is what makes the timeline continuous.

---

## 4. Identity resolution (the core feature)

A pure, deterministic function. No I/O, exhaustively unit-testable.

```go
type Meta struct {
    Name   string            // container name
    Image  string            // image ref
    Labels map[string]string
}

type Resolver interface {
    Resolve(m Meta) (app, service string)
}
```

Default resolver, first match wins:

| # | Rule | Example → `app` |
|---|------|-----------------|
| 1 | Explicit label `kumbu.app=<x>` (key configurable) | `kumbu.app=payments` → `payments` |
| 2 | Compose labels `project` + `service` | `shop` + `api` → `shop/api` |
| 3 | Swarm label `com.docker.swarm.service.name` | `stack_web` → `stack_web` |
| 4 | Testcontainers label `org.testcontainers=true` → grouped as `testcontainers` (service = image basename) | `zealous_euler` (postgres:16) → `testcontainers` / `postgres` |
| 5 | Container name, trailing replica index stripped | `shop-api-1`, `shop-api-2` → `shop-api` |
| 6 | Image basename (registry/port/tag/digest stripped) | `reg:5000/team/worker:3.1@sha256:…` → `worker` |

Replica-index stripping matches trailing `-N`, `_N`, `.N`. Name is normalized
(leading `/` removed). Rule 1 is the always-available manual override for
anything the heuristics get wrong.

**Design choice:** identity is resolved **once per instance** (on container
start / inspect), cached, and stamped onto every line — not recomputed per line.
The resolver being pure means a future rule-driven/config-driven resolver
(user-supplied regex → app) is a drop-in replacement.

---

## 5. Sources

```go
type Source interface {
    // Name is the logical host name (from config), stamped onto every event.
    Name() string
    // Run streams events into out until ctx is cancelled. It must resume each
    // instance from the checkpoint given by cp, and self-heal on disconnect.
    Run(ctx context.Context, cp Checkpoints, out chan<- LogEvent) error
}

// Checkpoints is the read side the source needs to resume without gaps/dupes.
type Checkpoints interface {
    Since(host, instance string) (time.Time, bool)
}
```

### 5.1 Docker source

- Connects via the Docker Engine API. Address forms:
  - `""` → local socket / `DOCKER_HOST`
  - `ssh://user@host` → `connhelper` (recommended for remote; no open port)
  - `tcp://host:2376` + TLS block
- **Implementation note:** the client is a minimal hand-rolled Engine API
  client (stdlib HTTP; the endpoints kumbu needs), keeping the build
  dependency-free. `ssh://user@host[:port]` is supported connhelper-style —
  each connection execs `ssh <host> docker system dial-stdio` over the
  operator's own ssh binary/keys (BatchMode), so no port is opened and no TLS
  material is managed. `tcp://` is plaintext; a TLS block remains future work.
- **Runtime host management:** hosts can be added/removed from the dashboard
  (`POST`/`DELETE /api/hosts`); dashboard-added hosts persist in
  `kumbu-hosts.json` beside the working directory, while config-file hosts
  remain owned by `kumbu.yml` (and are not removable via the API).
- On `Run`: `Ping`, subscribe to **events first**, then `ContainerList` — so a
  container starting during startup is never missed.
- Per container: inspect once (TTY? labels? name? image?), resolve identity,
  then `ContainerLogs(Follow, Timestamps, Since=checkpoint)`. Demux
  stdout/stderr via `stdcopy`; split Docker's RFC3339Nano timestamp prefix.
- **Restart semantics:** old instance stream hits EOF; the `start` event yields
  a new instance ID, streamed from scratch — but same `App`, so the UI view is
  continuous. **Aggregator-restart semantics:** running instances resume from
  `Since(host, instance)` (last stored ts + 1ns) → no gap, no duplicate flood.
- On disconnect: cancel all per-instance streamers, reconnect with backoff,
  re-list, resume.

### 5.2 Future sources (design must not preclude)

journald, Podman, plain log files, Kubernetes. Each only needs to emit
normalized `LogEvent`s and honor checkpoints. Nothing downstream changes.

---

## 6. Storage

Storage is **pluggable**: a single `Backend` interface with swappable
implementations selected by config. SQLite is the default (embedded, one file,
zero dependencies); PostgreSQL and ClickHouse let operators bring their own
database. The `query` AST is the portable contract — each backend compiles it to
its own dialect and indexes. Full specification in **`STORAGE.md`**.

```go
type Backend interface {
    Migrate(ctx context.Context) error                    // create/upgrade schema

    // Engine pre-batches (size/interval) and enforces never-drop backpressure;
    // the backend performs the idiomatic bulk insert (tx / COPY / async batch).
    WriteBatch(ctx context.Context, ev []LogEvent) error

    Checkpoint(ctx context.Context, host, instance string, t time.Time) error
    Since(ctx context.Context, host, instance string) (time.Time, bool, error)

    Apps(ctx context.Context) ([]App, error)
    Instances(ctx context.Context, app, host string) ([]Instance, error)
    Search(ctx context.Context, q query.Query) (Result, error)
    Histogram(ctx context.Context, q query.Query, bucket time.Duration) ([]Bucket, error)

    Retain(ctx context.Context, olderThan time.Time) (int64, error)

    Caps() Capabilities // features this backend supports; drives API/UI degradation
    Close() error
}

// Backends self-register (database/sql style) and are chosen by config:
//   store.Register("sqlite", openSQLite)  →  store: { driver: sqlite, dsn: … }
// The engine imports no concrete backend; it calls store.Open(cfg).
```

type Query struct {
    App, Host, Instance string
    Stream   *Stream
    Text     string     // full-text (FTS5) or LIKE fallback
    Since, Until time.Time
    BeforeID int64      // keyset pagination cursor
    Order    Order      // asc | desc
    Limit    int
}
```

### 6.1 Default backend: SQLite

SQLite is one registered backend (the default). PostgreSQL and ClickHouse are
specified in `STORAGE.md` §8; this section is the SQLite implementation.

- Driver: `modernc.org/sqlite` (pure Go). WAL mode, `synchronous=NORMAL`,
  `busy_timeout=10s`, `auto_vacuum=incremental`, a bounded reader pool + a
  single writer.
- Schema: `logs` (ns timestamp, host, app, service, instance, name, stream,
  message), plus lightweight `apps`, `instances`, `checkpoints` upserted in the
  same transaction as the batch.
- **Indexes tuned for the query path** (see `QUERY.md`): composite
  `(app, ts)`, `(host, ts)`, `(instance, ts)`, and `(ts, id)`. The dominant
  access pattern — an app (or everything) over a time window, newest-first — is
  served by a descending index range scan, so "latest N lines" is fast even
  with no time bound and no matter how large the table.
- **FTS5** virtual table mirrored via triggers for search; automatic **`LIKE`
  fallback** if a SQLite build lacks FTS5 (`ftsEnabled` flag set at open).
- **Regex support** via a registered deterministic scalar `regexp(pattern, text)`
  backed by Go's `regexp` (RE2, linear-time → no ReDoS). Applied only after
  label/time/FTS narrowing, so it scans a small candidate set.
- **Keyset pagination**, never `OFFSET`: `WHERE (ts, id) < (?, ?) ORDER BY ts
  DESC, id DESC LIMIT ?` — O(limit) at any depth.
- **Batched writer:** a single goroutine drains a buffered channel, flushing on
  `batch_size` **or** `batch_interval`, all rows + upserts + checkpoints in one
  transaction. Drains fully on shutdown.
- **Retention:** hourly job prunes rows older than `retention`, then
  `optimize` (FTS), `incremental_vacuum`, `wal_checkpoint(TRUNCATE)`.

### 6.2 Backpressure policy (important)

Two paths, two policies:

- **Durable path (engine → `Backend.WriteBatch`):** bounded queue; when full,
  **block the source**. Slow disk (or a slow remote DB) must slow ingest, never
  lose persisted lines. A dropped log is a silent data-loss bug; we refuse it by
  design.
- **Live path (Hub):** bounded per-subscriber buffer; when full, **drop for
  that subscriber** and increment a counter. A laggy browser must not stall
  ingestion or other viewers. Live tail is best-effort by nature.

This split is the single most important correctness decision in the system.

### 6.3 Choosing a backend

SQLite (WAL) comfortably covers a handful of hosts and tens of services and
needs no external services. When you outgrow it — sustained
multi-thousand-line/sec ingest, hundreds of GB of retention, or a wish to keep
logs in a database you already operate — switch the `store.driver`:
`postgres` (partitioned, `tsvector`/GIN) for a relational DB you run, or
`clickhouse` (skip-indexes, native TTL) for high volume and long retention. Same
binary, same query language, one config line. The full comparison, capabilities,
and per-backend query compilation are in `STORAGE.md`.

---

### 5.3 Live resource snapshots (context, not metrics)

The Docker source also polls `/containers/{id}/stats` (~5s) into an in-memory
`resources` store; the API exposes the latest CPU%/memory aggregated **per
application and per host** (`/api/resources`), shown in the UI next to the
logs. Samples age out after 30s and are **never persisted** — this is ambient
context for debugging, deliberately short of the "not a metrics/APM system"
non-goal (section 1.2). Time-series metrics remain out of scope.

---

## 7. Live tail (Hub)

```go
type Hub interface {
    Publish(LogEvent)
    Subscribe(f Filter) (<-chan LogEvent, func()) // channel + cancel
}
type Filter struct{ App, Host, Instance string; Stream *Stream; Text string }
```

In-memory only. No persistence, no ordering guarantees beyond arrival. Filtered
at publish time; drop-on-full per §6.2. Decoupled from the Store so either can
be tested in isolation.

---

## 8. HTTP / SSE API

The API **is** the public contract (alongside config). Semver applies to it.

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/health` | `{ok, fts, version, sources[]}` |
| GET | `/api/hosts` | Configured sources + connection state. |
| GET | `/api/apps` | Applications, most-recent-first, with liveness. |
| GET | `/api/instances?app=&host=` | Instances behind an app. |
| GET | `/api/logs?query=&since=&until=&before=&order=&limit=` | Search. `query` = a kumbu-query string (`QUERY.md`); discrete params (`app`, `host`, `stream`, `q`) remain as sugar that compile to the same AST. `since`/`until` accept relative (`15m`, `now-1h`) or absolute (RFC3339 / unix millis); `before` = keyset cursor. Response carries `stats` (rows, ms, fts). |
| GET | `/api/stream?query=` | Live tail (SSE), same query language, selectors + line filters applied in-memory. |
| GET | `/api/query/validate?query=` | Parse only → `{ok, ast}` or `{ok:false, error, pos}` for live editor validation. |
| GET | `/api/query/labels` | Selectable labels for autocomplete. |
| GET | `/api/query/values?label=&q=` | Distinct values for a label (prefix-filtered) for autocomplete. |
| GET | `/api/logs/histogram?query=&since=&until=&buckets=` | Volume-over-time buckets for the UI time-brush (shipped early, in v0.1). |
| GET | `/api/resources` | Live CPU/mem snapshot aggregated per app and per host (section 5.3). |
| GET | `/metrics` | Prometheus (v0.4). |
| POST | `/api/auth/login` · `/logout` · GET `/api/auth/me` | Session auth (v0.4, `AUTH.md`). |
| GET/POST/PATCH/DELETE | `/api/users` · `/api/invites` · `/api/tokens` | Users, invitations, API tokens (v0.4, `AUTH.md`). |
| GET | `/` | Embedded UI. |

The query language, its compilation to SQL, and the fast-path plan are specified
in **`QUERY.md`**. Authentication, user management, and invitations are specified
in **`AUTH.md`**; when auth is enabled every endpoint above requires a valid
session or bearer token (401 if missing, 403 if out of role/scope).

Conventions: timestamps on the wire are **unix millis**; keyset pagination via
`before`; SSE sends 15s keepalive comments and sets `X-Accel-Buffering: no`.
JSON only. Versioned error shape `{error, detail}`.

---

## 9. Web UI

- Embedded via `//go:embed` from a dedicated `web` package exposing an
  `fs.FS`; the binary is self-contained (no external fonts/CDN/telemetry).
- Vanilla JS SPA (no build step for v0.1 → contributor-friendly): sidebar
  (hosts, app filter, live app list), search + stream toggle + instance select,
  virtualized log viewport, SSE live append with auto-scroll, keyset "load
  older" pagination.
- **Signature detail:** each instance ID gets a deterministic color + name
  badge, so within one continuous app stream you can still watch instances
  rotate across deploys.
- A future richer UI (framework + build) may live behind the same API; the API
  must never assume a specific UI.

---

## 10. Configuration

YAML, with env override for container-friendliness. Empty config = collect
local socket.

```yaml
listen: ":8686"
store:
  driver: sqlite            # sqlite | postgres | clickhouse
  dsn: "/data/kumbu.db"     # driver-specific (path, or postgres://…, clickhouse://…)
  options: {}               # driver-specific tuning
retention: "168h"          # Go duration; backend picks the mechanism
batch_size: 500
batch_interval: "500ms"
identity_label: "kumbu.app"
hosts:
  - { name: "local", address: "" }
  - { name: "web-1", address: "ssh://deploy@10.0.0.11" }
  - { name: "db-1",  address: "tcp://10.0.0.12:2376", tls: { ca: …, cert: …, key: … } }
auth:                        # optional; omitted/off = no auth (localhost/proxy). See AUTH.md
  mode: builtin             # off | builtin | oidc | forward
  metadata_store: { driver: sqlite, dsn: "/data/kumbu-meta.db" }  # NOT the log backend
  invites: { ttl: "72h" }   # copy-link invites; add smtp: {…} to email them
```

A top-level `database: "/data/kumbu.db"` is accepted as sugar for
`store: { driver: sqlite, dsn: … }`. Backend selection and per-driver options
are specified in `STORAGE.md` §11.

Config keys are part of the compatibility surface; additions are minor, renames
are breaking. Validate on load; fail fast with actionable messages.

---

## 11. Security model

Logs contain secrets; the Docker socket is root-equivalent. Treat both as
sensitive.

- **Socket exposure:** document mounting it read-only and recommend
  `docker-socket-proxy` to whitelist only `containers`, `events`, `logs`.
  Prefer `ssh://` over exposing `tcp://`.
- **Auth is optional and off by default:** bind to localhost or sit behind a
  reverse proxy for the simple case. When you need accounts, `AUTH.md` specs
  layered modes — built-in users + **invitations** (v0.4, no new infra), OIDC, or
  forward-auth — plus a separate metadata store for users/sessions (never the log
  backend). Roles (Admin/Editor/Viewer) and optional per-team scope. README must
  be loud about not exposing an unauthenticated instance to the internet.
- **TLS** for `tcp://` daemons; keys mounted read-only.
- **Redaction (v0.5):** optional regex masking on ingest for common secret
  shapes.
- **SECURITY.md** with a private disclosure path.

Threat model is documented in `docs/security.md`, not left implicit.

---

## 12. Observability of kumbu itself

- `/api/health`: liveness + FTS availability + per-source connection state.
- `/metrics` (v0.4): ingest rate, dropped-live counter, store queue depth, db
  size on disk, query latency histogram, active SSE clients, per-source
  connected/reconnecting gauge. These make the backpressure behaviour visible.
- Structured internal logging with a `--log-level` flag.

---

## 13. Performance budget

Design targets (single modest node, to be verified by benchmarks, not asserted):

- Sustained ingest on the order of several thousand lines/sec without dropping
  persisted lines (block-and-slow rather than drop).
- Sub-second FTS search over tens of millions of rows.
- Bounded memory: fixed batch buffers + fixed per-subscriber live buffers; no
  unbounded in-memory backlog.
- Live-tail added latency in low milliseconds (Hub is off the write path).

`make bench` runs the store/search benchmarks; a small load generator lives in
`hack/loadgen`.

---

## 14. Deltas from the prototype

The prototype works but conflates a few things. This design fixes:

1. **Store no longer owns the Hub.** The Engine fans each event to both. Store
   and Hub are independently testable; neither imports the other.
2. **Docker-specific collector → generic `Source` interface.** Docker becomes
   `source/docker`; journald/others slot in later with zero downstream change.
3. **Durable path must not drop.** Prototype drops on a full store queue; the
   design mandates backpressure on the durable path, drop only on live.
4. **Repo layout** moves to `cmd/` + sub-packaged `source/*`, `store/*`, and a
   dedicated `web` embed package (§15).
5. **`/metrics` and health-with-source-state** are first-class, so backpressure
   and reconnection are observable.

---

## 15. Repository layout

```
kumbu/
├── cmd/kumbu/main.go            # compose + signals + graceful shutdown
├── internal/
│   ├── engine/                  # sources -> {hub, store} wiring
│   ├── source/
│   │   ├── source.go            # Source, LogEvent, Meta, Checkpoints
│   │   └── docker/              # Docker Engine API implementation
│   ├── identity/                # Resolver (pure) + tests
│   ├── query/                   # kq: lexer, parser, portable AST (QUERY.md)
│   ├── store/
│   │   ├── store.go             # Backend interface, registry, Caps, AST types
│   │   ├── sqlite/              # default: modernc + FTS5 + regexp fn
│   │   ├── postgres/           # pgx + partitions + tsvector/GIN (v0.2)
│   │   ├── clickhouse/         # native + skip-index + TTL (v0.3)
│   │   ├── backends/           # blank-import aggregator (build-tag gated)
│   │   └── storetest/          # RunConformance(t, openFn) — every backend must pass
│   ├── hub/                     # live pub/sub
│   ├── auth/                    # (v0.4) sessions, users, invites, tokens, roles/scope — AUTH.md
│   ├── meta/                    # (v0.4) control-plane store (SQLite default): users, invites, sessions, audit
│   ├── api/                     # HTTP + SSE handlers
│   └── config/                  # YAML load + validate + defaults
├── pkg/store/                   # (v1.0) promoted Backend + AST + storetest for 3rd-party backends
├── web/                         # embedded SPA (own package, exports fs.FS)
├── deploy/                      # compose, systemd unit, socket-proxy example
├── docs/                        # architecture, deployment, api, security
├── hack/                        # loadgen, dev scripts
├── .github/                     # workflows, issue/PR templates
├── DESIGN.md  QUERY.md  STORAGE.md  AUTH.md  ARCHITECTURE.md  README.md
├── LICENSE  CONTRIBUTING.md  CODE_OF_CONDUCT.md  SECURITY.md  CHANGELOG.md
├── Makefile  Dockerfile  .goreleaser.yaml  .golangci.yml  go.mod
```

`internal/` keeps the API surface uncommitted while the project stabilizes.
Extension points (`Source`, `Store`) may be promoted to `pkg/` at v1.0 once
their signatures are settled and we're ready to support third-party
implementations under semver.

---

## 16. Testing strategy

| Layer | Approach |
|-------|----------|
| `identity` | Table-driven unit tests; the continuity invariant (replicas → same key) is an explicit test. Already green. |
| `config` | Fixture parsing, defaults, duration parsing, validation errors. |
| `store` | `storetest.RunConformance(t, openFn)` — one black-box suite every backend must pass for its declared `Caps` (roundtrip, keyset paging, checkpoint resume, retention, all search ops, histogram sums, concurrency, capability honesty). Run in-process for SQLite; via `testcontainers-go` for Postgres/ClickHouse. Plus `EXPLAIN`-plan assertions per backend. |
| `query` | Table-driven parser tests (kq → AST) and per-backend compiler golden tests (AST → dialect SQL). |
| `hub` | Fan-out, filtering, drop-on-full counter. |
| `source/docker` | Integration via `testcontainers-go`/`dockertest`: start a real container, assert events, restart it, assert same `app`. Behind `-short` skip / build tag. |
| `api` | `httptest` against a fake `Backend`/`Hub`; golden JSON; `Caps`-driven degradation. |
| e2e | `compose up` smoke: health + a produced line becomes searchable. |

CI runs `go test -race -cover`. Coverage is reported, not gated to a vanity
number.

---

## 17. Build, CI/CD, release

- **Build:** `CGO_ENABLED=0 go build` (pure Go). `Makefile` targets:
  `build run test lint bench docker tidy`.
- **CI (`.github/workflows/ci.yml`, on PR):** gofmt check, `go vet`,
  `golangci-lint`, `go test -race`, cross-build matrix (linux amd64/arm64).
- **Release (`release.yml`, on tag `v*`):** GoReleaser → multi-arch static
  binaries + checksums + multi-arch image to `ghcr.io/js-holdings/kumbu`,
  changelog from Conventional Commits.
- **Deps:** Dependabot/Renovate; CodeQL on a schedule.
- **Reproducibility:** `-trimpath -ldflags="-s -w"`, version/commit stamped via
  ldflags into `/api/health`.

---

## 18. Open-source governance

- **License:** Apache-2.0 (permissive + explicit patent grant; friendly to the
  companies who'll deploy an infra tool). MIT is the fallback if simplicity is
  preferred — decide before first tag.
- **DCO** sign-off (`Signed-off-by`) rather than a CLA — lighter for
  contributors, sufficient provenance.
- **Conventional Commits** → automated changelog + semver.
- **Contributor Covenant** CoC; `CONTRIBUTING.md` with build/test/lint steps and
  the architecture map; `SECURITY.md` with private disclosure.
- **Issue/PR templates**, a `good first issue` lane (UI polish, new
  `identity` rules, docs, a `journald` source), and an ADR log in
  `docs/adr/` for decisions like §6.2.
- **Versioning:** SemVer. `0.x` = HTTP API and config may change with notice; Go
  internals carry no compatibility promise until `pkg/` promotion at 1.0.

---

## 19. Roadmap

| Version | Theme | Contents |
|---------|-------|----------|
| **v0.1** | MVP (harden the prototype into this design) | Local Docker source, live tail, continuity, embedded UI, retention, single binary + image. **Storage:** `Backend` interface + registry + `Caps` + `storetest`, with **SQLite** as the sole shipped backend. Query core: label selectors `{…}`, line filters (`|=`/`!=`/`|~`/`!~`), time range (relative+absolute), keyset paging, query stats. |
| **v0.2** | Multi-host, Postgres & query UX | `ssh://` and `tcp://`+TLS sources, reconnect/backoff hardening, per-source health. **Storage: PostgreSQL backend** (partitions, `tsvector`/GIN, `COPY`) + conformance in CI. Query editor: autocomplete (`/api/query/labels`,`/values`), live validation, time-range picker with presets. |
| **v0.3** | Structured logs, ClickHouse & histogram | JSON line detection → `level`/`fields`; field filters (`\| level="error"`, `\| json`, `field>value`); volume histogram + time-brush; colorized levels. **Storage: ClickHouse backend** (skip-indexes, native TTL); structured filters across all backends. |
| **v0.4** | Access & ops | **Auth & user management (`AUTH.md`):** metadata store; built-in users, sessions, first-run bootstrap, **invitations (link-based)**, roles (Admin/Editor/Viewer), API tokens — then OIDC, forward-auth, and audit log. Plus `/metrics`, `--log-level`. |
| **v0.5** | Alerting & hygiene | Saved searches → webhook/notify, ingest-time regex redaction, scoped (per-team) access via injected selector, optional SMTP invites + TOTP 2FA. |
| **v1.0** | Stability | API/config frozen under semver; `Source`/`Backend`/`query` + `storetest` promoted to `pkg/` with a "write your own backend/source" guide; docs complete, benchmarked; `journald` source proving the source abstraction. |

Each milestone is a GitHub milestone; anything not on it is explicitly deferred,
keeping scope disciplined.

---

## 20. First implementation slice

To go from zero to a credible v0.1 in reviewable steps:

1. `identity` package + tests (the invariant). *(done in prototype)*
2. `query`: lexer, parser, AST — with table-driven tests. Pure, no deps; the
   portable contract every backend consumes.
3. `store`: the `Backend` interface + registry + `Caps` + **`storetest`
   conformance suite**, then the **SQLite** backend (schema, FTS+fallback,
   `regexp` fn, keyset `Search`, retention, checkpoints) passing it. This is the
   load-bearing work; build it first and second-to-none.
4. `source/docker`: local socket only; events-then-list; resume; demux.
5. `hub` + `engine`: batching + fan-out with the §6.2 backpressure split
   (engine owns batching; backend gets `WriteBatch`).
6. `api` + `web`: history + SSE + the embedded console; expose `Caps`.
7. `cmd/kumbu` + `config`: wiring, signals, graceful drain.
8. Repo hygiene: LICENSE, CI, GoReleaser, README, CONTRIBUTING — before the
   first public tag, not after.

Ship v0.1 as `ghcr.io/js-holdings/kumbu:0.1.0` + a one-command `compose up`, and
the project is real.
