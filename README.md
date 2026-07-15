# kumbu

[![ci](https://github.com/JS-Holdings/kumbu/actions/workflows/ci.yml/badge.svg)](https://github.com/JS-Holdings/kumbu/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/JS-Holdings/kumbu?color=35c0c9)](https://github.com/JS-Holdings/kumbu/releases)
[![container](https://img.shields.io/badge/ghcr.io-js--holdings%2Fkumbu-35c0c9?logo=docker&logoColor=white)](https://github.com/JS-Holdings/kumbu/pkgs/container/kumbu)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![go](https://img.shields.io/badge/go-1.25%2B%20·%20no%20CGO-00ADD8?logo=go&logoColor=white)](kumbu-foundation/go.mod)

> A persistent, searchable, **continuity-aware** Docker log aggregator.
> One Go binary. One embedded database. No Loki, no Elasticsearch, no agents.

**Website & docs:** https://js-holdings.github.io/kumbu/

`docker logs` is ephemeral and unsearchable across time. The usual answers both
miss: **Dozzle** is a live viewer that keeps nothing; **Loki/ELK** keep
everything but are a heavy stack to run and babysit. kumbu sits in the gap —
durable and searchable like Loki, operationally light like Dozzle.

The wedge nobody else nails: **logs follow the application, not the container
ID.** When a container restarts, redeploys, or scales from `api-1` to `api-7`,
kumbu resolves every instance to one stable app key, so the timeline stays
unbroken and each instance keeps its own color badge inside the stream.
(*kumbu* is from Swahili *kumbukumbu* — records, memory.)

## Where kumbu fits

|  | **Dozzle** | **kumbu** | **Loki / ELK** |
|---|---|---|---|
| Live tail | ✅ | ✅ | ✅ |
| Survives container recreation | ❌ | ✅ | ✅ |
| Full-text search over history | ❌ | ✅ | ✅ |
| One timeline per *application* across restarts/replicas | ❌ | ✅ | manual labels |
| Query language | — | `kq` (LogQL-shaped) | LogQL / KQL |
| Infrastructure to run | none | **none** (one binary + SQLite) | agents + store + tuning |
| Bring-your-own DB at scale | — | Postgres / ClickHouse | — |
| Alerts, auth, scoped teams | ❌ | ✅ | via the platform |

If you run a handful of Compose/Swarm hosts and `docker logs` keeps losing
your history, kumbu is the missing middle.

## Quick start

```bash
# container (recommended). kumbu runs unprivileged (uid 10001); --group-add
# grants it the Docker socket's group — no sudo, no root container.
docker run -d --name kumbu \
  -p 127.0.0.1:8686:8686 \
  -v kumbu-data:/data \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  --group-add $(stat -c '%g' /var/run/docker.sock) \
  ghcr.io/js-holdings/kumbu:latest

# or compose (includes a hardened socket-proxy variant)
docker compose -f kumbu-foundation/deploy/compose.yaml up -d

# or from source (Go 1.25+): local socket → ./kumbu.db, UI on :8686
cd kumbu-foundation && go run ./cmd/kumbu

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
- **Auth (on by default; first run creates the admin)** — built-in users with
  Argon2id, link invitations, roles (admin/editor/viewer), per-user **scoped access**
  (`{app=~"team-a/.*"}` ANDed into every query), API tokens, audit log, login
  lockout; or forward-auth behind Authelia/oauth2-proxy/Tailscale.
- **Ops** — Prometheus `/metrics`, graceful drain, retention windows,
  checkpointed resume with no gaps and no duplicate floods.

## Security — read this

Logs contain secrets, and the Docker socket is root-equivalent. **Auth is on
by default**: the first run prints a one-time bootstrap token to the logs
(`docker logs kumbu`) and the UI walks you through creating the admin — or set
`KUMBU_ADMIN_EMAIL` / `KUMBU_ADMIN_PASSWORD`. Behind TLS, set
`auth: {session: {cookie_secure: true}}`. Only disable auth
(`auth: {mode: off}`) on localhost or behind a trusted authenticating proxy.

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
  mode: builtin         # builtin (default) | off | forward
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

## FAQ

**Why not just Loki?** Loki is excellent at fleet scale — and heavy below it.
kumbu is one process and one file until you outgrow it, then the same binary
speaks Postgres or ClickHouse. Explicit non-goals (no metrics, no tracing, no
multi-tenant SaaS) keep it small and reviewable.

**What does "continuity-aware" actually mean?** Every line is stamped with a
stable app key resolved from compose/swarm labels, container name (replica
index stripped), or image — so `{app="shop/api"}` returns the unbroken
timeline across every restart, redeploy, and replica, with per-instance color
badges so you can still see the churn.

**Does it drop logs under load?** The durable path never drops — a slow store
applies backpressure to ingestion (visible as `kumbu_store_write_retries_total`).
Only live-tail viewers can drop, per subscriber, with a counter.

**How does resume work?** Checkpoints. After a kumbu restart, each container
stream resumes 1ns past the last stored line — no gap, no duplicate flood.

**Is my data locked in?** It's SQLite/Postgres/ClickHouse with a documented
schema, plus NDJSON export from the UI and a plain JSON API.

## Project status

All four design documents are implemented and tested: three storage backends
passing a shared conformance suite against real databases, remote hosts over
ssh, structured-field queries, alerting, and optional auth with scoped access.
OIDC login and a `journald` source are the notable open items. Issues and PRs
welcome — the specs plus [CONTRIBUTING.md](CONTRIBUTING.md) are the map.

## License

[Apache-2.0](LICENSE).
