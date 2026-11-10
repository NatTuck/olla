# Usage Log

Olla can record one JSON line per completed proxied request, so per-consumer
usage can be reported without a database or an external log pipeline. The log is
**disabled by default**.

```yaml
usage:
  enabled: true
  dir: "/var/lib/olla/usage"   # created 0700; files are 0600
  instance: "edge"             # stamped on every record
  retention_days: 14           # raw day files; 0 keeps everything
  flush_interval: 5s           # bounds how much a crash can lose
  summarize_on_start: true     # backfill a summary for any missed day
```

## Files

| File | Contents |
|---|---|
| `usage-YYYY-MM-DD.jsonl` | one line per request for that UTC day |
| `usage-summary.jsonl` | one line per `(day, key, provider, provider_type, model)`; kept forever |
| `.summarized/<day>` | marker: the day has been summarised |

A raw line looks like this:

```json
{"ts":"2026-04-10T10:00:00Z","instance":"edge","key":"nat","model":"default-model",
 "endpoint":"typhon-8003","endpoint_type":"vllm","status":200,"stream":true,
 "prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,
 "duration_ms":4200,"request_id":"steady-galloping-1f24"}
```

`key` is the *name* of the credential that made the request, never the token.
Until API-key auth is enabled every row has an empty key and reports group it as
`(unattributed)`.

## Rotation and summarisation

The recorder rotates at the UTC day boundary, checked on every write, so an idle
process that wakes after midnight starts the new day on the next request. On
rotation it:

1. flushes and closes the finished day file;
2. aggregates it into `usage-summary.jsonl`;
3. writes the `.summarized/<day>` marker;
4. sweeps raw day files older than `retention_days`.

Summaries are the durable record and are never deleted. Summarisation is
idempotent: a day with a marker is skipped, and `summarize_on_start` backfills
any completed day without one, so a process that was down across midnight does
not lose a summary.

## Token counts

Token counts come from the backend's own response. The built-in profiles already
extract `$.usage.prompt_tokens`, `$.usage.completion_tokens` and
`$.usage.total_tokens` into provider metrics, and the recorder copies those into
the line.

Streaming responses only carry a usage event when the request sets
`stream_options.include_usage=true`. Olla adds it to streaming requests
automatically, and keeps a rolling tail of the response so the event is found
even when the backend writes `[DONE]` separately. Without that, every streamed
request would record zero tokens — the common case for an agent client.

## Reporting

Two equivalent paths: the CLI, and (with the dashboard) the Usage page.

```bash
# Summarise any completed day that is missing a summary (cron/ops recovery).
olla --usage-summarize

# Last 7 days, grouped by consumer (the default).
olla --usage-report

# An explicit range, grouped by endpoint.
olla --usage-report --usage-from 2026-04-01 --usage-to 2026-04-10 --usage-group-by provider
```

```
KEY                              REQS   ERRS         PROMPT     COMPLETION          TOTAL    AVG_MS
nat                                 2      1           1000            100           1100      2115
ndinda                              1      0            500             50            550       900
total                               3      1           1500            150           1650      1710
```

Both paths read `usage-summary.jsonl` plus today's raw file (when today has no
marker yet), so a report on a live instance is current without waiting for
rotation.

## Notes and limits

- The log is append-only and buffered for at most `flush_interval`; a crash can
  lose that window. Shutdown and rotation flush unconditionally.
- Counters for quota enforcement are in memory and start empty after a restart,
  so a quota can under-count for the remainder of the day after a restart. That
  is accepted; the summary is the durable record.
- An interrupted summarise can append a day's rows twice; readers deduplicate on
  the full row key, keeping the last occurrence.
