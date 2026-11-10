// Usage panel helpers. Pure functions so the grouping/formatting rules are
// unit-testable without a DOM, and so the panel itself stays presentation-only.

export type UsageGroupBy = 'key' | 'provider';
export type UsageRange = '24h' | '7d' | '30d';

export interface UsageDaily {
  day: string;
  total_tokens: number;
}

export interface UsageRow {
  name: string;
  requests: number;
  errors: number;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  avg_ms: number;
  daily?: UsageDaily[];
}

export interface UsageResponse {
  enabled: boolean;
  group_by: UsageGroupBy;
  from: string;
  to: string;
  rows: UsageRow[];
  totals: UsageRow;
  generated_at: string;
}

// dayString formats a Date as the API's day key (UTC).
export function dayString(d: Date): string {
  return d.toISOString().slice(0, 10);
}

// rangeDays turns a preset into the inclusive from/to the API expects. "24h"
// is today only: the log is day-bucketed, so a rolling 24 hours is not
// expressible and claiming otherwise would misreport the window.
export function rangeDays(range: UsageRange, now: Date = new Date()): { from: string; to: string } {
  const days = range === '24h' ? 1 : range === '7d' ? 7 : 30;
  const to = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
  const from = new Date(to);
  from.setUTCDate(from.getUTCDate() - (days - 1));
  return { from: dayString(from), to: dayString(to) };
}

// sharePct is a row's share of the group total, 0 when there is no total.
export function sharePct(value: number, total: number): number {
  if (!total || total <= 0) return 0;
  return Math.min(100, (value / total) * 100);
}

// formatTokens renders a token count compactly: 999, 12.3k, 4.56M, 1.2B.
// Token counts are large enough that raw digits stop being readable.
export function formatTokens(n: number): string {
  if (!Number.isFinite(n) || n < 0) return '0';
  if (n < 1000) return String(Math.round(n));
  if (n < 1_000_000) return trimZero(n / 1000) + 'k';
  if (n < 1_000_000_000) return trimZero(n / 1_000_000) + 'M';
  return trimZero(n / 1_000_000_000) + 'B';
}

// trimZero keeps one decimal below 10 and none above (12.3k, 123k).
function trimZero(v: number): string {
  const s = v >= 10 ? v.toFixed(0) : v.toFixed(1);
  return s.endsWith('.0') ? s.slice(0, -2) : s;
}

// groupLabel is the row-name column header for the active grouping.
export function groupLabel(groupBy: UsageGroupBy): string {
  return groupBy === 'provider' ? 'Provider' : 'User';
}

// trendBars scales a row's daily series to 0..1 for the inline trend, so a row
// with one day renders a full bar and an empty series renders nothing.
export function trendBars(daily: UsageDaily[] | undefined): number[] {
  if (!daily || daily.length === 0) return [];
  const max = Math.max(...daily.map((d) => d.total_tokens), 1);
  return daily.map((d) => d.total_tokens / max);
}

// windowTotals is the totals row the panel renders. The API sends it, but a
// disabled or empty response has none, so callers need a zero value.
export function emptyTotals(): UsageRow {
  return {
    name: 'total',
    requests: 0,
    errors: 0,
    prompt_tokens: 0,
    completion_tokens: 0,
    total_tokens: 0,
    avg_ms: 0,
  };
}
