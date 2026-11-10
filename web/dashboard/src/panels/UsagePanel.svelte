<script lang="ts">
  // Usage: per-consumer (or per-provider) token accounting over a day range.
  //
  // Data comes from /internal/stats/usage, which reads the same summaries the
  // CLI report does. The panel does not poll on a timer: usage changes on the
  // scale of minutes, and a range/grouping change is an explicit operator
  // action, so it fetches on mount and whenever the controls change.
  import SortableTable from '../components/SortableTable.svelte';
  import type { Column, SortState } from '../components/SortableTable.svelte';
  import StatTile from '../components/StatTile.svelte';
  import PctBar from '../components/PctBar.svelte';
  import { fmtInt, fmtMs } from '../lib/format';
  import {
    emptyTotals,
    formatTokens,
    groupLabel,
    rangeDays,
    sharePct,
    trendBars,
    type UsageGroupBy,
    type UsageRange,
    type UsageResponse,
    type UsageRow,
  } from '../lib/usage';

  type LoadState = 'loading' | 'ok' | 'disabled' | 'unauthorized' | 'error';

  let range: UsageRange = $state('7d');
  let groupBy: UsageGroupBy = $state('key');
  let status: LoadState = $state('loading');
  let data: UsageResponse | null = $state(null);
  let error: Error | null = $state(null);
  let inflight: AbortController | null = null;

  async function load(): Promise<void> {
    // Abort the previous request so a fast toggle cannot land an older range's
    // rows over the newer one.
    inflight?.abort();
    const ctrl = new AbortController();
    inflight = ctrl;

    const { from, to } = rangeDays(range);
    const url = `/internal/stats/usage?from=${from}&to=${to}&group_by=${groupBy}`;
    status = 'loading';
    error = null;
    try {
      const resp = await fetch(url, { headers: { Accept: 'application/json' }, signal: ctrl.signal });
      if (resp.status === 401) {
        status = 'unauthorized';
        return;
      }
      if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
      const body = (await resp.json()) as UsageResponse;
      data = body;
      status = body.enabled ? 'ok' : 'disabled';
    } catch (err) {
      if (ctrl.signal.aborted) return;
      error = err instanceof Error ? err : new Error(String(err));
      status = 'error';
    }
  }

  // Re-fetch whenever a control changes. Reading range/groupBy inside the
  // effect is what registers the dependency.
  $effect(() => {
    void range;
    void groupBy;
    void load();
    return () => inflight?.abort();
  });

  // Access through typed helpers: TypeScript narrows a `let` initialised to null
  // to null at the point of the $derived call (the assignment happens inside an
  // async function), which would make `data?.rows` resolve to never.
  function rowsOf(d: UsageResponse | null): UsageRow[] {
    return d?.rows ?? [];
  }
  function totalsOf(d: UsageResponse | null): UsageRow {
    return d?.totals ?? emptyTotals();
  }
  const rows: UsageRow[] = $derived(rowsOf(data));
  const totals: UsageRow = $derived(totalsOf(data));

  // Row shape for SortableTable: the API row plus a share of the group total.
  type Row = Omit<UsageRow, never> & { share: number };

  const tableRows: Row[] = $derived(
    rows.map((r) => ({ ...r, share: sharePct(r.total_tokens, totals.total_tokens) }))
  );

  const columns: Column[] = $derived([
    { key: 'name', label: groupLabel(groupBy), sortable: true, sticky: true },
    { key: 'requests', label: 'Reqs', sortable: true, num: true, align: 'right' },
    { key: 'errors', label: 'Errs', sortable: true, num: true, align: 'right', title: 'Backend 5xx responses' },
    { key: 'prompt_tokens', label: 'Prompt', sortable: true, num: true, align: 'right', hideNarrow: true },
    { key: 'completion_tokens', label: 'Completion', sortable: true, num: true, align: 'right', hideNarrow: true },
    { key: 'total_tokens', label: 'Total', sortable: true, num: true, align: 'right' },
    { key: 'avg_ms', label: 'Avg', sortable: true, num: true, align: 'right', title: 'Mean request duration' },
    { key: 'trend', label: 'Trend', sortable: false, title: 'Daily total tokens in the selected range' },
    { key: 'share', label: 'Share', sortable: false, title: 'Share of total tokens in the selected range' },
  ]);

  const initialSort: SortState = { key: 'total_tokens', dir: 'desc' };
  const rowKey = (r: Row) => r.name;
</script>

<div
  id="panel-usage"
  class="panel is-active"
  role="tabpanel"
  aria-labelledby="tab-usage"
  tabindex="0"
>
  <h2>Usage</h2>
  <p class="panel-intro">
    Token accounting per {groupBy === 'key' ? 'API key' : 'provider'}. Counts come from the backend's own
    usage report; a streamed response only reports them because Olla asks for
    <code>stream_options.include_usage</code>.
  </p>

  <div class="usage-controls">
    <div class="seg" role="group" aria-label="Range">
      {#each [['24h', 'Today'], ['7d', '7 days'], ['30d', '30 days']] as [value, label] (value)}
        <button
          type="button"
          class="seg-btn"
          class:on={range === value}
          aria-pressed={range === value}
          onclick={() => (range = value as UsageRange)}
        >{label}</button>
      {/each}
    </div>
    <div class="seg" role="group" aria-label="Group by">
      <button
        type="button"
        class="seg-btn"
        class:on={groupBy === 'key'}
        aria-pressed={groupBy === 'key'}
        onclick={() => (groupBy = 'key')}
      >By user</button>
      <button
        type="button"
        class="seg-btn"
        class:on={groupBy === 'provider'}
        aria-pressed={groupBy === 'provider'}
        onclick={() => (groupBy = 'provider')}
      >By provider</button>
    </div>
    {#if status === 'ok' || status === 'disabled'}
      <span class="range-note">{data?.from} → {data?.to}</span>
    {/if}
    <button type="button" class="seg-btn refresh" onclick={() => void load()}>Refresh</button>
  </div>

  {#if status === 'loading'}
    <div class="table-scroll">
      <div class="scroll-hint">loading…</div>
      {#each Array(5) as _, i}<div class="skeleton row-skel" style="margin:6px 10px"></div>{/each}
    </div>
  {:else if status === 'disabled'}
    <p class="empty-note">
      Usage logging is disabled. Set <code>usage.enabled: true</code> (and a <code>usage.dir</code>) to
      record per-request tokens; see the Usage Log documentation.
    </p>
  {:else if status === 'unauthorized'}
    <p class="empty-note">
      Your session has expired. <a href="/internal/ui/login?next=/internal/ui/">Sign in again</a>.
    </p>
  {:else if status === 'error'}
    <p class="empty-note">
      Could not load usage: {error?.message ?? 'unknown error'}.
      <button type="button" class="seg-btn" onclick={() => void load()}>Retry</button>
    </p>
  {:else if tableRows.length === 0}
    <p class="empty-note">No usage recorded in this range.</p>
  {:else}
    <div class="tile-grid usage-totals">
      <StatTile label="Requests" value={fmtInt(totals.requests)} />
      <StatTile label="Total tokens" value={formatTokens(totals.total_tokens)} sub="{formatTokens(totals.prompt_tokens)} prompt · {formatTokens(totals.completion_tokens)} completion" />
      <StatTile label="Errors" value={fmtInt(totals.errors)} sub="backend 5xx" />
      <StatTile label="Mean latency" value={fmtMs(totals.avg_ms)} sub="across all requests" />
    </div>

    <SortableTable {columns} rows={tableRows} {initialSort} rowId={rowKey}>
      {#snippet rowSnippet({ row, cellClass })}
        <td class="col-sticky"><strong>{row.name || '(unattributed)'}</strong></td>
        <td class={cellClass('requests')}>{fmtInt(row.requests)}</td>
        <td class={cellClass('errors')}>{row.errors > 0 ? fmtInt(row.errors) : '—'}</td>
        <td class={cellClass('prompt_tokens')}>{formatTokens(row.prompt_tokens)}</td>
        <td class={cellClass('completion_tokens')}>{formatTokens(row.completion_tokens)}</td>
        <td class={cellClass('total_tokens')}><strong>{formatTokens(row.total_tokens)}</strong></td>
        <td class={cellClass('avg_ms')}>{row.avg_ms > 0 ? fmtMs(row.avg_ms) : '—'}</td>
        <td>
          {#if trendBars(row.daily).length}
            <span class="trend" aria-hidden="true">
              {#each trendBars(row.daily) as frac, i}
                <span class="trend-bar" style="height:{Math.max(8, Math.round(frac * 100))}%" title={row.daily?.[i]?.day}></span>
              {/each}
            </span>
          {:else}
            <span class="dash">—</span>
          {/if}
        </td>
        <td>
          <PctBar pct={row.share} hasData={totals.total_tokens > 0} />
        </td>
      {/snippet}
    </SortableTable>
  {/if}
</div>

<style>
  .usage-controls {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    margin: 0 0 12px;
  }
  .seg {
    display: inline-flex;
    border: 1px solid var(--border);
    border-radius: 6px;
    overflow: hidden;
  }
  .seg-btn {
    background: var(--bg-elevated);
    color: var(--text-dim);
    border: 0;
    padding: 5px 10px;
    font: inherit;
    font-size: 0.78rem;
    cursor: pointer;
  }
  .seg-btn + .seg-btn {
    border-left: 1px solid var(--border);
  }
  .seg-btn.on {
    background: var(--accent, #3b82f6);
    color: #fff;
  }
  .refresh {
    border: 1px solid var(--border);
    border-radius: 6px;
  }
  .range-note {
    font-size: 0.75rem;
    color: var(--text-faint);
  }
  .empty-note {
    padding: 18px 4px;
    color: var(--text-dim);
  }
  .usage-totals {
    margin: 0 0 12px;
  }
  .trend {
    display: inline-flex;
    align-items: flex-end;
    gap: 2px;
    height: 22px;
  }
  .trend-bar {
    display: block;
    width: 4px;
    min-height: 2px;
    background: var(--accent, #3b82f6);
    opacity: 0.75;
  }
</style>
