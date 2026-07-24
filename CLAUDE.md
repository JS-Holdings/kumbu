# CLAUDE.md

Guidance for Claude Code (and any AI agent) working in this repository.

## What kumbu is

A persistent, searchable, **continuity-aware** Docker log aggregator. One Go
binary, one embedded store by default. Positioned between Dozzle (ephemeral
viewer) and Loki/ELK (heavy stack): durable + searchable like Loki, operationally
light like Dozzle. The differentiator: **logs follow the application, not the
container id**, so the timeline stays unbroken across restarts, redeploys, and
scaling.

Module path: `github.com/js-holdings/kumbu` · Go 1.25 · pure Go, no CGO.
Dependencies are deliberately few: `modernc.org/sqlite` (default backend) and
`gopkg.in/yaml.v3` (config). Everything else — including the Docker Engine API
client — is standard library.

**The Go module lives in `kumbu-foundation/`, not the repo root.** Run all Go
commands from there. The repo root also holds `kumbu-console.html`, a standalone
static mockup of the console UI — it is the design reference for the aesthetic
below, not served by the app (the served UI is `internal/api/web/index.html`,
embedded via `fs.FS`).

## Read the spec before touching a subsystem

The design is authoritative and lives in docs at the repo root. Read the
relevant one before changing code in that area; keep code and spec in sync
(edit the spec if you change a decision).

- `DESIGN.md`  — architecture, components, data model, the invariants below.
- `STORAGE.md` — the pluggable `Backend` interface, capabilities, conformance.
- `AUTH.md`    — optional auth, users, invitations, the separate metadata store.
- `QUERY.md`   — the `kq` query language, AST, and per-backend compilation.

## Invariants — do not break these

1. **Continuity.** Every line carries a stable `App` key derived from labels →
   compose project/service → swarm → container name (replica index stripped) →
   image. A `{app="x"}` query MUST return lines from *all* of that app's
   container instances. This is asserted in `storetest` (`LabelFilters`).
2. **Never silently drop persisted logs.** The durable path applies backpressure
   (block the source) when the store is slow. Only the live-tail hub may drop,
   per-subscriber, with a counter. Dropping a line meant for the store is a bug.
3. **Keyset pagination only.** `WHERE (ts,id) < (?,?) ORDER BY ts DESC, id DESC
   LIMIT n`. Never `OFFSET`. No `COUNT(*)` on the hot path.
4. **The query AST is backend-agnostic.** `internal/query` imports only the
   stdlib and must never know SQL. Each backend compiles `query.Query` to its own
   dialect (`STORAGE.md` section 7). Don't leak dialect concerns upward.
5. **Capability honesty.** A backend returns `store.ErrUnsupported` for anything
   absent from its `Caps()` — never a wrong or partial result. Every backend must
   pass `storetest.RunConformance` for the capabilities it advertises.
6. **Auth is ON by default** (builtin; first run bootstraps the admin via a
   one-time token or `KUMBU_ADMIN_EMAIL`/`PASSWORD`; opt out with
   `auth: {mode: off}`). Users/sessions/invites live in a separate small
   **metadata store** (SQLite default), never in the pluggable log backend.
7. **Pure Go, no CGO** (`modernc.org/sqlite`, `pgx`, `clickhouse-go` are all
   pure Go). Keep it cross-compilable and static-image friendly.

## Commands

All from `kumbu-foundation/`:

```bash
make test / test-race / test-full / lint / build / docker   # the Makefile is canonical
go test ./...            # unit + conformance
go test -race ./...      # race detector (CI runs this)
go test ./internal/query -run TestParse   # single test
go run ./cmd/kumbu       # REAL mode: local Docker socket → ./kumbu.db on :8686
go run ./cmd/kumbu -config kumbu.yml      # real mode with config
go run ./cmd/kumbu -demo # synthetic in-memory demo (no Docker needed)
gofmt -l .               # must print nothing
go vet ./...
```

New backend? It is "done" only when `storetest.RunConformance(t, open)` is green:

```go
func TestConformance(t *testing.T) {
    storetest.RunConformance(t, func() store.Backend { return sqlite.New(dsn) })
}
```

### Offline / sandbox note

Some environments block Go's module proxies (`proxy.golang.org`, `golang.org/x`,
`modernc.org`, gitlab). Once the module cache is warm (it is on this machine),
everything builds and tests offline. On a cold cache, pure-stdlib packages still
build with `GOFLAGS=-mod=mod GOPROXY=off` — that covers `internal/query`,
`internal/store` (+ `memory`, `storetest`), `internal/identity`, `internal/hub`,
`internal/source` (+ `docker` — the Engine API client is hand-rolled stdlib, no
Docker SDK), `internal/engine`, and `internal/api`. Only `store/sqlite`
(`modernc.org/sqlite`) and `config` (`gopkg.in/yaml.v3`) need the network to
first download. Don't try to "fix" a proxy failure by rewriting imports — it's
an environment limit, not a code bug.

## Layout

```
DESIGN.md  STORAGE.md  AUTH.md      specs (repo root)
kumbu-console.html                  static UI mockup — design reference only
kumbu-foundation/                   the Go module
  cmd/kumbu/             real entrypoint (config→store→sources→engine→api,
                         graceful drain) + -demo mode (synthetic, in-memory)
  internal/
    identity/            stable app-key resolver (the continuity feature) [done]
    level/               ingest-time severity detection (JSON field or
                         keyword → fatal…trace), stamped by the engine     [done]
    query/               kq lexer+parser, portable AST, time parsing   [done]
    store/               Backend interface, Caps, registry, matcher     [done]
      memory/            in-memory Backend (dev/tests/demo)             [done]
      storetest/         conformance suite (RunConformance)            [done]
      sqlite/            default backend: WAL+FTS5+regexp(), keyset     [done]
      postgres/          pgx, daily partitions, tsvector+GIN, COPY;
                         conformance runs against dockerized pg (skips
                         with -short or without docker)                 [done]
      clickhouse/        MergeTree, tokenbf index, match(), client-side
                         ids, lightweight-delete retention; conformance
                         via dockerized clickhouse (skips with -short)   [done]
      backends/          blank-import aggregator                        [done]
    api/                 HTTP/JSON + SSE stream over Backend + Hub      [done]
      web/               the served SPA (index.html, embedded via fs.FS)
    source/              Source + Checkpoints seam                      [done]
      docker/            stdlib Engine API client: events-first, resume,
                         demux; ssh:// via exec'd `docker system
                         dial-stdio` (tcp:// plaintext; TLS pending)     [done]
    engine/              sources → {hub, store}, batching, never-drop
                         backpressure, retention tick                   [done]
    hub/                 live pub/sub, per-subscriber drop counter      [done]
    resources/           live CPU/mem snapshot per instance, aggregated
                         per app/host; never persisted (logs-only store) [done]
    alert/               saved query → webhook: interval windows,
                         threshold, cooldown, example lines in payload   [done]
    config/              YAML load/validate/defaults                    [done]
    meta/                control-plane store (users/invites/sessions/
                         tokens, own sqlite file — never the log store) [done]
    auth/                builtin + forward modes: argon2id, hashed
                         sessions+CSRF, bootstrap, invites, PATs, roles,
                         login lockout, audit log; gates /api + /metrics;
                         oidc still open                                 [done]
```

DESIGN.md section 15 describes the *target* layout (module at repo root,
top-level `web/`); the tree above is what exists today. When the layouts
disagree, trust the tree — and if you restructure toward that layout, update
both this file and any
paths in the specs.

## Conventions

- Terse, purposeful comments; document *why*, not *what*. Match the existing
  package-doc style.
- Small interfaces at the seams (`Source`, `Backend`); optional features via
  capability structs / `ErrUnsupported`, not interface bloat.
- Timestamps: stored as unix nanos; API wire format is unix **millis**.
- Errors wrap with `%w`; sentinel errors like `store.ErrUnsupported` are
  compared with `errors.Is`.
- `internal/` keeps the API surface uncommitted until v1.0, when `Source`,
  `Backend`, the AST, and `storetest` get promoted to `pkg/`.
- Naming: Swahili/meaningful roots (kumbu = *kumbukumbu*, "records/memory").

## Query language quick reference (`kq`, full spec in QUERY.md)

```
{app="shop-api"}                     label selectors: = != =~ !~
{app=~"web.*", stream="stderr"}
{level="error"}                      ingest-detected severity (fatal…trace)
{app="api"} | json | status>=500     structured field filters (| key op value)
{app="shop-api"} |= "timeout"        line filters: |= != |~ !~  (FTS / regex)
{app="nginx"} |~ " 5\d\d "
connection refused                   bare text → full-text search
```

Time range is a **separate** param (like Grafana, not embedded in the language):
`since`/`until` accept `now-2d`, `15m`, `now`, unix millis, or RFC3339/date.
API default order is newest-first; the **UI is terminal-style** — oldest up,
newest at the bottom, following live by default, load-older prepends on top.

## UI aesthetic

Dark "signal instrumentation": bg `#0b0e11`, teal accent `#35c0c9`, stderr in red
with a left rule. Signature element: each container instance gets a
**deterministic hashed color badge** so instances stay visually trackable within
one continuous app stream (click a badge to isolate that container). Terminal
order: newest at the bottom, auto-follow. The embedded UI is a pure client
of the HTTP API — nothing it does is privileged.

## Roadmap (see DESIGN.md section 19)

v0.1 SQLite backend + Docker source + live tail + continuity (harden foundations)
· v0.2 multi-host (ssh/tls) + Postgres + query-editor UX · v0.3 structured logs +
ClickHouse + histogram · v0.4 auth/users/invitations + `/metrics` · v0.5 alerting,
redaction, scoped access · v1.0 API/config frozen, `pkg/` promotion, `journald`
source proving the abstraction.

## When in doubt

Prefer the smallest change that keeps the invariants above. If a task would need
more than a local edit — a new backend, a new source, an auth surface — re-read
the matching spec first, and update it alongside the code.
