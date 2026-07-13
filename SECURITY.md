# Security policy

kumbu handles two sensitive things: **your logs** (which contain secrets) and
**the Docker socket** (which is root-equivalent). Treat both accordingly.

## Deployment guidance

- Never expose an unauthenticated instance to the internet. Bind to
  localhost, use a reverse proxy, or enable `auth.mode: builtin`.
- Mount the Docker socket read-only, or better, use a socket proxy that
  whitelists only `containers`, `events`, `logs` (see `deploy/compose.yaml`).
- Prefer `ssh://` for remote hosts over exposing `tcp://` daemons.
- Enabling auth over plain HTTP is only appropriate on localhost; anything
  else needs TLS at the proxy.

## Reporting a vulnerability

Please report privately via GitHub Security Advisories
(Security → Report a vulnerability) rather than a public issue. Include a
reproduction if you can. You'll get an acknowledgment within a few days, a
fix or mitigation plan before any public disclosure, and credit in the
release notes unless you prefer otherwise.
