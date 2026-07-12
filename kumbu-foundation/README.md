# kumbu — v0.1 implementation

The full v0.1 pipeline from DESIGN.md/QUERY.md/STORAGE.md:

- `internal/identity` — stable app-key resolver (the continuity feature)
- `internal/query`    — kq lexer/parser + portable AST + time parsing (QUERY.md)
- `internal/store`    — Backend interface, capabilities, registry, in-memory matcher (STORAGE.md)
- `internal/store/memory`    — in-memory Backend (dev/tests/demo)
- `internal/store/sqlite`    — default backend: WAL, FTS5 (+LIKE fallback), regexp(), keyset paging, retention
- `internal/store/storetest` — conformance suite every backend must pass
- `internal/source/docker`   — Docker collector: events-first, checkpoint resume, stream demux (stdlib Engine API client)
- `internal/hub`      — live pub/sub; per-subscriber drop counter (the only place a line may drop)
- `internal/engine`   — sources → {hub, store}: batching, never-drop backpressure, retention tick
- `internal/api`      — HTTP/JSON + SSE surface, embedded UI
- `internal/config`   — YAML load/validate/defaults
- `cmd/kumbu`         — real entrypoint + `-demo` mode

Run it:

    go run ./cmd/kumbu               # collect the local Docker socket → ./kumbu.db, UI on :8686
    go run ./cmd/kumbu -config kumbu.yml
    go run ./cmd/kumbu -demo         # synthetic in-memory demo, no Docker needed

    go test -race ./...              # unit + conformance suites

Dependencies: `modernc.org/sqlite`, `gopkg.in/yaml.v3` — everything else stdlib.

Next (v0.2+): multi-host (`ssh://`, `tcp://`+TLS via the Docker SDK), Postgres
backend, query-editor UX; then ClickHouse + structured logs; auth (AUTH.md).
