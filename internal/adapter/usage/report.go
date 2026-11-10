package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ReportOptions selects the slice and grouping of a usage report.
type ReportOptions struct {
	// Dir is the usage directory (day files + summary).
	Dir string
	// From and To are inclusive days. Zero values mean "the last 7 days".
	From, To time.Time
	// GroupBy is "key" (per consumer) or "provider" (per endpoint). Default key.
	GroupBy string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// ReportRow is one grouped line of a report.
type ReportRow struct {
	Name             string           `json:"name"`
	Requests         int64            `json:"requests"`
	Errors           int64            `json:"errors"`
	PromptTokens     int64            `json:"prompt_tokens"`
	CompletionTokens int64            `json:"completion_tokens"`
	TotalTokens      int64            `json:"total_tokens"`
	DurationMSSum    int64            `json:"duration_ms_sum"`
	Daily            map[string]int64 `json:"daily,omitempty"`
}

// AvgMS is the mean request duration for the group.
func (r ReportRow) AvgMS() int64 {
	if r.Requests == 0 {
		return 0
	}
	return r.DurationMSSum / r.Requests
}

// Report is a grouped usage summary over a day range.
type Report struct {
	GroupBy string      `json:"group_by"`
	From    string      `json:"from"`
	To      string      `json:"to"`
	Rows    []ReportRow `json:"rows"`
	Totals  ReportRow   `json:"totals"`
}

const (
	GroupByKey      = "key"
	GroupByProvider = "provider"
	// unattributed is the row name for requests made without a credential,
	// which happens on a deployment that has not enabled auth yet.
	unattributed = "(unattributed)"
)

// BuildReport aggregates usage-summary.jsonl for the range, plus today's raw
// file when today is in range and has not been summarised yet, so a live
// instance's report is current without waiting for midnight.
func BuildReport(opts ReportOptions) (Report, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	groupBy := strings.ToLower(strings.TrimSpace(opts.GroupBy))
	if groupBy == "" {
		groupBy = GroupByKey
	}
	if groupBy != GroupByKey && groupBy != GroupByProvider {
		return Report{}, fmt.Errorf("usage: unknown group_by %q (want %q or %q)", opts.GroupBy, GroupByKey, GroupByProvider)
	}

	today := dayString(now)
	to := opts.To
	if to.IsZero() {
		to = now
	}
	from := opts.From
	if from.IsZero() {
		from = to.AddDate(0, 0, -6)
	}
	fromDay, toDay := dayString(from), dayString(to)
	if fromDay > toDay {
		fromDay, toDay = toDay, fromDay
	}

	rows := make(map[string]*ReportRow)
	add := func(name string, row *SummaryRow) {
		if name == "" {
			name = unattributed
		}
		r := rows[name]
		if r == nil {
			r = &ReportRow{Name: name, Daily: make(map[string]int64)}
			rows[name] = r
		}
		r.Requests += row.Requests
		r.Errors += row.Errors
		r.PromptTokens += row.PromptTokens
		r.CompletionTokens += row.CompletionTokens
		r.TotalTokens += row.TotalTokens
		r.DurationMSSum += row.DurationMSSum
		if row.Day != "" {
			r.Daily[row.Day] += row.TotalTokens
		}
	}

	// Summaries: one line per (day, key, provider, provider_type, model). A day
	// can appear twice if a summarise run was interrupted between appending and
	// writing its marker, so keep the last row for each full key.
	summaryRows, err := readSummaries(filepath.Join(opts.Dir, summaryFileName))
	if err != nil {
		return Report{}, err
	}
	for _, row := range summaryRows {
		if row.Day < fromDay || row.Day > toDay {
			continue
		}
		add(reportName(row, groupBy), row)
	}

	// Today is not summarised yet; aggregate the raw file so the report is live.
	if toDay >= today && fromDay <= today {
		if _, err := os.Stat(filepath.Join(opts.Dir, markerDirName, today)); os.IsNotExist(err) {
			rawPath := filepath.Join(opts.Dir, rawFileName(today))
			if f, err := os.Open(rawPath); err == nil {
				err := aggregateRecords(f, today, func(rec Record) {
					row := &SummaryRow{
						Day:              today,
						Instance:         rec.Instance,
						Key:              rec.Key,
						Provider:         rec.Endpoint,
						ProviderType:     rec.EndpointType,
						Model:            rec.Model,
						Requests:         1,
						PromptTokens:     int64(rec.PromptTokens),
						CompletionTokens: int64(rec.CompletionTokens),
						TotalTokens:      int64(rec.TotalTokens),
						DurationMSSum:    rec.DurationMS,
					}
					if rec.Status >= 500 {
						row.Errors = 1
					}
					add(reportName(row, groupBy), row)
				})
				f.Close()
				if err != nil {
					return Report{}, err
				}
			}
		}
	}

	out := make([]ReportRow, 0, len(rows))
	var totals ReportRow
	for _, r := range rows {
		out = append(out, *r)
		totals.Requests += r.Requests
		totals.Errors += r.Errors
		totals.PromptTokens += r.PromptTokens
		totals.CompletionTokens += r.CompletionTokens
		totals.TotalTokens += r.TotalTokens
		totals.DurationMSSum += r.DurationMSSum
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].Name < out[j].Name
	})
	totals.Name = "total"

	return Report{GroupBy: groupBy, From: fromDay, To: toDay, Rows: out, Totals: totals}, nil
}

// reportName picks the row name for the requested grouping.
func reportName(row *SummaryRow, groupBy string) string {
	if groupBy == GroupByProvider {
		return row.Provider
	}
	return row.Key
}

// readSummaries decodes usage-summary.jsonl, deduplicating the full row key
// (keeping the last occurrence) so an interrupted summarise run cannot double
// count. A missing file is not an error: a fresh deployment has no usage yet.
func readSummaries(path string) ([]*SummaryRow, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("usage: open summary: %w", err)
	}
	defer f.Close()

	type rowKey struct {
		day, key, provider, providerType, model string
	}
	seen := make(map[rowKey]int)
	var rows []*SummaryRow

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row SummaryRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		k := rowKey{row.Day, row.Key, row.Provider, row.ProviderType, row.Model}
		if idx, ok := seen[k]; ok {
			rows[idx] = &row
			continue
		}
		seen[k] = len(rows)
		rows = append(rows, &row)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("usage: read summary: %w", err)
	}
	return rows, nil
}

// FormatTable renders a report as a fixed-width text table for `--usage-report`.
func FormatTable(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "usage %s..%s grouped by %s\n\n", r.From, r.To, r.GroupBy)
	fmt.Fprintf(&b, "%-28s %8s %6s %14s %14s %14s %9s\n",
		strings.ToUpper(r.GroupBy), "REQS", "ERRS", "PROMPT", "COMPLETION", "TOTAL", "AVG_MS")
	for _, row := range r.Rows {
		fmt.Fprintf(&b, "%-28s %8d %6d %14d %14d %14d %9d\n",
			truncate(row.Name, 28), row.Requests, row.Errors,
			row.PromptTokens, row.CompletionTokens, row.TotalTokens, row.AvgMS())
	}
	if len(r.Rows) == 0 {
		b.WriteString("(no usage in range)\n")
		return b.String()
	}
	fmt.Fprintf(&b, "%-28s %8d %6d %14d %14d %14d %9d\n",
		truncate(r.Totals.Name, 28), r.Totals.Requests, r.Totals.Errors,
		r.Totals.PromptTokens, r.Totals.CompletionTokens, r.Totals.TotalTokens, r.Totals.AvgMS())
	return b.String()
}

// truncate shortens s to at most n runes, with an ellipsis when it was cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}
