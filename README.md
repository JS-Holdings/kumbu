# kumbu

> A persistent, searchable, **continuity-aware** Docker log aggregator.
> One Go binary. One embedded database. No Loki, no Elasticsearch, no agents.

`docker logs` is ephemeral and unsearchable across time. The usual answers both
miss: **Dozzle** is a live viewer that keeps nothing; **Loki/ELK** keep
everything but are a heavy stack to run and babysit. kumbu sits in the gap —
durable and searchable like Loki, operationally light like Dozzle.

The wedge nobody else nails: **logs follow the application, not the container
ID.** When a container restarts, redeploys, or scales from `api-1` to `api-7`,
kumbu resolves every instance to one stable app key, so the timeline stays
unbroken and each instance keeps its own color badge inside the stream.
(*kumbu* is from Swahili *kumbukumbu* — records, memory.)

## Quick start

```bash
# from source (Go 1.25+): collect the local Docker socket → ./kumbu.db, UI on :8686
cd kumbu-foundation && go run ./cmd/kumbu

# container
docker compose -f kumbu-foundation/deploy/compose.yaml up -d

# no Docker handy? synthetic demo data:
go run ./cmd/kumbu -demo
```

Open http://localhost:8686 — your applications are in the sidebar with live
CPU/memory, logs are searchable immediately, and the **live** button follows
new lines over SSE.

## What you get

- **Continuity** — one timeline per application across restarts, redeploys and
  replicas; deterministic per-instance color badges; testcontainers noise
  grouped away.
- **Search** — a LogQL-shaped query language (`kq`) with full-text search,
  regex, ingest-detected severity, and structured-field filters:
  ```
  {app="shop/api"} |= "timeout"
  {app=~"web.*", stream="stderr"} |~ " 5\d\d "
  {level="error"} | json | status>=500 | region="eu"
  ```
  Time range is a first-class control (presets, custom from/to, drag-to-zoom
  histogram), pagination is keyset-only, and every response reports its query
  plan and latency.
- **Live tail** — the same query language over SSE; the durable path never
  drops a line (backpressure by design), only laggy live viewers do.
- **Pluggable storage** — SQLite embedded by default; PostgreSQL and
  ClickHouse when you bring your own database. One config line to switch; a
  shared conformance suite guarantees identical results.
- **Hosts** — collect from remote daemons over `ssh://user@host` (your keys,
  no open ports); add/remove hosts from the dashboard; per-source health and
  live CPU/memory per app and host.
- **Alerts** — saved query + threshold + window → webhook, with example lines
  in the payload.
- **Auth (optional, off by default)** — built-in users with Argon2id, link
  invitations, roles (admin/editor/viewer), per-user **scoped access**
  (`{app=~"team-a/.*"}` ANDed into every query), API tokens, audit log, login
  lockout; or forward-auth behind Authelia/oauth2-proxy/Tailscale.
- **Ops** — Prometheus `/metrics`, graceful drain, retention windows,
  checkpointed resume with no gaps and no duplicate floods.

## Security — read this

Logs contain secrets, and the Docker socket is root-equivalent.
**Never expose an unauthenticated kumbu to the internet.** Bind to localhost,
put a reverse proxy in front, or enable auth:

```yaml
# kumbu.yml
auth:
  mode: builtin        # first run prints a one-time bootstrap token
```

Prefer the [socket-proxy compose variant](kumbu-foundation/deploy/compose.yaml)
so kumbu never touches the raw Docker socket.

## Configuration

Everything works with an empty config. The full surface:

```yaml
listen: ":8686"
store:
  driver: sqlite        # sqlite | postgres | clickhouse
  dsn: "kumbu.db"       # or postgres://… / clickhouse://…
retention: "168h"
hosts:
  - { name: local, address: "" }
  - { name: web-1, address: "ssh://deploy@10.0.0.11" }
auth:
  mode: off             # off | builtin | forward
```

## Design

The architecture is documented before it was built and kept in sync since:
[DESIGN.md](DESIGN.md) (architecture + invariants),
[QUERY.md](QUERY.md) (the `kq` language and per-backend compilation),
[STORAGE.md](STORAGE.md) (the backend contract and conformance suite),
[AUTH.md](AUTH.md) (auth and the metadata store). Start there before touching
a subsystem — the specs are authoritative.

## Development

```bash
cd kumbu-foundation
make test          # unit + in-process conformance
make test-full     # + Postgres/ClickHouse conformance via docker
make lint build
```

A storage backend is "done" only when `storetest.RunConformance` passes
against a real database. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache-2.0](LICENSE).
