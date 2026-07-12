# kumbu — foundation implementation

Clean, dependency-free Go foundations from DESIGN.md/QUERY.md/STORAGE.md:

- `internal/query`  — kq lexer/parser + portable AST + time parsing (QUERY.md)
- `internal/store`  — Backend interface, capabilities, driver registry (STORAGE.md)
- `internal/store/memory` — in-memory Backend that executes the AST (dev/tests/demo)
- `internal/store/storetest` — conformance suite every backend must pass
- `internal/api`    — HTTP/JSON surface over a Backend
- `cmd/kumbu`       — demo server: seeds synthetic logs (incl. a restart) + serves API/UI

Everything here is pure standard library and builds/tests offline:

    go test ./...
    go run ./cmd/kumbu           # http://localhost:8686

Next: sqlite/postgres/clickhouse backends (need external drivers), the Docker
source, and auth (AUTH.md).
