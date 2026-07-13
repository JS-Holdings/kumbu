# Contributing to kumbu

Thanks for helping. The short version: read the spec, keep the invariants,
prove it with tests.

## Ground rules

1. **The specs are authoritative.** `DESIGN.md`, `QUERY.md`, `STORAGE.md`,
   `AUTH.md` at the repo root. If your change alters a design decision, change
   the spec in the same PR.
2. **Invariants** (DESIGN.md, enforced by tests — don't break them):
   continuity of app identity; never drop a durable log line; keyset
   pagination only; the query AST stays backend-agnostic; capability honesty
   (`ErrUnsupported`, never a wrong result); auth data never lives in the log
   backend; pure Go, no CGO.
3. **New storage backend?** It is done only when
   `storetest.RunConformance(t, open)` is green against a real database —
   see `internal/store/postgres/postgres_test.go` for the dockerized pattern.
4. **New source?** Emit normalized `LogEvent`s, honor `Checkpoints` (resume
   with no gap and no duplicate flood), self-heal on disconnect.

## Workflow

```bash
cd kumbu-foundation
make lint          # gofmt + vet, must be clean
make test-race     # the CI gate
make test-full     # backend conformance (needs docker)
```

- Go module lives in `kumbu-foundation/`; run all Go commands there.
- The web UI is one dependency-free vanilla-JS file
  (`internal/api/web/index.html`) — no build step, on purpose.
- Commit messages: lowercase, package-prefixed, e.g.
  `sqlite: fix keyset cursor on equal timestamps`.
- Sign off your commits (DCO): `git commit -s`.

## Good first issues

New `identity` resolver rules, UI polish, docs, additional `level` detection
formats, a `journald` source (the v1.0 proof of the source abstraction).

## Security issues

Do not open a public issue — see [SECURITY.md](SECURITY.md).
