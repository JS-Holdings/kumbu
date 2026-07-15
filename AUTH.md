# kumbu — Auth & User Management Design

> Authentication is ON by default: logs contain secrets. First run creates the
> admin (one-time bootstrap token or env credentials); invitations add everyone
> else with no new infrastructure. Opt out (`auth: {mode: off}`) for localhost
> or behind a trusted proxy; delegate to your SSO via forward-auth.

Extends `DESIGN.md` §11 (security), §8 (API), §10 (config). Introduces a small
**metadata store** distinct from the pluggable log backend (`STORAGE.md`).

---

## 1. Goals

1. **Invite people simply.** An admin creates an invite link; the invitee sets a
   password (or signs in via SSO) and joins with a preassigned role. No email
   server required — a copyable link is enough.
2. **Zero new dependencies in the simple case.** Built-in auth stores users,
   invites, and sessions in a small local SQLite file. No Redis, no external
   IdP, no SMTP unless you want them.
3. **Fits existing infrastructure.** Teams with SSO delegate to OIDC; teams
   behind Authelia / oauth2-proxy / Cloudflare Access / Tailscale use
   forward-auth. kumbu doesn't reinvent identity for them.
4. **Secure by default, one screen of friction.** First run creates the admin;
   `auth: {mode: off}` restores the zero-auth localhost experience for those
   who want it.
5. **Log-appropriate authorization.** Roles plus optional per-team visibility
   that reuses the query AST — a user's scope is just a selector ANDed into every
   query.

### Non-goals

- Not a general IAM / user directory. kumbu authenticates access to kumbu, not
  your whole org.
- No complex org/group hierarchies or fine-grained per-resource ACLs beyond
  roles + app/host scope.
- No password reset via email flows in the built-in minimum (admins reset; SMTP
  is an optional add-on).

---

## 2. Three modes (layered, pick one)

| Mode | `auth.mode` | Identity source | Use when |
|------|-------------|-----------------|----------|
| **Off** | `off` | none | localhost, or already behind a trusted proxy that handles auth. |
| **Built-in** | `builtin` (default) | kumbu's own users + passwords + invites | the default: accounts and invites with no extra infrastructure. |
| **OIDC** | `oidc` | external IdP (Google, GitHub, Okta, Keycloak, Entra…) | you already have SSO. |
| **Forward** | `forward` | trusted reverse-proxy headers | you already run Authelia / oauth2-proxy / Access / Tailscale. |

`builtin` and `oidc` can be combined (local admin + SSO for everyone else).
`forward` is mutually exclusive — the proxy is the authority.

---

## 3. The metadata store (separate from the log backend)

Log storage is pluggable and may be columnar or remote (`STORAGE.md`) — a poor
home for mutable user rows. So control-plane data lives in its own small store:

- **Contents:** users, invites, sessions, API tokens, audit log, and (later)
  saved queries.
- **Default:** a local SQLite file (`kumbu-meta.db`) — transactional, tiny,
  zero-dependency, independent of `store.driver`.
- **Override:** `auth.metadata_store` may point at Postgres for HA setups, but
  it is never ClickHouse and never the log firehose.

This keeps the log `Backend` pure (ingest + search only) and gives auth ACID
semantics regardless of where logs are kept.

```
  logs      ─▶ pluggable log Backend  (SQLite | Postgres | ClickHouse)   — big, append-only
  users     ─▶ metadata store         (SQLite default, Postgres optional) — small, transactional
  invites   ─┘
  sessions  ─┘
```

---

## 4. Identity primitives

- **Passwords:** Argon2id (memory-hard), per-user random salt, tunable cost;
  optional server-wide pepper from config. Never stored reversibly.
- **Sessions (web UI):** opaque 256-bit token in an `HttpOnly`, `Secure`,
  `SameSite=Lax`, `__Host-`-prefixed cookie. The token is stored **hashed** in
  the metadata store, so sessions are server-side revocable (log out one device,
  or all). TTL configurable; sliding renewal.
- **API tokens / PATs (automation, CLI):** long-lived, named, scoped, revocable.
  Shown once at creation; stored hashed. Sent as `Authorization: Bearer …`.
  Every token carries a role (and optional scope) so a read-only automation key
  can't mutate anything.

The web UI uses cookies; scripts and the future CLI use bearer tokens. Both
resolve to the same principal + role + scope.

---

## 5. First-run bootstrap

No chicken-and-egg. On first start with `auth.mode: builtin`, kumbu creates the
initial admin by, in priority order:

1. `KUMBU_ADMIN_EMAIL` + `KUMBU_ADMIN_PASSWORD` env (ideal for
   compose/automation), or
2. `kumbu admin create` CLI subcommand, or
3. a one-time **bootstrap token** printed to stdout on first boot, which unlocks
   a single "create the first admin" screen and then expires.

After an admin exists, all further accounts come through invitations.

---

## 6. Invitations (the core flow)

```
admin ──create invite──▶ single-use token (hashed), role, optional email pin, expiry
        │
        └─▶ share link  kumbu.example.com/invite/<token>   (copy, or SMTP if configured)
                              │
 invitee ─open link──▶ accept: set password (builtin) or sign in (oidc)
                              │
                              └─▶ account created with the preassigned role + scope; token burned
```

Invite record: `id`, `token_hash`, `email` (optional — pins the invite to one
address), `role`, `scope` (optional), `expires_at`, `created_by`, `used_at`.

Design choices:

- **Link-first, email-optional.** Default is "copy this link"; no SMTP
  dependency. Configure `auth.invites.smtp` to have kumbu email invites directly.
- **Single-use + expiring.** Tokens are one-shot and time-boxed (default 72h);
  revocable before use.
- **Role/scope baked in.** The admin decides the new user's role (and optional
  app/host scope) at invite time, so acceptance can't escalate.
- **OIDC-compatible.** In `oidc` mode an invite pre-authorizes an email/role;
  the user still authenticates through the IdP, and kumbu just attaches the role
  on first SSO login (or auto-provisions per `oidc.default_role`).

Endpoints: `POST /api/invites` (create), `GET /api/invites` (list), `DELETE
/api/invites/:id` (revoke), `POST /api/invites/accept` (public, token-gated).

---

## 7. Users & lifecycle

Admins manage accounts: invite, list, disable/enable, change role/scope, reset
password, and revoke sessions or tokens. States: `invited → active →
disabled → deleted`. Disabling immediately invalidates the user's sessions and
tokens. A user can manage their own profile, password, and personal API tokens.

Endpoints (admin-guarded except self-service): `GET/POST/PATCH/DELETE
/api/users`, `GET /api/auth/me`, `POST /api/auth/password`, `GET/POST/DELETE
/api/tokens`.

---

## 8. Authorization

### 8.1 Roles

Deliberately few, log-appropriate:

| Role | Can |
|------|-----|
| **Admin** | Everything: manage users/invites/tokens, settings, sources, retention, plus all Viewer/Editor rights. |
| **Editor** | Everything Viewer can, plus manage saved queries and (future) alerts. No user management. |
| **Viewer** | Search and read logs, live tail. No mutation. |

### 8.2 Scoped access (optional, multi-team)

A user or token may carry a **scope** — a label constraint expressed in the same
`kq` selector syntax as queries (`QUERY.md`). Example: a Viewer scoped to
`{app=~"team-a/.*"}`.

The engine enforces scope by **ANDing the scope selector into every query's AST**
before it reaches any backend — search, live tail, `apps`, `instances`,
histogram. There is no code path that returns rows outside a principal's scope,
because the constraint is injected at the AST layer that all read paths share.
This reuses the query design rather than bolting on a parallel ACL system.

Unscoped users see everything (subject to role). Scope is additive security, not
the default complexity everyone pays for.

---

## 9. OIDC (delegated identity)

Standard Authorization Code + PKCE flow: `GET /api/auth/oidc/login` →
IdP → `GET /api/auth/oidc/callback` → kumbu creates a session. Users are matched
by email; provisioning is controlled by `oidc.default_role` (or `deny` to
require a prior invite). Optional group→role mapping from an IdP claim
(`oidc.roles_claim`). Local built-in admin can coexist for break-glass access.

---

## 10. Forward-auth / reverse-proxy trust

For teams already terminating auth at a proxy. kumbu reads the authenticated
identity from a header — **but only from trusted proxy IPs**:

```yaml
auth:
  mode: forward
  forward:
    trusted_proxies: ["10.0.0.0/8"]     # REQUIRED; requests from elsewhere are rejected
    user_header: "X-Forwarded-Email"
    role_header: "X-Forwarded-Groups"   # optional → role mapping
```

If the source IP isn't in `trusted_proxies`, the header is ignored and the
request is unauthenticated — this is the guard against header spoofing. Without a
configured allowlist, forward mode refuses to start.

---

## 11. Security model

- **Hashing:** Argon2id for passwords; SHA-256 (or better) for token/session
  storage — only hashes at rest; constant-time comparison.
- **Cookies:** `HttpOnly`, `Secure`, `SameSite=Lax`, `__Host-` prefix. Auth
  refuses to set `Secure` cookies over plain HTTP unless `--dev` — so enabling
  auth effectively requires TLS (direct or via the proxy).
- **CSRF:** state-changing requests under cookie auth require a double-submit
  CSRF token (or an `Authorization` bearer, which is CSRF-immune). Read APIs are
  safe methods.
- **Brute-force:** per-account + per-IP login rate limiting with exponential
  backoff / temporary lockout.
- **Audit log:** logins (success/fail), invites created/accepted/revoked,
  role/scope changes, token and session creation/revocation — written to the
  metadata store, queryable by admins. (kumbu logging its own access is on-brand.)
- **Signing key:** generated and persisted on first run; rotatable.
- **Least privilege:** default role for new/auto-provisioned users is `viewer`.
- **Reminder from `DESIGN.md` §11:** logs contain secrets — never expose an
  unauthenticated instance to the internet; the README says so loudly.

---

## 12. API surface (additions)

| Method | Path | Purpose |
|--------|------|---------|
| POST | `/api/auth/login` | Built-in password login → session cookie. |
| POST | `/api/auth/logout` | Invalidate current session. |
| GET | `/api/auth/me` | Current principal, role, scope. |
| POST | `/api/auth/password` | Change own password. |
| GET | `/api/auth/oidc/login` · `/callback` | OIDC flow. |
| GET/POST/PATCH/DELETE | `/api/users` | User management (admin). |
| GET/POST/DELETE | `/api/invites` | Create/list/revoke invites (admin). |
| POST | `/api/invites/accept` | Accept an invite (public, token-gated). |
| GET/POST/DELETE | `/api/tokens` | Personal API tokens. |
| GET | `/api/audit` | Audit log (admin). |

When `auth.mode != off`, **every** existing endpoint (`/api/logs`, `/api/stream`,
…) requires a valid session or bearer token; unauthenticated requests get 401,
out-of-scope/role requests get 403.

---

## 13. Configuration

```yaml
auth:
  enabled: true
  mode: builtin                 # off | builtin | oidc | forward
  metadata_store:
    driver: sqlite              # sqlite (default) | postgres — never the log backend
    dsn: "/data/kumbu-meta.db"
  session:
    ttl: "168h"
    cookie_secure: true
  invites:
    ttl: "72h"
    smtp: {}                    # optional; omit → copy-link invites
  oidc:                         # when mode: oidc
    issuer: "https://accounts.example.com"
    client_id: "kumbu"
    client_secret: "…"
    default_role: viewer        # or "deny" to require a prior invite
    roles_claim: "groups"       # optional group→role mapping
  forward:                      # when mode: forward
    trusted_proxies: ["10.0.0.0/8"]
    user_header: "X-Forwarded-Email"
```

Bootstrap admin via `KUMBU_ADMIN_EMAIL` / `KUMBU_ADMIN_PASSWORD` or
`kumbu admin create`.

---

## 14. Roadmap / phasing

| Phase | Contents |
|-------|----------|
| **v0.4a** — **shipped** | Metadata store; built-in users, Argon2id passwords, sessions, first-run bootstrap; **invitations (link-based)**; roles (Admin/Editor/Viewer); personal API tokens; all endpoints gated. Invite links use the SPA hash route `/#invite=<token>`. |
| **v0.4b** — **shipped except OIDC** | Forward-auth mode (CIDR-guarded trusted proxies, auto-provisioning, optional groups→role header); audit log (`GET /api/audit` + management UI); login rate-limiting with per-account + per-IP exponential lockout; `/metrics` (gated). OIDC remains open — implement against a real IdP. |
| **v0.5** — **scoped access shipped** | Scoped (per-team) access via injected selector — selectors-only kq on users, ANDed into search/tail/histogram and filtering apps/instances/values/resources; fail-closed on broken scopes. SMTP invites and TOTP remain open. |
| **later** | Group→role mapping refinements; SCIM-style provisioning if demand warrants (kept out of core until then). |

Since v1.1, auth is **on by default** (builtin + first-run bootstrap) — logs
are secrets. Disabling it is the deliberate choice. The simplest form needs
nothing beyond the binary and a small local file. Note: `cookie_secure`
defaults to false so plain-HTTP LAN deployments can log in; set it true behind
TLS to get `__Host-` Secure cookies.
