<p align="center">
  <img src="./readme_asset/banner.png" alt="Project banner" width="100%" />
</p>

<p align="center">
  <strong>The Open Home For You’re Sites | In Open Source We Trust</strong>
</p>

<p align="center">
  <a href="#features">Features</a> ·
  <a href="#architecture">Architecture</a> ·
  <a href="#getting-started">Getting Started</a> ·
  <a href="#documentation">Documentation</a> ·
  <a href="#roadmap">Roadmap</a> ·
  <a href="#contributing">Contributing</a>
</p>

<p align="center">
  <a href="https://github.com/netgoat-xyz/netgoat">
    <img src="https://img.shields.io/github/stars/netgoat-xyz/netgoat?style=flat-square&color=292D32" />
  </a>
  <a href="https://github.com/netgoat-xyz/netgoat/blob/main/LICENSE">
    <img src="https://img.shields.io/github/license/netgoat-xyz/netgoat?style=flat-square&color=292D32" />
  </a>
</p>

The NetGoat agent (`services/netgoat`, module `netgoat.xyz/agent`) is the Go
edge data plane. It terminates TLS (optionally with ACME issuance), verifies
Cloudflare Access assertions, authenticates local users, enforces traffic
policy, proxies to upstream pools, and polls `stream-server` for routes, WAF
rules, users, and runtime settings. When the control plane is unreachable it
keeps serving the last known-good configuration from SQLite and a recovery
snapshot.

## Features

- **Go edge reverse proxy.** Serves HTTP on `:8080` and HTTPS on
  `ssl.port` (default `:8443`), with atomic SNI certificate selection, static
  certificates, per-domain certificates, and optional ACME HTTP-01 issuance.
- **Control-plane synchronization.** When CAS is enabled it fetches
  `agent-config` at startup, polls `/domains` on an interval, reports
  `/waf-stats`, and delivers telemetry to the telemetry server.
- **Offline resilience.** Routes, users, WAF rules, settings, and plugin
  selections are persisted to SQLite with standby failover and a recovery
  snapshot, so the edge keeps serving through control-plane or MongoDB outages.
- **Flexible routing.** Domain, wildcard, regex, and path-prefix routes with
  upstream target pools, round-robin load balancing, HTTP/TCP health checks,
  and safe-method retries.
- **Layered protection.** WAFL/precompiled WAF rules, sandboxed
  JavaScript/TypeScript dynamic rules, honeypot checks, optional GoatAI/Koda
  model detectors, Cloudflare Access JWT verification, and opt-in Cloudflare
  startup reconciliation.
- **Abuse detection.** Bounded, per-client weighted behavioral scoring in a
  sliding window; clients crossing the threshold receive `429` with
  `Retry-After`, repeat offenses double the block duration up to a cap, and
  canonicalized IPv4/IPv6/CIDR allowlist entries are never tracked.
- **Zero-trust proof of work.** Session-level PoW challenges bound to the
  terminating TLS connection, difficulty scaling with load and stack mismatch,
  and Web Bot Auth signature verification against pinned JWKS directories.
- **Traffic controls.** Shared response cache with safe-caching guards,
  per-route cache/bandwidth/access overrides, token-bucket rate limiting,
  request queueing for backpressure, and upload/download shaping.
- **Local authentication and identity.** Cookie sessions backed by bcrypt
  users in SQLite, Basic auth over trusted HTTPS, JSON `401` for API clients,
  and route identity scopes (`owner`, `authenticated`, `public`).
- **Compiled-in middleware.** A plugin catalog selects only middleware built
  into the binary (no download, evaluation, or hot-loading); streamed changes
  are staged until the next restart.
- **Observability.** Structured access logs (JSON when stderr is not a TTY),
  JSON and Prometheus metrics at `/__netgoat/metrics`, token/CIDR-protected
  scrapes, optional debug overlay, and per-domain/per-path error pages.
- **Hardened deployment.** Static Go binary on distroless non-root, read-only
  root filesystem, strict startup validation, and no-store security headers on
  sensitive surfaces.

## Architecture

### Request pipeline

```text
Client
  │  TLS termination (optional ACME) / Cloudflare Access verification
  ▼
Abuse detection middleware (active blocks, suspicious probes, logging, metrics)
  ▼
Local auth + zero-trust challenge
  ▼
Honeypot → rate limit → request queue → dynamic rules → model detectors → WAFL
  ▼
Route resolution → IP access filter → identity scope → developer plugins
  ▼
Cache lookup → bandwidth shaping → forwarding headers → upstream pool
```

The memory-efficient hot path lives in `main.go` and packages under
`internal/`. The server listens on `:8080` in HTTP mode and `cfg.ssl.port`
(default `:8443`) in HTTPS mode.

### Control plane and state

```text
stream-server ──/agent-config (startup)──▶ agent runtime settings
              ◀──/domains (poll)────────── routes, WAF, users, policies
              ◀──/waf-stats (poll)──────── per-rule stats
telemetry-server ◀──telemetry posts──────── (only when telemetry + CAS enabled)

SQLite + config-snapshot.json ◀── atomic snapshot apply ── recovery fallback
```

- **Startup sequence.** Load `config.yml` (missing or invalid logs a warning
  and continues with defaults); validate the abuse-detection allowlist,
  trusted proxies, `auth.cookie_secure`, and metrics access; open SQLite and
  the recovery snapshot; apply local routes and recovered state; build the
  route resolver, WAF/dynamic-rule runtimes, TLS manager, Cloudflare verifier,
  and optional reconciliation; start upstream health checks; fetch
  `agent-config` and start polling when CAS is enabled; load compiled-in plugin
  selections; start HTTP(S) and optional ACME listeners.
- **Atomic reloads.** A changed `/domains` snapshot is applied inside one
  SQLite transaction; the resolver and engines are rebuilt from a read-only
  transaction and swapped in. A failed reload keeps the previous snapshot.
- **Full replacement.** Routes, targets, policies, WAF rules, users,
  user-domain ownership, zero-trust state, agent config (including
  `abuse_detection`), and plugin selections are replaced when their
  `*_configured` flag signals full replacement.
- **Snapshot persistence.** Snapshots are stored at
  `./database/config-snapshot.json`; SQLite defaults to `database.path` (and
  `database.standby_path` for failover).
- **CAS gate.** Stream polling and telemetry delivery only run when
  `cas.enabled: true`; otherwise the agent serves local/static configuration.
- **Telemetry identity.** Agents use `NETGOAT_INSTANCE_ID` or a persisted
  random UUID in `.telemetry-id`. Telemetry is sent only when both
  `telemetry.enabled` and `cas.enabled` are true.

### Routing and upstreams

Routes are keyed by domain, wildcard, regex, or path prefix:

```yaml
routes:
  app.example.com:
    type: domain          # domain | wildcard | regex | path
    targets:
      - url: http://127.0.0.1:3000
        health_check: http   # http (default) or tcp
      - url: http://127.0.0.1:3001
    active: true
    policy:
      cache: { enabled: true, ttl_seconds: 30, max_entries: 500 }
      bandwidth: { enabled: true, bytes_per_second: 1048576, burst_bytes: 2097152, key: ip }
      access: { mode: allowlist, cidrs: ["203.0.113.0/24"], identity: owner }
```

- `path` keys must start with `/`; the longest matching prefix wins after no
  domain route matches.
- `domain` routes match case-insensitively with any trailing dot stripped.
- `wildcard` and `regex` routes are evaluated in order after exact domains; a
  pattern equal to the request host is skipped.
- Streamed routes override local routes with the same key.
- Targets may point anywhere (including loopback); restrict who can reach the
  agent and which routes exist rather than relying on private-IP blocking.
- The balancer picks a healthy target round-robin. Safe methods without a body
  (`GET`, `HEAD`, `OPTIONS`, `TRACE`) retry against healthy alternatives on
  transport failure; requests with bodies are never retried. Upstream failures
  return `502`/`504`.

**Route policy overrides** inherit omitted fields from global settings, and an
explicit `enabled: false` disables a feature per route. Each route gets an
isolated cache namespace and bandwidth buckets.

| Section | Fields | Defaults / bounds |
| --- | --- | --- |
| `cache` | `ttl_seconds` 1–86400, `max_entries` 1–100000, `max_body_bytes` 1024–104857600 | TTL 60, entries 1024, body 1 MiB |
| `bandwidth` | `bytes_per_second` and `burst_bytes` 1024–10737418240, `key` (`ip`/`host`/`route`/`global`) | 1 MiB/s, 1 MiB burst, key `ip` |
| `access` | `mode` `off`/`allowlist`/`blocklist`, `cidrs` up to 64 entries, `identity` `owner`/`authenticated`/`public` | `off`; filters fail closed on invalid client IPs |

The shared cache stores only responses safe for shared caching: `200`
responses without `Set-Cookie` or `Cache-Control: private, no-store`, only for
cacheable requests (for example no `Authorization`, `GET`/`HEAD`). It respects
upstream freshness and falls back to the route TTL. Hits set `X-Cache: HIT`;
cacheable misses set `X-Cache: MISS`.

### Abuse detection

`abuse_detection` is enabled by default when the section or its `enabled` flag
is omitted. Every non-metrics request is scored by resolved client IP in a
sliding window:

```yaml
abuse_detection:
  enabled: true
  window_seconds: 60          # 5–3600
  threshold: 20               # 1–1000
  block_seconds: 300          # 1–86400
  max_block_seconds: 3600     # 1–604800, coerced >= block_seconds
  repeat_offense_seconds: 1800  # 60–604800
  max_tracked_clients: 4096   # 1–1000000
  allowlist: []               # up to 64 exact IPs or CIDR prefixes
```

- Zero or omitted numeric fields fall back to defaults; other values are
  clamped.
- Crossing `threshold` clears the client's accumulated window events and
  starts a block for `block_seconds`. Blocked requests receive
  `429 Too Many Requests` with `Retry-After` (remaining seconds, rounded up)
  and `Cache-Control: no-store`; checking a block does not extend it or add
  score.
- A new offense inside `repeat_offense_seconds` doubles the next block duration
  up to `max_block_seconds` (offense count capped at 30).
- Fixed signal weights: `suspicious_path` 5, `honeypot` 15, `attack` 8,
  `auth_failure` 4, `rate_limit` 6, `forbidden` 2, `not_found` 1,
  `challenge_failure` 3.
- The middleware sits inside Cloudflare Access and outside `ServeMux` path
  cleaning, primes the client IP, and owns access logging and metrics
  accounting for non-metrics requests. Metrics paths are exempt and keep their
  own access controls.
- Allowlist entries are trimmed, masked to their network, IPv4-mapped IPv6
  addresses are unmapped to IPv4 (mapped prefixes shorter than `/96` are
  rejected), IPv6 text is canonicalized, duplicates are collapsed, and at most
  64 entries are kept. Invalid entries fail startup; an invalid live snapshot
  disables the detector until a valid config arrives. State is process-local
  and cleared on restart or traffic-runtime reload.

### TLS, ACME, and challenge

- **Certificate selection** by SNI: exact streamed/local domain certificate →
  one-label wildcard certificate → configured ACME certificate → static pair.
  Reloads are atomic.
- **ACME** uses HTTP-01 on `ssl.acme.http_port` (default `:80`), so wildcard
  certificates are not supported. Account and certificate state live in
  `ssl.acme.cache_dir` (default `./database/acme`), encrypted at rest with
  `NETGOAT_ACME_CACHE_KEY`. `ssl.acme.domains` must be a non-empty explicit
  allowlist and `accept_tos` must be accepted.
- Startup rejects ACME without TLS, mismatched certificate/key pairs, TLS
  without any certificate source, missing ACME terms or cache key, or an ACME
  HTTP port equal to `ssl.port`.
- **Proof of work** applies only to subject clients (authenticated users with
  zero trust enabled that are not yet verified) on HTTPS listeners. Verified
  sessions last `verified_ttl_seconds`. Nonces and sessions are process-local
  and bound to the terminating TLS connection's fresh nonce, so a shared
  `NETGOAT_POW_SECRET` does not make proofs portable across agents.

| Challenge key | Default |
| --- | --- |
| `base_difficulty` | 16 |
| `max_difficulty` | 22 (capped at 30 in the store) |
| `mismatch_bump` | 2 |
| `load_step` | 128 in-flight challenges per +1 difficulty |
| `ttl_seconds` | 90 |
| `verified_ttl_seconds` | 120 |

`web_bot_auth.pinned_directories` accepts exact HTTPS JWKS directory URLs;
signed requests from pinned directories can skip the puzzle when the list is
non-empty.

### Dynamic rules, plugins, and Cloudflare

- **Dynamic rules.** `dynamic_rules.enabled` activates an embedded
  JavaScript/TypeScript runtime. Rules export `evaluate(request)` and return
  `null` or `{ action: "allow" | "block", reason?: string }`; the first
  decision wins and rules run before WAF. The runtime has no filesystem,
  network, process, or Go bindings, runs within configured source/compiled/
  input/result/execution bounds (25 ms default), and fails closed on compile or
  runtime errors. `allow` never bypasses later WAF, route, or proxy checks.
- **Compiled-in plugins.** `plugins.installations[]` can activate only
  middleware compiled into the running binary. Selections must match the
  descriptor's plugin ID, factory ID, version, SHA-256, API version
  (`netgoat.dev/middleware/v1`), and capability set. Bounds: at most 64
  installations, config up to 16 KiB each / 256 KiB total, capabilities limited
  to `request.read`, `route.read`, and `response.write`. Streamed changes are
  staged and take effect on restart. A plugin error or panic fails the request
  closed with `500`.
- **Cloudflare Access.** When enabled, every request must carry a valid
  `Cf-Access-Jwt-Assertion` header or `CF_Authorization` cookie, verified
  against issuer and audience using JWKS from `jwks_url` (derived from the
  issuer when empty) with bounded caching and clock skew. Failures return
  `403`.
- **Cloudflare reconciliation.** A bounded, startup-only run of at most 32
  DNS/tunnel operations. Read-only unless `enabled: true` and `dry_run: false`;
  a missing `dry_run` is treated as `true`. Deletes require `delete: true` and
  an explicit record/tunnel ID. The only token source is
  `CLOUDFLARE_API_TOKEN`.
- **Model detectors.** `anomaly` (GoatAI), `koda_waf`, and `koda_2` are off by
  default. When enabled, the agent starts a local Python helper and sends
  feature CSV from the configured header or query parameter (`X-GoatAI-Features`,
  `X-KodaWaf-Features`, `X-Koda2-Features` by default). Downloads require exact
  configured SHA-256 digests; pickle artifacts are never loaded without one.
  Predictions time out after 5 s; anomalous/attack predictions return `403`.

### Client IP, auth, metrics, and errors

- **Trusted proxies.** `trusted_proxies` defaults to empty (trust no forwarding
  headers). Only socket peers inside those CIDRs may supply `X-Forwarded-For`
  or `Forwarded` chains; chains are parsed right-to-left and malformed or
  conflicting chains are rejected. Before proxying, client-supplied
  `Forwarded`, `X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Real-IP`, and
  `X-NetGoat-CIP` are removed, and `X-NetGoat-CIP` is stamped with the resolved
  client IP.
- **Local auth.** With `auth.enabled: true`, sessions use the `auth_token`
  cookie and `POST /login` / `/logout`; Basic auth is accepted only over
  trusted HTTPS. Passwords are bcrypt hashes in SQLite, populated from the
  stream snapshot or bootstrapped on an empty user table with
  `NETGOAT_BOOTSTRAP_USERNAME` / `NETGOAT_BOOTSTRAP_PASSWORD`. Unauthenticated
  API requests (`Accept: application/json`) get `401`; others redirect to
  `/login`. Public paths are `/`, `/login`, `/logout`, and `/__netgoat/verify`.
- **Metrics.** When enabled, `GET <metrics.path>` returns a JSON snapshot
  (uptime, requests, responses, blocked, abuse blocks, cache hits, proxy
  errors, bytes, latency, status/block-reason counts, recent errors) and
  `GET <metrics.path>.prom` exposes Prometheus text. Access uses
  `NETGOAT_METRICS_TOKEN` / `metrics.token` via constant-time bearer comparison,
  or direct socket peer CIDRs from `metrics.allowed_cidrs` (default loopback);
  `metrics.public: true` bypasses the check. Unauthorized scrapes get `403`;
  responses carry `no-store`, `nosniff`, `DENY`, `no-referrer`, and a strict
  CSP. Proxy errors use fixed, credential-free labels.
- **Logging and errors.** One structured access-log line per non-metrics
  request unless disabled; security events log regardless, and JSON is emitted
  when stderr is not a TTY. `custom_error_page` and `error_pages.domain` /
  `error_pages.path` select `403`/`404`/`500`/`502`/`504` pages (path rules
  use longest-prefix match and override domain/default).
- **Abuse middleware ordering.** Metrics paths are handled before abuse
  detection, access logging, metrics accounting, auth, honeypot, and rate
  limiting. Non-metrics requests blocked by abuse detection are still counted
  once in metrics and access logs.

## Getting Started

### Requirements

- Go 1.27.5 or newer (pure-Go SQLite, no C toolchain required)
- Optional: root Compose stack for stream-server, telemetry-server, frontend,
  MongoDB, DNS, and CAS

### Run locally

```bash
cd services/netgoat
cp .env.example .env       # optional; .env in the working directory is loaded at startup
go run .
```

The shipped `config.yml` has `routes: {}` (no route matches), so requests
return `404 "No route found"` until you add a route or point the agent at a
stream server. Edit `config.yml` or provide `API_STREAM_URL` / `API_STREAM_KEY`
and enable `cas.enabled` to receive routes from the control plane.

Add a local route for a quick smoke test:

```yaml
routes:
  localhost:
    type: domain
    targets:
      - url: http://127.0.0.1:3000
```

### Environment variables

The agent loads a `.env` file from its working directory at startup.

| Variable | Purpose |
| --- | --- |
| `API_STREAM_URL` | Stream server base URL; overrides `api.url` |
| `API_STREAM_KEY`, `API_KEY`, `api.key` | Stream read key (checked in that order) |
| `DiamondKey`, `ZERO_TRUST_KEY` | Secondary stream / zero-trust credential |
| `WAF_STATS_KEY` | Dedicated key for `POST /waf-stats` |
| `TELEMETRY_ENDPOINT`, `telemetry.endpoint` | Telemetry base endpoint |
| `TELEMETRY_INGEST_KEY`, `telemetry.ingest_key` | Telemetry ingest key (`X-Telemetry-Key`) |
| `NETGOAT_INSTANCE_ID` | Stable telemetry identity (trimmed, ≤ 160 bytes, no control characters); blank falls back to the UUID in `.telemetry-id` |
| `NETGOAT_POW_SECRET` | Stable PoW challenge secret (raw or base64 32 bytes); invalid values are fatal; unset generates a process-local secret |
| `NETGOAT_ACME_CACHE_KEY` | Base64-encoded 32-byte AES-256-GCM key for ACME state; required when ACME is enabled |
| `CLOUDFLARE_API_TOKEN` | Cloudflare API token for startup reconciliation (no YAML token field) |
| `NETGOAT_BOOTSTRAP_USERNAME`, `NETGOAT_BOOTSTRAP_PASSWORD` | First-start local admin bootstrap; both required together, password ≥ 12 characters, applied only when the user table is empty |
| `NETGOAT_METRICS_TOKEN` | Bearer token (or `X-NetGoat-Metrics-Token`) for metrics; overrides `metrics.token` |
| `NETGOAT_READ_HEADER_TIMEOUT` | Header read timeout; default 10 s |
| `NETGOAT_READ_TIMEOUT` / `NETGOAT_WRITE_TIMEOUT` | Absolute request/response deadlines; default 0 (disabled so WebSocket, SSE, and large transfers work) |
| `NETGOAT_IDLE_TIMEOUT` | Idle keep-alive timeout; default 90 s |
| `GOMEMLIMIT`, `NO_COLOR` | Go runtime memory limit and console colour control |

`MaxHeaderBytes` on the data-plane listener is 64 KiB.

### Configuration reference

The schema lives in `internal/config/config.go`; the shipped default is
[`config.yml`](config.yml). Omitted booleans keep secure/operational defaults:
`access_log.enabled`, `abuse_detection.enabled`, `health.enabled`, and each
`dynamic_rules.rules[].enabled` default to true.

| Section | Key settings |
| --- | --- |
| `debug_logs`, `debug_overlay` | Verbose logging and bounded HTML debug overlay injection |
| `honeypot` | Built-in honeypot path checks |
| `trusted_proxies` | Socket peers allowed to supply forwarding headers; empty trusts none |
| `auth` | `enabled`, `session_secret`, `cookie_secure` (`auto`/`always`/`never`) |
| `security` | HSTS `max_age_seconds` (default 31536000; `0` disables), `include_subdomains`, `preload`; HTTPS requests only |
| `access_log` | `enabled` (default true); structured JSON when stderr is not a TTY |
| `ssl` | `enabled`, `cert_file`, `key_file`, `port` (`:8443`), `acme` block |
| `dynamic_rules` | `enabled`, `rules[]`, bounds for rules/source/compiled/input/result/execution time |
| `plugins` | `installations[]` compiled-in middleware selections |
| `cloudflare` | `access` JWT verifier and `reconciliation` startup operations |
| `challenge` | PoW difficulty/timing and Web Bot Auth pinned directories |
| `cas` | `enabled` gates stream polling and telemetry delivery |
| `custom_error_page`, `error_pages` | Default static error page and per-domain/per-path overrides |
| `anomaly`, `koda_waf`, `koda_2` | Optional Python-assisted model detectors (off by default) |
| `cache` | Global response cache defaults |
| `rate_limit` | Global token-bucket limiter (enabled by default) |
| `request_queue` | Global concurrency queue (WebSocket/SSE bypass) |
| `bandwidth` | Global upload/download shaping |
| `abuse_detection` | Per-client scoring, temporary blocks, allowlist |
| `metrics` | JSON and Prometheus counters and access control |
| `api` | Stream server URL/key and poll/retry timings |
| `health` | Upstream health-check interval, timeout, and path |
| `telemetry` | Telemetry delivery and interval |
| `database` | SQLite `path`, `standby_path`, `backup_interval_seconds` |
| `routes` | Local routes keyed by domain, pattern, or path prefix |

Key defaults: `api.poll_interval` 5 s (retry backoff capped at
`api.max_retry_interval` 120 s, request timeout 10 s), `health` enabled with
10 s interval / 3 s timeout / path `/`, `telemetry.interval_seconds` 300 s
(Compose 60 s), and `rate_limit` enabled at 1200 requests/minute with burst
200 keyed by `ip`.

### Docker and Compose

The build context must be the repository root so the Dockerfile can copy the
sibling `wafscript` module:

```bash
docker build -f services/netgoat/Dockerfile -t netgoat-agent .
docker run --rm -p 8080:8080 -v "$PWD/deploy/netgoat.config.yml:/app/config.yml:ro" netgoat-agent
```

The production image is a static Go binary (`CGO_ENABLED=0`) on distroless
static Debian 13 non-root, with BusyBox for the healthcheck
(`wget /__netgoat/metrics`), `/app/config.yml`, and `/app/public` copied in. It
exposes `8080` (add `8443` when TLS is enabled) and runs with
`GOMEMLIMIT=192MiB`, `NO_COLOR=1`.

In the root Compose stack the agent depends on `stream-server`,
`telemetry-server`, and `frontend`, mounts `./deploy/netgoat.config.yml` at
`/app/config.yml` read-only and `netgoat_data` at `/app/database`, runs
read-only with a 32 MiB `/tmp` tmpfs and a 192 MiB memory limit, and receives
`API_STREAM_URL`, `API_STREAM_KEY`, `WAF_STATS_KEY`, `TELEMETRY_ENDPOINT`,
`TELEMETRY_INGEST_KEY`, `DiamondKey`, `NETGOAT_INSTANCE_ID`, and
`NETGOAT_POW_SECRET` from the environment.

The Compose config routes `localhost`, `127.0.0.1`, and `frontend.local` to
`http://frontend:3000`, enables metrics at `/__netgoat/metrics`, keeps
`cas.enabled: false` until CAS is turned on, and points telemetry at the
telemetry server. The healthcheck requires metrics to be enabled in the mounted
config; otherwise `/__netgoat/metrics` is proxied instead of answered.

For a multi-agent pool, give each agent a distinct `NETGOAT_INSTANCE_ID`, its
own SQLite volume, and sticky/L4 routing for authenticated or zero-trust
traffic. Shared `NETGOAT_POW_SECRET` only stabilizes HMAC commitments; issued
nonces and verified sessions remain per-process.

### Verification

```bash
go build ./...
go vet ./...
```

Then smoke-test with a local `config.yml` route or bring up the root Compose
stack and verify the agent's `/__netgoat/metrics` health endpoint.

### Failure modes

| Symptom | Cause |
| --- | --- |
| Exits with `Invalid trusted proxy configuration` | `trusted_proxies` contains an invalid IP/CIDR |
| Exits with `Invalid abuse detection allowlist` | Allowlist entry is empty, malformed, zoned, out-of-range, or a mapped prefix shorter than `/96` |
| Requests return `429` with `Retry-After` | Client crossed the abuse threshold or has an active block; check `abuse_blocks` and `block_reasons["abuse"]`, or allowlist scrapers/API clients |
| Log: `Invalid abuse detection configuration; abuse detection disabled` | A live streamed allowlist is invalid; the detector stays disabled until a valid snapshot arrives |
| Exits with a TLS/ACME error | Invalid TLS/ACME combination or missing/invalid `NETGOAT_ACME_CACHE_KEY` |
| Exits with `Invalid NETGOAT_POW_SECRET` | Secret is present but invalid or not decodable base64 |
| All requests return `404 "No route found"` | No active route matches the host/path (shipped config has no routes) |
| Requests return `403 "Forbidden"` | Cloudflare Access failure, WAF/dynamic rule match, IP filter, identity scope, or developer plugin |
| Requests return `401` or redirect to `/login` | `auth.enabled` is true and the request is not authenticated |
| Control-plane changes not visible | `cas.enabled` is false or the stream key is rejected; check logs for poll failures |
| `cas-bootstrap` / telemetry shows nothing | `telemetry.enabled` and `cas.enabled` must both be true |
| Healthcheck fails in Compose | `metrics.enabled` is false in the mounted config, so `/__netgoat/metrics` is proxied instead of answered |

## Documentation

- [NetGoat agent service guide](../../apps/docs/content/docs/services/netgoat.mdx)
- [Request pipeline](../../apps/docs/content/docs/platform/request-pipeline.mdx)
- [Identity and access](../../apps/docs/content/docs/platform/identity-and-access.mdx)
- [Operations](../../apps/docs/content/docs/platform/operations.mdx)
- [Middleware SDK v1](../../apps/docs/content/docs/platform/middleware-sdk.mdx)
- [Developer plugins](../../apps/docs/content/docs/platform/developer-plugins.mdx)
- [Security model](../../apps/docs/content/docs/platform/security-model.mdx)
- [Distributed agents](../../apps/docs/content/docs/deployment/distributed.mdx)
- Local guides: [operations](docs/operations.md), [middleware SDK](docs/middleware-sdk.md), [developer plugins](docs/developer-plugins.md)
- [Environment template](.env.example), [default configuration](config.yml), [Dockerfile](Dockerfile), [contributing](CONTRIBUTING.md), [security](SECURITY.md)

## Roadmap

- Continue expanding WAFL and dynamic-rule capabilities while preserving
  fail-closed behavior and bounded execution.
- Improve operational insight into snapshot freshness, reload outcomes, and
  multi-agent fleet behavior.
- Keep refining abuse-detection policy controls and operator visibility across
  the agent, stream server, and dashboard.
- Evolve the compiled-in middleware SDK and plugin descriptor tooling without
  adding remote code loading.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and the
[Code of Conduct](CODE_OF_CONDUCT.md). Work on a focused branch, keep changes
backward compatible unless explicitly breaking, and run `go build ./...` and
`go vet ./...` before opening a pull request. Never commit `.env` files,
secrets, generated SQLite databases, recovery snapshots, model files, or
telemetry identifiers. Report vulnerabilities privately per
[SECURITY.md](SECURITY.md); do not open a public issue.

The agent is licensed under the [GNU Affero General Public License v3.0](LICENSE).
