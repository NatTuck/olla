# Raven: replacing Bifrost with Olla (runbook)

Done on 2026-11-11. This records what is deployed, how it was verified, and how to
undo it. Raven is the local-model pool behind `https://raven.ferrus.net`; the
edge (`llm.kunguru.net` on drongo) is its only consumer plus the operator.

## What is running

| | |
|---|---|
| unit | `olla.service` (systemd, `User=olla`), `127.0.0.1:40114` |
| binary | `/usr/local/bin/olla` (static, built from `feature/auth-usage`) |
| config | `/etc/olla/config.yaml` (0640 root:olla) |
| keys | `/etc/olla/keys.yaml` (0600 olla) — `kunguru-gateway` (drongo's existing Bifrost key, unchanged) and `nat` |
| session secret | `/etc/olla/session-secret` (0600 olla) |
| profiles | `/etc/olla/profiles` (`OLLA_PROFILES_DIR`; a packaged deployment has no repo to be relative to) |
| usage | `/var/lib/olla/usage` (0700 olla) |
| dashboard | enabled, password login, `https://raven.ferrus.net/internal/ui/` |
| nginx | `raven-bifrost` vhost now proxies `/` and legacy `/v1/` to `127.0.0.1:40114`, overwrites `X-Forwarded-For`, 1800s timeouts. Backup: `/etc/nginx/sites-available/raven-bifrost.pre-olla` |
| bifrost | container **stopped**, `--restart=no`; data still at `/etc/bifrost` |

Endpoints: `typhon:8003`, `typhon:8004`, `kraken:9931` (vLLM, all serving
`realderpz/Swift-1.5-Qwen3.8-27B-FP8` — one unified model, so Olla balances and
fails over between them), `pegasus:9931` (llama.cpp,
`ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M`), `kraken:8095` (llama.cpp, the
`strata` server, `qwen3.8-flash-next-unsloth-ud-q5_k_xl`, 262144 context, vision
capable), `typhon:8002` (down; priority 50 so it rejoins when it comes back).

### kraken:8095 (strata)

`strata` speaks llama.cpp's wire format (`/health`, `/props`, `/slots`,
`/v1/models` with `meta.n_ctx`), so it uses the `llamacpp` profile and inherits
the `meta.n_ctx` context parsing: the catalogue reports `max_model_len: 262144`
rather than the profile's `*qwen*` 32k pattern.

`/v1/*` requires a bearer token; `/health` is open. The token lives in
`/etc/olla/strata-token` (0600 olla) and the endpoint uses `auth.type: bearer`
with `token_file`, so Olla attaches it to model discovery, health checks and
proxied requests alike. Inline credentials would have put the key in
`/etc/olla/config.yaml` (0640 root:olla) and in this document.

Health check is `/health` rather than `/v1/models`: it answers without a token and
is what the server itself reports liveness on. 12 slots (`/props`).

Streaming responses from llama.cpp carry no `usage` block, so `stream_options:
include_usage` is ignored and streamed requests record zero tokens in the usage
log. Non-streamed requests record normally.


## Why the edge needed almost no change

Bifrost's `openai`-typed provider calls `/v1/models` and `/v1/chat/completions` on
its base URL, and Olla serves those under `/olla/proxy/`. The raven vhost maps
legacy `/v1/*` onto `/olla/proxy/v1/*`, so drongo's provider is untouched — not
even its key: the existing key was decrypted from drongo's config store (same
Argon2id+AES-GCM scheme the old sync script used) and its sha256 written into
Olla's keys file. `python3-argon2`/`python3-cryptography` were installed on
drongo for that one-off read.

The one edge-side change is the `default-model` routing rule target: Olla names a
model as the endpoint serves it, so `vllm/realderpz/Swift-1.5-Qwen3.8-27B-FP8`
became `realderpz/Swift-1.5-Qwen3.8-27B-FP8`. **The tracked copy in the
kunguru-users repo still has the old name** (the checkout was read-only during the
cutover); it must be updated to match, or the next
`apply-routing-rules.sh` run reverts the live rule.

## Verified

- `https://raven.ferrus.net/olla/proxy/v1/models`: 401 without a key, 200 with.
- Both models report `max_model_len: 262144` — including the llama.cpp GGUF model,
  whose context window comes from `meta.n_ctx` (the parser fix in this branch).
- Streamed and non-streamed requests record tokens in `/var/lib/olla/usage`;
  rows are attributed to `kunguru-gateway` (drongo) and `nat` (operator).
- Through drongo's Bifrost, a `default-model` request and a direct GGUF request
  both return 200, with Bifrost reporting backend usage — and they still work with
  raven's Bifrost stopped.
- `/internal/*`: `status`/`metrics` 401, `/internal/ui/` 302 to login, login page
  200, and a successful login yields a `__Host-` session that reads
  `/internal/status`, `/internal/stats/usage` and the dashboard over TLS.
- Spoofed `X-Forwarded-For` is ignored (the log shows the real peer), so the
  login rate limit keys on the client, not a header.
- `--security-report`: `exposure: PUBLIC`, auth enabled, password login enabled,
  metrics token-gated, verdict 0.

## Latency budget

The default `proxy.response_header_timeout` of 30s is not enough for this model.
vLLM sends no response headers until prefill finishes, and `typhon-8003` prefills
at 2.3k tokens/second for a 47k prompt and 1.0k tokens/second for a 234k one
(measured: 46,819 tokens in 20.0s, 234,153 in 227.7s, unique content, time to
first chunk). Throughput halves as context grows because attention is quadratic,
so a short prompt is a bad predictor of a long one.

The same 46,819-token prompt sent twice costs 20.0s cold and 0.40s warm: prefix
caching is what makes long agent turns usable, and it only pays off when
consecutive turns reach the same backend.

Both instances set `response_header_timeout: 600s` (nginx is at 1800s), which
covers a cold 255k prefill of about 270s with 2x headroom. Anything lower
silently caps usable context: 30s works out to about 70k tokens, so every longer
turn fails regardless of backend health. A 1M-context model would need about 70
minutes cold here, so it is not something a timeout can cover; the answer there
is cache reuse, which makes backend affinity a requirement. See
`docs/spec/edge-cutover.md` for the table and for the model-loss fix that was
sending half the turns to the wrong backend.

With only `typhon-8003` alive, prefill is a single pipe shared by every tenant,
so two concurrent long turns serialise. Bringing up `typhon-8004` and
`kraken-9931` matters more than any proxy knob.


## Rollback

```bash
# raven
sudo cp -a /etc/nginx/sites-available/raven-bifrost.pre-olla /etc/nginx/sites-available/raven-bifrost
sudo nginx -t && sudo systemctl reload nginx
sudo docker update --restart=unless-stopped bifrost && sudo docker start bifrost
sudo systemctl disable --now olla
# drongo: restore the routing rule target to vllm/realderpz/... and re-apply
```

The Bifrost container's data was never touched, so its keys and provider config
are exactly as they were.

## Follow-ups

- Update the tracked `bifrost/kunguru.net/routing-rules.json` (kunguru-users) to
  the new target; the live rule and the file currently disagree.
- `raven:~/sync-bifrost-vllm.py` is obsolete: it read raven's Bifrost DB to find
  the endpoints. The drongo catalog keeps its current context lengths but stops
  updating. A replacement should read Olla's unified `/olla/models`
  (`max_context_length`) and upsert the same Bifrost pricing rows.
- The usage log records the lowercased model name (the body inspector lowercases
  it for allowlist matching). Cosmetic; prefer the provider-reported model in
  `recordUsage` when it is present.
- The old raven Bifrost virtual keys (`nat-nest`, `opencode-lab`) are dead. Anything
  that used them needs one of the new keys.
- Once a week of clean running has passed, remove the Bifrost container and
  `/etc/bifrost` from raven.
