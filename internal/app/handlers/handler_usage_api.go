package handlers

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/usage"
)

// usageStatsHandler serves the aggregated usage report the dashboard's Usage
// panel renders, and is also the machine surface a service token with the
// "usage" scope reads.
//
// It reads the same summaries (plus today's raw file) as `olla --usage-report`,
// so the CLI and the UI cannot disagree. The response is deliberately shaped for
// the panel: rows already carry their daily series, so the chart needs no second
// request.
func (a *Application) usageStatsHandler(w http.ResponseWriter, r *http.Request) {
	groupBy := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("group_by")))
	if groupBy == "" {
		groupBy = usage.GroupByKey
	}

	// Usage disabled: answer 200 with enabled=false rather than an error, so the
	// panel can say "logging is off" instead of showing a failure.
	if !a.Config.Usage.Enabled {
		writeUsageJSON(w, usageResponse{
			Enabled:     false,
			GroupBy:     groupBy,
			Rows:        []usageRow{},
			GeneratedAt: time.Now().UTC(),
		})
		return
	}

	opts := usage.ReportOptions{Dir: a.Config.Usage.Dir, GroupBy: groupBy}
	if v := r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(usageDayLayout, v)
		if err != nil {
			http.Error(w, "invalid from (want YYYY-MM-DD)", http.StatusBadRequest)
			return
		}
		opts.From = t
	}
	if v := r.URL.Query().Get("to"); v != "" {
		t, err := time.Parse(usageDayLayout, v)
		if err != nil {
			http.Error(w, "invalid to (want YYYY-MM-DD)", http.StatusBadRequest)
			return
		}
		opts.To = t
	}

	report, err := usage.BuildReport(opts)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	rows := make([]usageRow, 0, len(report.Rows))
	for _, row := range report.Rows {
		rows = append(rows, usageRow{
			Name:             row.Name,
			Requests:         row.Requests,
			Errors:           row.Errors,
			PromptTokens:     row.PromptTokens,
			CompletionTokens: row.CompletionTokens,
			TotalTokens:      row.TotalTokens,
			AvgMS:            row.AvgMS(),
			Daily:            dailySeries(row.Daily),
		})
	}
	sortUsageRows(rows, r.URL.Query().Get("sort"), r.URL.Query().Get("dir"))
	if limit := parseUsageLimit(r.URL.Query().Get("limit")); limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}

	writeUsageJSON(w, usageResponse{
		Enabled:     true,
		GroupBy:     report.GroupBy,
		From:        report.From,
		To:          report.To,
		Rows:        rows,
		Totals:      usageRow{
			Name:             report.Totals.Name,
			Requests:         report.Totals.Requests,
			Errors:           report.Totals.Errors,
			PromptTokens:     report.Totals.PromptTokens,
			CompletionTokens: report.Totals.CompletionTokens,
			TotalTokens:      report.Totals.TotalTokens,
			AvgMS:            report.Totals.AvgMS(),
		},
		GeneratedAt: time.Now().UTC(),
	})
}

// usageDayLayout is the day format the usage API accepts and returns.
const usageDayLayout = "2006-01-02"

// usageResponse is the Usage panel's payload.
type usageResponse struct {
	GeneratedAt time.Time  `json:"generated_at"`
	GroupBy     string     `json:"group_by"`
	From        string     `json:"from"`
	To          string     `json:"to"`
	Rows        []usageRow `json:"rows"`
	Totals      usageRow   `json:"totals"`
	Enabled     bool       `json:"enabled"`
}

// usageRow is one grouped line: a consumer (group_by=key) or an endpoint
// (group_by=provider).
type usageRow struct {
	Name             string       `json:"name"`
	Daily            []usageDaily `json:"daily,omitempty"`
	Requests         int64        `json:"requests"`
	Errors           int64        `json:"errors"`
	PromptTokens     int64        `json:"prompt_tokens"`
	CompletionTokens int64        `json:"completion_tokens"`
	TotalTokens      int64        `json:"total_tokens"`
	AvgMS            int64        `json:"avg_ms"`
}

// usageDaily is one day of a row's series, for the sparkline.
type usageDaily struct {
	Day         string `json:"day"`
	TotalTokens int64  `json:"total_tokens"`
}

// dailySeries turns the map into a day-ordered slice; the chart needs a stable
// order and a missing day means zero, not a gap.
func dailySeries(daily map[string]int64) []usageDaily {
	if len(daily) == 0 {
		return nil
	}
	days := make([]string, 0, len(daily))
	for day := range daily {
		days = append(days, day)
	}
	sort.Strings(days)
	out := make([]usageDaily, 0, len(days))
	for _, day := range days {
		out = append(out, usageDaily{Day: day, TotalTokens: daily[day]})
	}
	return out
}

// sortUsageRows orders rows by the requested column. Unknown columns fall back
// to total tokens descending, which is what an operator wants by default: the
// biggest consumer first.
func sortUsageRows(rows []usageRow, key, dir string) {
	desc := !strings.EqualFold(dir, "asc")
	less := func(i, j int) bool { return rows[i].Name < rows[j].Name }
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "name":
		less = func(i, j int) bool { return rows[i].Name < rows[j].Name }
	case "requests":
		less = func(i, j int) bool { return rows[i].Requests < rows[j].Requests }
	case "errors":
		less = func(i, j int) bool { return rows[i].Errors < rows[j].Errors }
	case "prompt_tokens":
		less = func(i, j int) bool { return rows[i].PromptTokens < rows[j].PromptTokens }
	case "completion_tokens":
		less = func(i, j int) bool { return rows[i].CompletionTokens < rows[j].CompletionTokens }
	case "avg_ms":
		less = func(i, j int) bool { return rows[i].AvgMS < rows[j].AvgMS }
	default:
		less = func(i, j int) bool { return rows[i].TotalTokens < rows[j].TotalTokens }
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if desc {
			return less(j, i)
		}
		return less(i, j)
	})
}

// parseUsageLimit returns a positive row limit, or 0 for none.
func parseUsageLimit(raw string) int {
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// writeUsageJSON writes the payload with no-store: usage figures are per-tenant
// data and must not sit in a shared cache.
func writeUsageJSON(w http.ResponseWriter, payload usageResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(payload)
}
