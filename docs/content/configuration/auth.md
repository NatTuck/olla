# API Keys

Olla can require a bearer key on every `/olla/*` request and enforce per-key
limits. Auth is **disabled by default**, which is only safe for a loopback bind:
`Validate` refuses to start when `server.host` is not loopback and auth is off,
because an unauthenticated public proxy is an open capacity endpoint (any caller
can spend the fleet's GPU time and enumerate its models).

```yaml
auth:
  enabled: true
  keys_file: "/etc/olla/keys.yaml"           # 0600
  service_tokens_file: "/etc/olla/service-tokens.yaml"   # optional, see below
  realm: "olla"
```

## Keys file

```yaml
users:
  - name: kunguru-gateway
    key_sha256: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
    allowed_models: ["*"]            # or ["default-model", "kimi/*"]
    allowed_providers: ["*"]         # endpoint names or types
    max_concurrent: 16               # in-flight cap (0 = unlimited)
    requests_per_minute: 600         # per-key rate (0 = unlimited)
    tokens_per_day: 50000000         # per-key daily quota (0 = unlimited)
    disabled: false
    note: "edge instance"
```

| field | meaning |
|---|---|
| `name` | identity recorded in the usage log and in rejection logs. Never the token. |
| `key_sha256` | lowercase hex sha256 of the bearer token. **Only the hash is stored.** |
| `allowed_models` | exact names, `*`, or a prefix pattern like `kimi/*`. Empty/`*` allows everything. |
| `allowed_providers` | endpoint names or types the key may be routed to. |
| `max_concurrent` | in-flight request cap; over-cap callers get `429` immediately. |
| `requests_per_minute` | token-bucket rate; burst is one minute's quota. |
| `tokens_per_day` | daily token quota, checked against the usage log's counter. |
| `disabled` | keeps the entry (and its history) but refuses the key. |

The file is reloaded when its mtime or size changes (checked at most once a
second), so adding or revoking a key takes effect on the next request. A bad edit
keeps the last good set in force instead of locking everyone out; the error is
recorded for the security report.

### Minting and rotating

```bash
# New key: prints the token once and the keys.yaml line for it.
olla --generate-key --key-name kunguru-gateway

# Already have a token somewhere? Print its hash to paste into the file.
olla --hash-key < /path/to/token
```

Rotation without downtime: add a second entry (`kunguru-gateway-2`), switch the
consumer, then set `disabled: true` on the old one.

## What a key protects

| path | protected by |
|---|---|
| `/olla/proxy/...`, `/olla/{provider}/...`, `/olla/models`, translator routes | user key |
| `/internal/*` | dashboard session or a service token |

Every request under `/olla/` is authenticated **before its body is read**, so an
unauthenticated caller cannot make Olla buffer a request. A credential in the
query string (`?api_key=`, `?key=`, `?token=`) is rejected outright: it would end
up in access logs and `Referer` headers.

Rejections are OpenAI-shaped so existing clients parse them:

```json
{"error":{"message":"invalid api key","type":"invalid_request_error","code":401}}
```

`401` also carries `WWW-Authenticate: Bearer realm="<realm>"`, and all auth
responses carry `Cache-Control: no-store`.

## Limits

- **Rate and concurrency are per key, not per IP.** Behind a gateway every tenant
  shares one client IP, so an IP limit would throttle the whole fleet while
  letting a single key flood. Unauthenticated traffic is still limited per IP by
  the existing server rate limiter.
- **Token quotas** are checked against the usage log's in-memory daily counter.
  The counter starts empty after a restart, so a quota can under-count for the
  remainder of the day after a restart. The durable record is the usage summary.
  A quota with usage logging disabled is not enforced (there is nothing to count).

## Service tokens

Machines that read `/internal/*` (Prometheus scraping, a consumer fetching usage)
use a service token instead of a dashboard session:

```yaml
tokens:
  - name: prometheus
    token_sha256: <64 hex>
    scopes: [metrics]
  - name: kunguru-users
    token_sha256: <64 hex>
    scopes: [usage]
```

Scopes are `metrics`, `usage`, `status` (or `*`). A `metrics` token cannot read
usage and vice versa.

## Security notes

- Bind loopback and terminate TLS in nginx. The key is the only boundary, so it
  must not travel over plain HTTP.
- The keys file must be mode 0600 and root-owned; it contains hashes, which are
  credential-equivalent for an offline guesser only if the token is weak — mint
  tokens with `--generate-key` (32 random bytes) rather than inventing them.
- A leaked key is bounded by its allowlist, rate, concurrency and quota. Give the
  edge→pool hop a key with a quota and a model allowlist rather than `*`.
