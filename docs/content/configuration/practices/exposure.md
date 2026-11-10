# Public Exposure Checklist

This deployment is designed to be reachable from the public internet: the proxy
API is protected by a bearer key and the dashboard by a password. There is no
VPN and no network allowlist doing real work, so **the credentials are the
boundary** and this checklist is how that stays true.

Run it before exposing an instance, and after any change to `auth`,
`dashboard.auth`, `usage`, or the nginx vhost.

## 1. Print the posture

```bash
olla --security-report
```

Every line should be explainable:

| line | expected on a public host |
|---|---|
| `exposure` | `PUBLIC` — set `server.public: true` (or the `0.0.0.0/0` marker); a loopback bind alone is **not** evidence of safety |
| `bind` | `127.0.0.1` (nginx terminates TLS and proxies to it) |
| `proxy API auth` | `enabled`, with the keys you expect and no unbounded key |
| `dashboard password login` | `enabled`, `secure_cookie=true`, `trust_proxy_headers=true` behind nginx |
| `public` | only `/internal/health`, the login page, `/version`; metrics says "service token required" |
| `usage log` | `enabled` (no usage log means no audit trail) |

The command exits non-zero for a hard unsafe state: a public instance without
auth, without the dashboard password, with `secure_cookie=false`, or with
metrics open. Treat `UNSAFE`, `DISABLED` and `OPEN` as a stop.

## 2. Probe without credentials

Every one of these must fail closed. `401` (API) or `302` (browser navigation)
is correct; `200` is a finding.

```bash
HOST=https://olla.example.net
for p in /olla/proxy/v1/models /olla/models /olla/vllm/v1/models /olla/anthropic/v1/models; do
  printf '%-32s %s\n' "$p" "$(curl -s -o /dev/null -w '%{http_code}' "$HOST$p")"
done
for p in /internal/status /internal/status/models /internal/stats/models /internal/stats/usage /internal/process /internal/metrics; do
  printf '%-32s %s\n' "$p" "$(curl -s -o /dev/null -w '%{http_code}' "$HOST$p")"
done
printf '%-32s %s\n' /internal/ui/ "$(curl -s -o /dev/null -w '%{http_code}' "$HOST/internal/ui/")"
```

## 3. Probe with a key

```bash
KEY=...   # a key from keys.yaml
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $KEY" "$HOST/olla/proxy/v1/models"
```

Then confirm the limits actually bite:

- a model outside the key's `allowed_models` → `403`
- a second request past `requests_per_minute` → `429`
- `?api_key=$KEY` in the query string → `401` (credentials in URLs are refused)

## 4. Login flow

1. `GET /internal/ui/` in a browser → redirected to `/internal/ui/login`.
2. Wrong password five times → `429` (the rate limit runs before the password KDF).
3. Correct password → redirected back; the cookie is `HttpOnly`, `SameSite=Strict`,
   and `Secure` (and named `__Host-…`) when `secure_cookie: true`.
4. `POST /internal/ui/logout` → cookie cleared, `/internal/status` is `401` again
   (`GET /internal/ui/logout` answers `405`).
5. Rotating `dashboard.auth.session_secret` and restarting invalidates every
   session at once.

## 5. Transport

```bash
curl -sI "$HOST/" | grep -i -E 'strict-transport-security|server:'
openssl s_client -connect olla.example.net:443 -servername olla.example.net </dev/null 2>/dev/null | grep -E 'Protocol|Cipher'
```

Expected: TLS 1.2+, HSTS present, no version banner from nginx
(`server_tokens off`), and the two proxy headers nginx must set:

```nginx
proxy_set_header Host              $host;              # or login POSTs fail the Origin check
proxy_set_header X-Forwarded-For   $remote_addr;       # overwrite, never append
```

Then set `dashboard.auth.trust_proxy_headers: true` so the login rate limit is
per real client rather than one bucket shared by the internet.

## 6. Usage log

```bash
ls -l /var/lib/olla/usage        # 0700 dir, 0600 files
tail -1 /var/lib/olla/usage/usage-$(date -u +%F).jsonl
olla --usage-report --usage-group-by key
```

The last line should carry the key name (never the token) and non-zero tokens
for a streamed request — a streamed request that records zero tokens means the
`stream_options.include_usage` injection is not reaching the backend.

## 7. What this checklist does not cover

- **A leaked key is fleet capacity.** Bounded by its allowlist, rate, concurrency
  and quota; unbounded keys are reported by `--security-report`. Rotate on
  suspicion.
- **A stolen session cookie stays valid until it expires.** Sessions are
  stateless by design; rotate the secret to invalidate all of them. Keep the
  secret in a 0600 file, not inline in `config.yaml`.
- **`retention_days: 0` keeps raw files forever**; budget roughly 250 bytes per
  request when choosing a retention.
- **The dashboard is read-only.** If a mutating admin action is ever added, this
  checklist needs a CSRF and audit section before it ships.
