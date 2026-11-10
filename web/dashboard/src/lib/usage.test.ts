import { describe, expect, it } from 'vitest';
import {
  dayString,
  emptyTotals,
  formatTokens,
  groupLabel,
  rangeDays,
  sharePct,
  trendBars,
} from './usage';

describe('rangeDays', () => {
  const now = new Date(Date.UTC(2026, 3, 10, 15, 30));

  it('returns today only for the 24h preset', () => {
    // The log is day-bucketed, so a rolling 24 hours is not expressible.
    expect(rangeDays('24h', now)).toEqual({ from: '2026-04-10', to: '2026-04-10' });
  });

  it('spans seven inclusive days for 7d', () => {
    expect(rangeDays('7d', now)).toEqual({ from: '2026-04-04', to: '2026-04-10' });
  });

  it('spans thirty inclusive days for 30d', () => {
    expect(rangeDays('30d', now)).toEqual({ from: '2026-03-12', to: '2026-04-10' });
  });

  it('crosses a month boundary without drifting', () => {
    const march1 = new Date(Date.UTC(2026, 2, 1, 0, 0));
    expect(rangeDays('7d', march1)).toEqual({ from: '2026-02-23', to: '2026-03-01' });
  });
});

describe('dayString', () => {
  it('formats the UTC day', () => {
    expect(dayString(new Date(Date.UTC(2026, 0, 2, 23, 59)))).toBe('2026-01-02');
  });
});

describe('sharePct', () => {
  it('is a percentage of the total', () => {
    expect(sharePct(25, 100)).toBe(25);
    expect(sharePct(1, 3)).toBeCloseTo(33.33, 2);
  });

  it('is zero when there is no total', () => {
    expect(sharePct(0, 0)).toBe(0);
    expect(sharePct(5, 0)).toBe(0);
  });

  it('never exceeds 100', () => {
    expect(sharePct(150, 100)).toBe(100);
  });
});

describe('formatTokens', () => {
  it('renders raw digits under a thousand', () => {
    expect(formatTokens(0)).toBe('0');
    expect(formatTokens(999)).toBe('999');
  });

  it('compacts thousands, millions and billions', () => {
    expect(formatTokens(1234)).toBe('1.2k');
    expect(formatTokens(12_345)).toBe('12k');
    expect(formatTokens(4_560_000)).toBe('4.6M');
    expect(formatTokens(1_200_000_000)).toBe('1.2B');
  });

  it('drops a trailing .0', () => {
    expect(formatTokens(10_000)).toBe('10k');
    expect(formatTokens(2_000_000)).toBe('2M');
  });

  it('handles nonsense input', () => {
    expect(formatTokens(Number.NaN)).toBe('0');
    expect(formatTokens(-5)).toBe('0');
  });
});

describe('groupLabel', () => {
  it('names the column for the grouping', () => {
    expect(groupLabel('key')).toBe('User');
    expect(groupLabel('provider')).toBe('Provider');
  });
});

describe('trendBars', () => {
  it('scales the series to the row maximum', () => {
    expect(trendBars([{ day: 'a', total_tokens: 5 }, { day: 'b', total_tokens: 10 }])).toEqual([0.5, 1]);
  });

  it('is empty for a missing series', () => {
    expect(trendBars(undefined)).toEqual([]);
    expect(trendBars([])).toEqual([]);
  });

  it('does not divide by zero for an all-zero series', () => {
    expect(trendBars([{ day: 'a', total_tokens: 0 }])).toEqual([0]);
  });
});

describe('emptyTotals', () => {
  it('is a zero row named total', () => {
    const t = emptyTotals();
    expect(t.name).toBe('total');
    expect(t.total_tokens).toBe(0);
    expect(t.requests).toBe(0);
  });
});
