# Public exposure with auth: user keys, usage logging, authenticated UI

**Status:** proposed
**Scope:** Olla (this repository). Downstream consumers (kunguru-users) integrate via the HTTP API described here.
**Related:** `docs/spec/new-backend.md` (file-level implementation reference style).

---

## 1. Context

Olla is deployed in two roles that are more similar than different:

| role | providers | consumers |
|---|---|---|
| **edge** (`llm.kunguru.net`, `llm.ironbeard.com`) | cloud (`kimi`) + a downstream Olla | many tenant accounts, per-user accounting |
| **pool** (`raven.ferrus.net`) | local vLLM / llama.cpp endpoints | one edge key today; the operator and future external users |

Both need the same four capabilities:

1. a many-to-many mapping between consumers, models and endpoints;
2. key authentication in both directions (inbound client keys, outbound provider credentials);
3. usage accounting per consumer;
4. aliases and fallbacks.

Olla already has (1) and (2-outbound) and (4-partial). This spec adds (2-inbound) and (3), and makes the
whole thing safe to expose on the public internet — for both the **API paths** and the **operator UI**.

The design constraint that shapes everything: **HTTPS plus a bearer key is the only boundary.** No VPN, no
reverse-proxy IP filtering, and no network allowlist doing real work. The edge instance is reached from the
internet, and the pool instance is reached from the edge instance over the public internet with nothing but
TLS and a key.

---

## 2. Goals and non-goals

### Goals

- A **users/keys config file**: named consumers, hash-only secrets, per-key model/provider allowlists,
  concurrency caps and quotas.
- **Usage logging to JSONL**, one file per UTC day, with built-in **rotation** and **daily summaries**
  written to a second JSONL file.
- **Password authentication and a landing page for the embedded operator UI** (`/internal/ui/`), plus a
  gate that covers the rest of `/internal/*`.
- A **Usage page** in the dashboard, groupable and sortable by user and by provider.
- **Guardrails** that make unsafe public configurations fail fast, and a `--security-report` command that
  prints the effective exposure posture.
- Everything stays **read-only** in the UI. No mutating admin actions.

### Non-goals (deliberate, and enforced by §12)

- Multi-user operator accounts, roles, password reset, 2FA, audit trail of admin actions.
- Key management from the UI. Keys and service tokens are managed by file and CLI.
- Cost accounting. Usage records tokens; pricing is a consumer concern.
- Model-level fallback chains (`local → cloud on 429`). Olla's failover remains connection-level only.
- Persistence beyond files. No database.

---

## 3. Decisions

| decision | choice | rationale |
|---|---|---|
| API key storage | random 32-byte token, **sha256 hex** in `keys.yaml` | keys are high-entropy; a fast hash is correct and cheap per request |
| operator password storage | **PBKDF2-SHA256**, `pbkdf2-sha256$iters$salt$hash` | low-entropy secret needs a slow KDF; `crypto/pbkdf2` is stdlib on Go 1.24, so no new dependency |
| session | HMAC-SHA256-signed cookie, absolute TTL | stateless, no store, no dependency |
| usage store | append-only JSONL, one file per UTC day | requested; no dependency; trivially tailed and imported |
| rotation | day boundary checked per write; retention sweep | no logrotate dependency; survives an idle process across midnight |
| summarisation | scan the finished day file at rotation and at startup; idempotent marker | no long-lived in-memory state, crash-safe, re-runnable |
| machine auth | **service tokens** with scopes (`metrics`, `usage`) | lets Prometheus and the edge consumer authenticate without a human session |
| rate limiting | per-IP for **unauthenticated** requests, per-**key** for authenticated ones | behind a gateway every tenant shares one IP; per-IP limits would throttle the fleet |
| routing headers | `proxy.routing_headers: off` by default in public deployments | `X-Olla-Endpoint`/`-Routing-*` leak fleet topology |
| internal API gate | session **or** service token for all of `/internal/*` except health and login | closes the existing `dashboard.gate_internal_api` gap for real |
| public exposure marker | `allowed_cidrs: ["0.0.0.0/0", "::/0"]` plus the public hostname in `allowed_hosts`, written explicitly | the access policy's non-empty requirement is kept unchanged; the explicit line is the "I am exposing this" marker and auth is the boundary (see §4 and README) |

---

## 4. Exposure model

```
https://olla.example.net/              → nginx (TLS, HSTS, server_tokens off)
https://olla.example.net/olla/...      → 127.0.0.1:40114   inference   — API key
https://olla.example.net/internal/ui/  → 127.0.0.1:40114   dashboard   — session
https://olla.example.net/internal/...  → 127.0.0.1:40114   internals   — session or service token
```

- Olla binds loopback; nginx terminates TLS. There is **no** `/internal/` block at nginx. The UI is
  expected to be reachable by the public and to defend itself.
- `dashboard.access_policy` keeps its current shape: `allowed_cidrs` must be **non-empty** whenever the
  dashboard is enabled (`AccessPolicyConfig.Validate`), and a request whose `Host` is a non-IP hostname must
  appear in `allowed_hosts`. A public deployment therefore writes the two allow-everything entries and its
  public hostname explicitly:

  ```yaml
  dashboard:
    access_policy:
      allowed_cidrs: ["0.0.0.0/0", "::/0"]
      allowed_hosts: ["olla.example.net"]
  ```

  Those CIDRs are an "I am exposing this" marker, **not** a control — every request matches them, so the
  session gate (or the API key on `/olla/*`) is the boundary. Narrowing them is only meaningful for a
  listener that is not publicly reachable (loopback, VPN, firewalled host), where the network check does
  real work. The same block is documented in `README.md` under "Setup for this fork".
- The current vhosts use `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`, which lets a
  client prepend a spoofed address. Every public vhost must **overwrite**:
  `proxy_set_header X-Forwarded-For $remote_addr;`. Any control that reads a client IP depends on this.

---

## 5. Threat model

### 5.1 Operator UI and `/internal/*`

The UI is **read-only** — verified: every `/internal/*` route is `GET`, the SPA issues only `GET` requests
(`lib/stores/poll-store.svelte.ts` is the single fetch site), and the would-be model-management routes
answer `501`. There is no mutating admin API anywhere in the binary.

| asset | exposure if unauthenticated | control |
|---|---|---|
| fleet inventory (endpoint names, health, models) | `/internal/status*` | session / `usage` service token |
| translator, sticky-session, process internals | `/internal/stats/*`, `/internal/process` | session |
| Prometheus series (endpoint + model names) | `/internal/metrics` | `metrics` service token (session accepted) |
| per-user usage (key names, token counts) | `/internal/stats/usage` (new) | session / `usage` service token |
| build/version | `/version` | session |
| operator password hash, session secret, keys file | disk | 0600 files, never logged |

The only public paths are `/internal/health` (trimmed to `{"status":"healthy"}`) and the login form.

### 5.2 Public inference API

| threat | control |
|---|---|
| key guessing | 256-bit keys, constant-time compare, uniform 401 |
| key leakage via URLs/logs | reject `?api_key=`; log key *name*, never the token; keys file 0600 |
| unauthenticated flood | reject before reading the body; per-IP limit applies to unauthenticated requests only |
| capacity theft with a leaked key | per-key quotas (requests/min, tokens/day), model/provider allowlist, concurrency cap |
| stream hoarding | per-key in-flight cap, global cap → 429; explicit `response_timeout`/`read_timeout` |
| topology disclosure | `X-Olla-*` routing headers off by default; strip `Server` from upstream responses |
| catalog enumeration | `/olla/models`, `/olla/proxy/v1/models`, provider and translator routes all require a key |
| XFF spoofing | nginx overwrites `X-Forwarded-For`; the app trusts it only from `trusted_proxy_cidrs` |
| slowloris / oversized bodies | existing `read_header_timeout`, `max_body_size`; lower the body cap for public deployments |

Residual risk, stated plainly: a shared bearer key means anyone who obtains it has the fleet's capacity,
bounded only by quotas and allowlists. mTLS on the edge→pool hop is the one upgrade that changes that
threat model (a leaked key is useless without the client cert). It is documented in §11 as an optional
phase-4 hardening, not part of the baseline.

---

## 6. Design

### 6.1 Configuration surface

New top-level `auth:` and `usage:` blocks; `dashboard.auth:` under the existing dashboard block.
Defaults live in `internal/config/config.go`; types in `internal/config/types.go`; commented examples in
`config/config.yaml`.

```yaml
auth:
  enabled: false
  keys_file: ""                 # e.g. /etc/olla/keys.yaml
  service_tokens_file: ""       # e.g. /etc/olla/service-tokens.yaml
  realm: "olla"

usage:
  enabled: true
  dir: "./usage"                # created 0700
  instance: "olla"              # stamped on every record
  retention_days: 14            # raw day files; summaries are kept forever
  flush_interval: 5s
  summarize_on_start: true

proxy:
  routing_headers: "off"        # off | debug — X-Olla-* observability headers

dashboard:
  enabled: true
  auth:
    enabled: false
    password_hash: ""           # pbkdf2-sha256$600000$<b64salt>$<b64hash>
    session_secret: ""          # >= 32 bytes; or session_secret_file
    session_secret_file: ""
    session_ttl: 12h
    secure_cookie: true
    login_rate_limit: 5         # attempts/min/IP
```

### 6.2 Keys file

`keys.yaml`, mode 0600. Only hashes are stored; a lost token is re-minted, not recovered.

```yaml
users:
  - name: kunguru-gateway
    key_sha256: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
    disabled: false
    allowed_models: ["*"]           # or ["default-model", "kimi/k3"]
    allowed_providers: ["*"]        # endpoint names or types
    max_concurrent: 16
    requests_per_minute: 600
    tokens_per_day: 50000000
    note: "edge instance (drongo)"
```

Rotation: keep two active entries per principal (`kunguru-1`, `kunguru-2`), roll one, disable the other.
Reload is mtime-based, so revocation takes effect on the next request without a restart.

### 6.3 Service tokens file

`service-tokens.yaml`, mode 0600, for machine consumers of `/internal/*`:

```yaml
tokens:
  - name: prometheus
    token_sha256: …
    scopes: [metrics]
  - name: kunguru-users
    token_sha256: …
    scopes: [usage]
```

Scopes are enforced per route: a `metrics` token cannot read usage, a `usage` token cannot read status.

### 6.4 Auth package

New `internal/adapter/auth/`:

| file | contents |
|---|---|
| `keys.go` | `KeySet` load/reload (mtime+size), `Lookup(token) (Identity, bool)`, sha256 + `subtle.ConstantTimeCompare`, allowlist matching (`*` and exact) |
| `services.go` | same for service tokens, with scope checks |
| `password.go` | `HashPassword`, `Verify` using `crypto/pbkdf2.Key(sha256.New, …)`, 600k iterations, 16-byte salt, 32-byte key; parse/format the `pbkdf2-sha256$…` string |
| `session.go` | `Issue(sub, ttl)` / `Verify(v)`: `b64(payload)|exp|hmac-sha256(secret)`, constant-time, expiry |
| `identity.go` | `Identity{Name, AllowedModels, AllowedProviders, MaxConcurrent, RPM, TokensPerDay}` and the context key |

`Identity` is what the middleware puts into `r.Context()`; usage attribution and quota enforcement both
read it from there.

### 6.5 API auth middleware and per-key limits

New `internal/app/middleware/auth.go`:

- `APIKeyAuth(keys, ...)` wraps the `/olla/` subtree: token from `Authorization: Bearer` or `x-api-key`;
  uniform `401 {"error":{"message":"invalid api key","type":"invalid_request_error"}}`; rejects before the
  body is read.
- Per-key token bucket (requests/min), per-key semaphore (in-flight), and a global semaphore. 429 with a
  clear error and `Retry-After`.
- Token-per-day quota: checked against the in-memory daily counter maintained by the usage recorder
  (§6.6). After a restart the counter is re-derived from the current day's file; a small overrun during
  that window is acceptable and documented.
- Model allowlist: enforced in `handler_proxy.go` after `pr.model` is known (the body is already parsed by
  the model-rewrite path), returning `403`. Provider allowlist: checked after endpoint selection.
- Unauthenticated per-IP rate limiting stays on the unauthenticated path only.
- Wiring: a single place in `internal/app/services/http.go`, wrapping `root` after CORS, so new `/olla/`
  routes are covered by default.

Identity plumbing: `proxyRequest` gains `keyName string`; `initializeProxyRequest` copies it from the
request context. This is the only change needed in the request object.

### 6.6 Usage recorder

New `internal/adapter/usage/`:

**`recorder.go`**

```go
type Record struct {
    TS           time.Time
    Instance     string
    Key          string   // key name, never the token
    Model        string
    Endpoint     string
    EndpointType string
    Status       int
    Stream       bool
    PromptTokens, CompletionTokens, TotalTokens int
    DurationMS   int64
    RequestID    string
}
type Recorder interface { Record(Record); Flush() error; Close() error }
```

- `jsonlRecorder`: mutex + buffered writer. On each `Record`, compare `now.UTC().Format("2006-01-02")`
  with the open file's day. On change: flush, close, `SummarizeDay(oldDay)`, open
  `usage-YYYY-MM-DD.jsonl` (0600, `O_APPEND|O_CREATE`), sweep retention.
- Flush on `flush_interval` and on shutdown (wire into the existing graceful-shutdown path).
- A no-op recorder when `usage.enabled: false`, so call sites never branch.
- In-memory daily per-key counters (used by quotas) live here too.

**`summary.go`**

- `SummarizeDay(day)`: skip when `.summarized/<day>` exists; otherwise scan the raw day file (tolerating a
  torn last line), aggregate by `(key, provider, provider_type, model)`, append to `usage-summary.jsonl`,
  then create the marker atomically.
- Summary line:

```json
{"day":"2026-11-10","instance":"kunguru","key":"nat-3ebd43","provider":"typhon-8003",
 "provider_type":"vllm","model":"default-model","requests":42,"errors":2,
 "prompt_tokens":812345,"completion_tokens":9123,"total_tokens":821468,
 "duration_ms_sum":1234567}
```

- `CatchUp()`: summarise every raw file without a marker (except today). Runs at startup when
  `usage.summarize_on_start` is set, so downtime across midnight cannot lose a summary.
- `Sweep(retentionDays)`: delete raw files older than N days; never delete summaries.

**Wire-in**

- `handler_proxy.go` → `logRequestResult(pr, err)`: the single post-request point, reached on both success
  and error. Build a `Record` from `pr.keyName`, `pr.model`, `pr.stats.EndpointName`, endpoint type,
  `pr.upstreamStatus`, `pr.isStreaming`, `pr.stats.ProviderMetrics` (nil → zeros), duration and
  `pr.stats.RequestID`.
- `internal/adapter/proxy/core/model_rewrite.go`: when the body has `"stream": true`, set
  `stream_options.include_usage = true`. **This is load-bearing.** vLLM and llama.cpp emit no `usage`
  chunk for streams unless asked, and without it every streamed request records zero tokens.
- Token counts need no new parsing: the profile-driven extractor already maps `$.usage.prompt_tokens`,
  `$.usage.completion_tokens` and `$.usage.total_tokens` into `stats.ProviderMetrics` for the vLLM,
  llama.cpp and openai-compatible profiles.

### 6.7 Usage query API

New `internal/app/handlers/handler_usage.go`:

```
GET /internal/stats/usage?from=2026-10-01&to=2026-11-10&group_by=key|provider&sort=total_tokens&dir=desc&limit=200
```

Reads `usage-summary.jsonl` for completed days plus today's raw file (so the page is live), aggregates in
memory (bounded by days × keys), and returns:

```json
{"range":{"from":"…","to":"…"},"group_by":"key",
 "rows":[{"name":"nat-3ebd43","requests":255,"errors":0,
          "prompt_tokens":21582020,"completion_tokens":355221,"total_tokens":21937241,
          "duration_ms_sum":9876543,
          "daily":[{"day":"2026-11-04","total_tokens":1234}]}],
 "totals":{…},"generated_at":"…"}
```

Gated by session or `usage` service token.

### 6.8 Dashboard authentication, landing page, and the internal gate

New `internal/app/handlers/dashboard/auth/` (or a subpackage of the existing dashboard package):

- **Login page** at `/internal/ui/login`, server-rendered with `html/template` and inline CSS — no SPA
  dependency, so it works even when the dashboard bundle was never built. Shows product name, version and
  a single password field. `next` is validated to start with `/internal/ui` (no open redirect).
- **POST /internal/ui/login**: per-IP rate limit before the KDF (600k PBKDF2 iterations are themselves a
  CPU DoS), a semaphore bounding concurrent verifications, `Origin`/`Referer` same-host check, uniform
  error text, and a dummy KDF on every attempt so a wrong password and a disabled auth config are
  indistinguishable by timing. On success: fresh session cookie and a 302 to `next`.
- **POST /internal/ui/logout**: same-origin check, clear cookie, 302 to login.
- **Session cookie**: HMAC-SHA256 over `sub|iat|exp|v`; `HttpOnly; SameSite=Strict; Path=/`; `Secure` when
  configured (`__Host-` prefix then, plain name otherwise for local dev); `Cache-Control: no-store` on all
  authenticated responses.
- **Gate**: the existing network `AccessMiddleware` remains outermost. Inside it, a session/service-token
  gate wraps the SPA subtree and, when `dashboard.auth.enabled`, `/internal/status*`, `/internal/stats/*`,
  `/internal/process` and `/version`. Exemptions: `/internal/health`, `/internal/ui/login`, and the
  login page's own assets (the login page is self-contained, so there are none). Unauthenticated HTML
  requests get a 302 to login; unauthenticated API requests (`/internal/status*`, `/internal/stats/*`, or
  `Accept: application/json`) get a 401 JSON body so the SPA can distinguish "logged out" from "error".
- **`gate_internal_api`** becomes real: the field now turns on gating for the rest of `/internal/*`
  instead of warning that it is inert.

The dashboard already sets a CSP (`frame-ancestors 'none'`, `script-src 'self'`), `X-Frame-Options: DENY`,
`X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer` in `dashboard/embed.go`. The CSP gains
`form-action 'self'` for the login form; `Cache-Control: no-store` is added for authenticated HTML.

### 6.9 Dashboard: Usage page

| file | change |
|---|---|
| `web/dashboard/src/lib/stores/navigation.svelte.ts` | `SECTIONS` gains `'usage'` |
| `web/dashboard/src/layout/NavTabs.svelte` | `LABELS.usage = 'Usage'` |
| `web/dashboard/src/App.svelte` | import and branch for `UsagePanel` |
| `web/dashboard/src/panels/UsagePanel.svelte` (new) | the page |
| `web/dashboard/src/lib/usage.ts` (new) | grouping, sorting, share%, formatting (pure, unit-tested) |
| `web/dashboard/src/lib/types.ts` | `UsageRow`, `UsageResponse` |
| `web/dashboard/src/layout/Header.svelte` | "Sign out" (POST `/internal/ui/logout`) |

Panel behaviour: range picker (24h / 7d / 30d / custom), **group by User | Provider** toggle, table reusing
`SortableTable.svelte` (Name, Requests, Prompt, Completion, Total, Avg latency, Errors, Share via
`PctBar`, daily sparkline via `SparkStrip`), click-to-sort on every numeric column, default
`total_tokens desc`, totals row, empty state, and a 401 handler that links to the login page.

### 6.10 CLI helpers

The binary is flag-based (`main.go`); no subcommand framework is introduced.

| flag | behaviour |
|---|---|
| `--hash-password` | read a password from stdin, print a `password_hash` line for config |
| `--hash-key` | read a token from stdin, print its `key_sha256` hex |
| `--generate-key` | print a fresh token and its hash line |
| `--usage-summarize [--day YYYY-MM-DD]` | run `SummarizeDay` / `CatchUp` manually (cron backfill on hosts without the consumer app) |
| `--usage-report --from --to --group-by key\|provider` | print the usage table as text/CSV — the reporting path for a pool instance with no UI access |
| `--security-report` | print the effective exposure posture (§7) and exit |

---

## 7. Guardrails

`ValidateSecurity()` runs from the existing config validation and `--validate-config`, and returns
**errors** (startup refuses) for:

1. `server.host` not loopback **and** `auth.enabled == false` — the proxy would be an open capacity endpoint.
2. `dashboard.enabled` **and** `dashboard.auth.enabled == false` **and** no network allowlist — unreachable in
   practice, because `AccessPolicyConfig.Validate` already refuses an empty `allowed_cidrs`; kept as defence
   in depth so a future relaxation of that rule cannot quietly open the dashboard.
3. `dashboard.auth.enabled` **and** `secure_cookie == false` **and** the bind is not loopback.
4. `dashboard.auth.enabled` **and** (`password_hash` empty or `session_secret` < 32 bytes).
5. keys or service-token files not 0600, or containing a value that is not 64 hex characters.
6. `usage.enabled` **and** the usage directory is not creatable/writable.
7. **Unbounded public key**: public bind and a key with `allowed_models: ["*"]`, `allowed_providers: ["*"]`
   and no quota. Generous numbers satisfy it; omission does not.

`--security-report` and the startup summary print: bind address, proxy auth on/off, dashboard auth on/off,
effective allowlist, which paths are public, cookie flags, metrics gating, `routing_headers`, per-key
posture (models, providers, concurrency, quota, disabled), and whether usage logging is on (no usage means
no audit trail).

---

## 8. Implementation reference

### New files

| File | Purpose |
|---|---|
| `internal/adapter/auth/keys.go` | key file load/reload/lookup |
| `internal/adapter/auth/services.go` | service token load/reload/scope check |
| `internal/adapter/auth/password.go` | PBKDF2 hash/verify |
| `internal/adapter/auth/session.go` | HMAC session cookie |
| `internal/adapter/auth/identity.go` | `Identity` + context key |
| `internal/app/middleware/auth.go` | `/olla/` API-key middleware, per-key limits |
| `internal/adapter/usage/recorder.go` | JSONL recorder, rotation, counters |
| `internal/adapter/usage/summary.go` | day summarisation, catch-up, retention |
| `internal/app/handlers/handler_usage.go` | usage query API |
| `internal/app/handlers/dashboard/auth/*.go` | login page, login/logout handlers, session gate |
| `web/dashboard/src/panels/UsagePanel.svelte` | usage page |
| `web/dashboard/src/lib/usage.ts` | grouping/sorting helpers |
| `internal/security/validate.go` (or a `ValidateSecurity` in `internal/config`) | guardrails |
| `internal/security/report.go` | `--security-report` |

### Modified files

| File | Change |
|---|---|
| `internal/config/types.go`, `internal/config/config.go` | new `auth`, `usage`, `proxy.routing_headers`, `dashboard.auth` config; validation |
| `config/config.yaml` | commented defaults for the new blocks |
| `internal/app/services/http.go` | wire API-key auth on `/olla/`, session/service-token gate on `/internal/*` |
| `internal/app/handlers/handler_proxy.go` | `proxyRequest.keyName`; model allowlist check; usage `Record` in `logRequestResult` |
| `internal/adapter/proxy/core/model_rewrite.go` | inject `stream_options.include_usage` for streaming bodies |
| `internal/app/handlers/handler_status.go`, `handler_metrics.go`, `handler_health.go` | gate and trim |
| `internal/app/handlers/dashboard/access.go`, `embed.go` | session gate wiring; `no-store`; CSP `form-action` |
| `internal/app/handlers/handler_proxy.go` (headers) | `routing_headers: off` strips `X-Olla-*`; strip upstream `Server` |
| `main.go` | new flags |
| `web/dashboard/src/lib/stores/navigation.svelte.ts`, `layout/NavTabs.svelte`, `App.svelte`, `lib/types.ts`, `layout/Header.svelte` | usage tab, sign out |

---

## 9. Test plan

### Auth and keys

- Load/reload/disabled/malformed keys file; allowlist matching; constant-time compare.
- Uniform 401 for unknown key, disabled key, malformed header — same body, no measurable timing difference.
- Key rejected when supplied as a query parameter.
- 401 returned before the request body is read (assert with a reader that would fail if consumed).

### Per-key limits

- Concurrency cap → 429; requests/min → 429 with `Retry-After`; token quota → 429/403 with a clear error.
- **Per-IP limit does not fire for an authenticated gateway key** (regression guard against fleet throttling).

### Usage

- Rotation across a fake clock (two days → two files + one summary).
- Torn last line tolerated; summary idempotent (run twice → identical output); catch-up after downtime;
  retention sweep deletes raw but never summary files.
- Concurrent `Record` under `-race`.
- Streamed request records tokens (mock backend that emits a `usage` chunk only when
  `stream_options.include_usage` is set).

### Dashboard auth

- Login flow: 302 → cookie → SPA 200; wrong password → uniform error; rate limit fires before the KDF;
  open-redirect rejection; cookie flags; session fixation (fresh cookie each login); tampered/expired MAC;
  secret rotation invalidates sessions; `Origin` check rejects cross-site POST.

### Coverage and headers

- **`TestEveryRouteRequiresAuth`**: walk `routeRegistry.GetRoutes()`; every route must 401/302 without a
  credential except the explicit allowlist (`/internal/health`, `/internal/ui/login`). This is the guard
  that stops a future endpoint from landing unauthenticated.
- `X-Olla-*` routing headers absent when `routing_headers: off`.
- CSP present on HTML; `no-store` on authenticated responses; health body is `{"status":"healthy"}` only.
- Service token scopes enforced in both directions.

### SPA

- `usage.ts` grouping/sorting/share% unit tests; `svelte-check`; one panel render test against a fixture.

---

## 10. Operations and rollout

### nginx (every public vhost)

- TLS only; HTTP → 301; HSTS; `server_tokens off`.
- `proxy_set_header X-Forwarded-For $remote_addr;` (overwrite, not append).
- `proxy_http_version 1.1; proxy_buffering off; proxy_request_buffering off;` long read timeouts for streams.
- No `/internal/` block — the app defends it.

### Key and password lifecycle

- Generate with `--generate-key` / `--hash-password`; install files 0600 root.
- Rotate by adding a second active entry, switching the consumer, then disabling the old one.
- Revocation is immediate (mtime reload).
- Store the edge→pool key in the consumer's own store (for kunguru-users: its SQLite), never in this repo.

### Pre-exposure checklist

1. `--security-report` reviewed and pasted into the deployment notes.
2. Config carries the explicit exposure marker: `allowed_cidrs: ["0.0.0.0/0", "::/0"]` and the public
   hostname in `allowed_hosts`; confirm `Host` is forwarded unchanged by nginx.
3. `curl -i` every `/internal/*` route without credentials → 302/401, no data.
4. `curl -i` every `/olla/*` route without a key → 401, no catalog.
5. Login: wrong password ×N → rate limited; correct password → cookie with `Secure`, `HttpOnly`,
   `SameSite=Strict`; sign-out invalidates.
6. `openssl s_client` → TLS version and HSTS header.
7. Spoofed `X-Forwarded-For` does not change the client IP in the logs.
8. Usage files appear with 0600 in a 0700 directory; summary appears after the day rolls (or after
   `--usage-summarize`).

---

## 11. Phasing

1. **Usage recorder** — recorder, rotation, summaries, retention, `--usage-summarize`,
   `--usage-report`. No auth changes; observable and safe to ship first, and it supplies the counter that
   quotas need.
2. **Auth and limits** — keys file, service tokens, `/olla/` middleware, per-key rate/concurrency/quota,
   `routing_headers` toggle.
3. **Internal gate and dashboard auth** — login page, session, gate, `/internal/*` protection,
   `gate_internal_api` made real.
4. **Usage API and page** — handler, SPA panel, sign-out.
5. **Guardrails, tests, docs** — `ValidateSecurity`, `--security-report`, route-auth test, configuration
   docs (`docs/content/configuration/auth.md`, `usage.md`), exposure runbook.
6. **Optional hardening** — mTLS on the edge→pool hop (`ssl_verify_client` at the pool's nginx, client
   cert on the edge), documented as the one-step upgrade if a key leaks or external users get keys.

Each phase is PR-sized and independently upstreamable: nothing in this spec is specific to one deployment.

---

## 12. Invariants

- The operator UI stays **read-only**. The first mutating admin action requires a new security review:
  CSRF tokens, audit trail, per-action confirmation, and a stricter password policy.
- Keys and service tokens are managed by file and CLI, never by the UI.
- No database. State is config files, the keys file, the usage directory, and in-memory registries.
- `/internal/health` is the only unauthenticated internal endpoint, and its body carries nothing but status.
- Every `/olla/*` route requires a key; the route-auth test enforces this for future routes.

---

## 13. Open questions

1. **`/internal/metrics` default.** Exempt (keeps existing scrapes working, leaks endpoint names) versus
   service-token-only (secure by default, breaks unscoped scrapers). The spec assumes service-token-only
   when `auth.enabled`, with a migration note.
2. **mTLS now or later.** The spec keeps HTTPS + key as the baseline and documents mTLS as phase 6.
   Deciding to do it up front changes the edge→pool configuration and certificate management.

---

## 14. Audit outcomes

An independent security audit was run against this branch under the stated
deployment assumption (public internet, HTTPS + API key + dashboard password as
the only protections). Its findings and their disposition:

| # | finding | disposition |
|---|---|---|
| F1 | the Anthropic translator routes skipped the model allowlist | **fixed**: `authorizeModel` is called on the translation path |
| F2 | a body over 1 MiB with a duplicate top-level `model` authorised one model and ran another; an undeterminable model was allowed | **fixed**: the large-body scan is last-wins (matching backends), and a restricted key is refused when its model cannot be determined |
| F3 | the `__Host-` cookie was set with `Path=/internal`, which browsers discard — `secure_cookie: true` could not log in | **fixed**: the cookie path is `/` in that mode |
| F4 | every guardrail keyed off the bind address, which is loopback in the intended deployment, so they never fired | **fixed**: exposure is derived from `server.public`, a non-loopback bind, or the `0.0.0.0/0` marker; `Validate` and `--security-report` refuse an unprotected public instance |
| F5 | `/internal/metrics` was world-readable when no service tokens were configured | **fixed**: metrics require a metrics-scoped token (or session) by default, with `allow_unauthenticated_metrics` as an explicit opt-out |
| F6 | `allowed_providers` was documented and never enforced | **fixed**: endpoints are filtered by the key's provider allowlist at dispatch |
| F7 | the login rate limiter was one global bucket behind nginx (operator lockout) | **fixed**: `trust_proxy_headers` keys it on the real client; the docs require nginx to overwrite `X-Forwarded-For` |
| F8 | a client could send `include_usage: false` and evade `tokens_per_day` | **fixed**: the flag is forced on |
| F9 | `stream_options` was injected into Anthropic passthrough bodies | **fixed**: injection is limited to OpenAI chat/completions paths |
| F10 | an inline `session_secret` lets a local user forge a session | **mitigated**: docs recommend `session_secret_file`; a loose mode on that file is a startup error |
| F11 | a failed keys-file reload kept revoked keys valid silently | **fixed**: reload errors are logged |
| F12 | model catalogue listings ignored `allowed_models` | **fixed**: listings are filtered by the key's allowlist |
| F13 | `GET /internal/ui/logout` signed the operator out | **fixed**: non-POST answers 405 |
| F14 | the upstream `Server` header reached the client | **fixed**: stripped |
| F15 | the `status` service-token scope did nothing | **fixed**: it grants `/internal/status*` and `/internal/stats/*` |
| F16 | the route-auth test was predicate-only and passed for unknown surfaces | **strengthened**: any route outside `/olla/*`, `/internal/*` or `/version` now fails |
| F17 | no file-permission checks | **mitigated**: secret file 0600 enforced, keys/tokens warned, usage dir refuses group/other-writable and day files are opened `O_NOFOLLOW` |
| F18 | no size bound; `retention_days: 0` silently kept everything | **mitigated**: startup warning, and the sweep also runs hourly rather than only on rotation |
| F19 | the query-string credential guard covered three names | **fixed**: broadened to the common spellings |
| F20 | the SSE fallback could parse a non-SSE error body as usage | **fixed**: the buffer must start with `data:`/`event:` |
| F21 | allowlist matching was case-sensitive while the inspector lowercases | **fixed**: matching is case-insensitive |

Deferred, and still open: `proxy.routing_headers` (the `X-Olla-*` topology headers
are always emitted), a live-stack route-auth test, and the optional mTLS hardening
for the edge→pool hop.
