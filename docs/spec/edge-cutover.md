# Edge: replacing Bifrost on llm.kunguru.net with Olla (runbook)

Done on 2026-11-11, after the raven cutover. This is the multi-tenant gateway:
every Hermes agent calls `https://llm.kunguru.net/v1` with a per-account key.

## What is running (drongo)

| | |
|---|---|
| unit | `olla.service` (systemd, `User=olla`), `127.0.0.1:40114` |
| binary / profiles | `/usr/local/bin/olla`, `/etc/olla/profiles` (`OLLA_PROFILES_DIR`) |
| config | `/etc/olla/config.yaml` (0640 root:olla) |
| keys | `/etc/olla/keys.yaml` (0600 olla) — **10 entries**: 9 tenant keys migrated from Bifrost + `kunguru-app` |
| secrets | `/etc/olla/session-secret`, `/etc/olla/raven-token` (the edge→raven key) |
| usage | `/var/lib/olla/usage` (0700 olla) |
| dashboard | enabled at `https://llm.kunguru.net/internal/ui/` |
| nginx | `bifrost-llm` vhost rewritten: one :80 redirect + one :443 block, `/v1/*` → `/olla/proxy/v1/*`, `X-Forwarded-For` overwritten, 900s timeouts. Backup: `bifrost-llm.pre-olla` |
| bifrost | container **stopped**, `--restart=no`; data at `/etc/bifrost` |

Providers: **raven only** (kimi dropped — its key is inactive). The endpoint is
`https://raven.ferrus.net` (type `openai-compatible`) with the `edge-gateway`
bearer key in `/etc/olla/raven-token`. `default-model` is an Olla
`model_aliases` entry → `realderpz/Swift-1.5-Qwen3.8-27B-FP8`.

## Why tenants needed no change

Every account's **active** Bifrost virtual key was decrypted (same
Argon2id+AES-GCM scheme the old sync script used) and written into the key file
as `sha256(value)`, named after the account. Agents keep their existing key, base
URL and model (`default-model`), so nothing on a tenant host was touched.

## Verified

- `https://llm.kunguru.net/v1/models`: 401 without a key, 200 with `kunguru-app`.
- `default-model` (non-streamed **and** streamed) with a real migrated tenant key:
  200. A direct GGUF request: 200.
- Usage rows are per tenant (`key: nat`, …) with streamed token counts, and the
  dashboard's Usage tab reads them through `/internal/stats/usage`.
- Dashboard: 302 → login page 200; `/internal/status` 401 without a session;
  login over TLS works with the edge password.
- `k3` (a dropped kimi model) now fails closed.

## What breaks until the app is updated

The app (`kunguru-users`, `server/bifrost.ts`) still speaks Bifrost's admin API:

- **New-account provisioning** fails at the key step (`createVirtualKey`).
- **Disabling an account no longer revokes its LLM key** (`setVirtualKeyActive`
  fails and the error is swallowed) — the agent is stopped, but the key stays
  valid at Olla. Until the app is patched, remove the account's entry from
  `/etc/olla/keys.yaml` when disabling someone.
- **The app's model picker** is empty (`listCatalogModels` fails).

### App-side change (recommended shape)

Keep `server/bifrost.ts`'s exported API and reimplement it locally, so
`provision.ts` needs no changes:

- `createVirtualKey({name})` → mint a random 32-byte token, store
  `sha256(token)` in `accounts.llm_key_hash`, converge the key file, return
  `{id: name, value: token}`.
- `setVirtualKeyActive(id, false)` / `deleteVirtualKey(id)` → clear that account's
  hash and converge.
- `listCatalogModels()` → `GET http://127.0.0.1:40114/olla/proxy/v1/models` with
  `OLLA_APP_KEY` (already in `~/.config/kunguru-users.env`), plus a synthetic
  `default-model` entry so admins can still choose it.
- `refreshProviderModels()` → no-op (Olla discovers).
- A converge step (`scripts/llm/ensure-keys.sh`, shipped as base64 JSON over
  stdin like `apply-routing-rules.sh`) writes `/etc/olla/keys.yaml` atomically:
  one entry per account with a hash (name = username, `allowed_models: ["*"]`,
  `max_concurrent: 16`, `requests_per_minute: 600`), plus the operator entries
  (`kunguru-app`, whose hash is in the instance config).
- DB: `ALTER TABLE accounts ADD COLUMN llm_key_hash TEXT` (guarded like the other
  migrations), and backfill it from the current key file once.

The 9 migrated hashes live only in the key file right now; backfilling
`llm_key_hash` from it is what lets the app become the source of truth.

## Rollback

```bash
sudo cp -a /etc/nginx/sites-available/bifrost-llm.pre-olla /etc/nginx/sites-available/bifrost-llm
sudo nginx -t && sudo systemctl reload nginx
sudo docker update --restart=unless-stopped bifrost && sudo docker start bifrost
sudo systemctl disable --now olla
```

Bifrost's data was not modified, so its keys and providers are exactly as before.

## Post-cutover fix: response-header timeout

The first agent turns failed with `502 ... circuit breaker open: endpoint raven`.
Raven was answering, but each turn took ~30.07s to its first token, and vLLM
sends no response headers until prefill completes. Olla's default
`proxy.response_header_timeout` is 30s, so the edge abandoned the connection at
30.0s, recorded five failures, and opened the circuit breaker, after which every
request failed fast.

Measured prefill on `typhon-8003` (`Swift-1.5-Qwen3.8-27B-FP8`, streamed,
`max_tokens: 1`, time to first chunk, unique content so the prefix cache cannot
answer any of it):

| prompt tokens | cold prefill | rate |
|---|---|---|
| 46,819 | 20.0s | 2,340 tok/s |
| 234,153 | 227.7s | 1,030 tok/s |
| 46,819, sent again | 0.40s | prefix cache hit |

Prefill is **not** linear. Throughput halves between 47k and 234k context, because
attention cost grows with the square of the prompt, so extrapolating from a short
prompt understates a long one by 2-3x. A full 256k turn costs roughly 250-280s
cold. The same prompt sent twice, on the same backend, costs 0.4s the second
time: prefix caching is what makes an agent session usable at all, and it only
works when consecutive turns reach the same backend.

That is why the 30s default was fatal here: it capped the usable prompt at
roughly 70k tokens, so every long agent turn failed regardless of backend
health, and Hermes compacts at 200k (`codex_responses_compact_threshold: 200000`)
inside a 256k window.

Both instances now set `response_header_timeout: 600s`, which covers a cold 255k
prefill (about 270s) with 2x headroom and sits inside nginx's 1800s. A 1M-context
model would need about 70 minutes cold on this hardware, so no header timeout
should be sized for it: the only workable path is prefix-cache reuse, which makes
backend affinity (sticky sessions) a correctness requirement rather than an
optimisation.

While diagnosing this: `kraken-9931`, `typhon-8004` and `typhon-8002` were
refusing connections, so every request went to `typhon-8003` alone. With one
live endpoint there is no failover and no parallel prefill: two concurrent 200k
turns serialise, and the second one waits for the first. That is a capacity issue
on the inference hosts, not a proxy one.

## Post-cutover fix: model lost between hops

Every request relayed by the edge arrived at raven with no model, so raven routed
it by capability to whichever endpoint came up next. Half the turns landed on
`pegasus-9931` (llama.cpp, `Q4_K_M` GGUF) instead of `typhon-8003` (vLLM, FP8):
different weights, different prefix cache, and a full cold prefill every turn.
That is the 150-230s turns, not the timeout.

Two defects, both fixed in the engine:

- `prepareProxyRequest` built the outbound request with
  `http.NewRequestWithContext`, which only infers `ContentLength` for a handful
  of concrete reader types. Olla re-arms the body as an `io.NopCloser` or a
  `MultiReader`, so the outbound request went out with no length and the edge
  relayed large bodies chunked.
- `BodyInspector.Inspect` returned early when `r.ContentLength == 0`, so a
  chunked or length-less body was never inspected and never yielded a model.

`core.NewProxyRequest` now carries the inbound length and transfer encoding
across the hop, and the inspector gates on the body being absent rather than on
its declared length. Verified: an edge-relayed request logs
`routing_strategy: strict, routing_reason: model_found` and the requested model
in raven's access log.


## Follow-ups

- Backfill `accounts.llm_key_hash` and implement the app change above.
- The two accounts with `hermes_model = anthropic/claude-opus-4.6` now fail: that
  model was never in kimi's catalogue (it is not there today either) and kimi is
  dropped. Repoint them to `default-model` or a raven model.
- Groups without a Bifrost key (`snacks`, `crow`, `batcave`, `griome`,
  `agent-test-group`) have no LLM key; mint one when their agents need it.
- `raven:~/sync-bifrost-vllm.py` is obsolete on both hosts; the drongo catalogue
  stops updating until something reads Olla's `/olla/models`.
- Once a week is clean, remove the Bifrost container and `/etc/bifrost` from both
  hosts.
