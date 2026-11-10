package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildReportGroupsByKeyAndProvider(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	// Two completed days of summaries, plus today's raw file (not yet summarised).
	writeSummary(t, dir, []SummaryRow{
		{Day: "2026-04-08", Key: "nat", Provider: "typhon", ProviderType: "vllm", Model: "m1", Requests: 2, PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, DurationMSSum: 2000},
		{Day: "2026-04-08", Key: "ndinda", Provider: "pegasus", ProviderType: "llamacpp", Model: "m2", Requests: 1, PromptTokens: 50, CompletionTokens: 5, TotalTokens: 55, DurationMSSum: 500},
		{Day: "2026-04-09", Key: "nat", Provider: "typhon", ProviderType: "vllm", Model: "m1", Requests: 3, PromptTokens: 300, CompletionTokens: 30, TotalTokens: 330, DurationMSSum: 3000},
	})
	writeRawDay(t, dir, "2026-04-10", []Record{
		{Key: "nat", Model: "m1", Endpoint: "typhon", EndpointType: "vllm", Status: 200, TotalTokens: 11, DurationMS: 100},
		{Key: "nat", Model: "m1", Endpoint: "typhon", EndpointType: "vllm", Status: 500, TotalTokens: 22, DurationMS: 300},
	})

	byKey, err := BuildReport(ReportOptions{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if byKey.GroupBy != GroupByKey || byKey.From != "2026-04-04" || byKey.To != "2026-04-10" {
		t.Errorf("unexpected report header: %+v", byKey)
	}
	if len(byKey.Rows) != 2 {
		t.Fatalf("rows = %d, want 2: %+v", len(byKey.Rows), byKey.Rows)
	}
	// Sorted by total tokens desc: nat (110+330+11+22) then ndinda (55).
	if byKey.Rows[0].Name != "nat" || byKey.Rows[0].TotalTokens != 473 {
		t.Errorf("first row = %+v, want nat with 473 tokens", byKey.Rows[0])
	}
	if byKey.Rows[0].Requests != 7 || byKey.Rows[0].Errors != 1 {
		t.Errorf("nat requests/errors = %d/%d, want 7/1", byKey.Rows[0].Requests, byKey.Rows[0].Errors)
	}
	if byKey.Rows[0].Daily["2026-04-10"] != 33 {
		t.Errorf("today's raw tokens were not folded in: %+v", byKey.Rows[0].Daily)
	}
	if byKey.Rows[1].Name != "ndinda" || byKey.Rows[1].TotalTokens != 55 {
		t.Errorf("second row = %+v", byKey.Rows[1])
	}
	if byKey.Totals.TotalTokens != 528 || byKey.Totals.Requests != 8 {
		t.Errorf("totals = %+v, want 8 requests / 528 tokens", byKey.Totals)
	}

	byProvider, err := BuildReport(ReportOptions{Dir: dir, GroupBy: GroupByProvider, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("BuildReport (provider): %v", err)
	}
	if len(byProvider.Rows) != 2 {
		t.Fatalf("provider rows = %d, want 2", len(byProvider.Rows))
	}
	if byProvider.Rows[0].Name != "typhon" || byProvider.Rows[0].TotalTokens != 473 {
		t.Errorf("provider grouping first row = %+v", byProvider.Rows[0])
	}
	if byProvider.Rows[1].Name != "pegasus" {
		t.Errorf("provider grouping second row = %+v", byProvider.Rows[1])
	}
}

func TestBuildReportRangeFiltersAndSkipsSummarisedToday(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	writeSummary(t, dir, []SummaryRow{
		{Day: "2026-04-01", Key: "old", Provider: "e", Model: "m", Requests: 1, TotalTokens: 1000},
		{Day: "2026-04-09", Key: "recent", Provider: "e", Model: "m", Requests: 1, TotalTokens: 10},
		{Day: "2026-04-10", Key: "recent", Provider: "e", Model: "m", Requests: 1, TotalTokens: 1},
	})
	// Today is already summarised, so the raw file must not be counted twice.
	writeRawDay(t, dir, "2026-04-10", []Record{{Key: "recent", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 1}})
	if err := os.MkdirAll(filepath.Join(dir, markerDirName), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, markerDirName, "2026-04-10"), []byte("2026-04-10\n"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	report, err := BuildReport(ReportOptions{
		Dir:  dir,
		From: time.Date(2026, 4, 9, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC),
		Now:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if len(report.Rows) != 1 || report.Rows[0].Name != "recent" {
		t.Fatalf("rows = %+v, want only 'recent'", report.Rows)
	}
	if report.Rows[0].TotalTokens != 11 {
		t.Errorf("tokens = %d, want 11 (summary only, raw not double counted)", report.Rows[0].TotalTokens)
	}
}

func TestBuildReportDedupesRepeatedSummaryRows(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	row := SummaryRow{Day: "2026-04-09", Key: "nat", Provider: "e", Model: "m", Requests: 2, TotalTokens: 20}
	writeSummary(t, dir, []SummaryRow{row, row}) // interrupted summarise appended twice

	report, err := BuildReport(ReportOptions{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if len(report.Rows) != 1 || report.Rows[0].TotalTokens != 20 {
		t.Errorf("duplicate summary rows were double counted: %+v", report.Rows)
	}
}

func TestBuildReportUnattributed(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	writeRawDay(t, dir, "2026-04-10", []Record{{Model: "m", Endpoint: "e", Status: 200, TotalTokens: 5}})

	report, err := BuildReport(ReportOptions{Dir: dir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if len(report.Rows) != 1 || report.Rows[0].Name != unattributed {
		t.Errorf("rows = %+v, want one %q row", report.Rows, unattributed)
	}
}

func TestBuildReportRejectsUnknownGroupBy(t *testing.T) {
	if _, err := BuildReport(ReportOptions{Dir: t.TempDir(), GroupBy: "model"}); err == nil {
		t.Fatal("expected an error for an unknown group_by")
	}
}

func TestFormatTable(t *testing.T) {
	report := Report{
		GroupBy: GroupByKey, From: "2026-04-01", To: "2026-04-02",
		Rows:   []ReportRow{{Name: "nat", Requests: 2, PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, DurationMSSum: 2000}},
		Totals: ReportRow{Name: "total", Requests: 2, PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, DurationMSSum: 2000},
	}
	out := FormatTable(report)
	for _, want := range []string{"KEY", "nat", "total", "2026-04-01..2026-04-02"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
	if got := FormatTable(Report{GroupBy: GroupByKey, From: "a", To: "b"}); !strings.Contains(got, "no usage") {
		t.Errorf("empty report should say so:\n%s", got)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate(short) = %q", got)
	}
	if got := truncate("abcdefghij", 5); got != "abcd…" {
		t.Errorf("truncate(long) = %q", got)
	}
}

// writeSummary appends rows to usage-summary.jsonl.
func writeSummary(t *testing.T, dir string, rows []SummaryRow) {
	t.Helper()
	var b strings.Builder
	for _, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal summary: %v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, summaryFileName), []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write summary: %v", err)
	}
}
