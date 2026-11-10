package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock is a settable clock for rotation tests.
type testClock struct{ t time.Time }

func (c *testClock) Now() time.Time { return c.t }

func newTestRecorder(t *testing.T, clock *testClock, retention int) (Recorder, string) {
	t.Helper()
	dir := t.TempDir()
	rec, err := New(Options{
		Dir:           dir,
		Instance:      "test-instance",
		RetentionDays: retention,
		FlushInterval: time.Hour, // tests flush explicitly via Close
		Now:           clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rec, dir
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestRecorderWritesDayFile(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)}
	rec, dir := newTestRecorder(t, clock, 14)

	rec.Record(Record{Key: "nat", Model: "m1", Endpoint: "typhon", EndpointType: "vllm", Status: 200, PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, DurationMS: 1500})
	rec.Record(Record{Key: "ndinda", Model: "m2", Endpoint: "pegasus", EndpointType: "llamacpp", Status: 500, Stream: true, DurationMS: 250})

	if c := rec.Today("nat"); c.Requests != 1 || c.Tokens != 12 {
		t.Errorf("Today(nat) = %+v, want 1 request / 12 tokens", c)
	}
	if c := rec.Today("ndinda"); c.Requests != 1 || c.Tokens != 0 {
		t.Errorf("Today(ndinda) = %+v, want 1 request / 0 tokens", c)
	}

	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	path := filepath.Join(dir, "usage-2026-03-01.jsonl")
	lines := readLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %v", len(lines), lines)
	}

	var first Record
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("decode line: %v", err)
	}
	if first.Key != "nat" || first.Model != "m1" || first.Endpoint != "typhon" || first.EndpointType != "vllm" {
		t.Errorf("unexpected first record: %+v", first)
	}
	if first.Instance != "test-instance" {
		t.Errorf("instance = %q, want the recorder's own instance", first.Instance)
	}
	if first.TS.IsZero() {
		t.Error("timestamp was not stamped")
	}

	// 0600: the log names credentials and must not be group/world readable.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("day file mode = %o, want 600", perm)
	}
}

func TestRecorderRotatesAndSummarizes(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 3, 1, 23, 0, 0, 0, time.UTC)}
	rec, dir := newTestRecorder(t, clock, 14)

	rec.Record(Record{Key: "nat", Model: "m1", Endpoint: "typhon", Status: 200, PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, DurationMS: 1000})
	rec.Record(Record{Key: "nat", Model: "m1", Endpoint: "typhon", Status: 200, PromptTokens: 200, CompletionTokens: 20, TotalTokens: 220, DurationMS: 3000})

	// Cross midnight: the next record rotates and summarises the finished day.
	clock.t = time.Date(2026, 3, 2, 0, 5, 0, 0, time.UTC)
	rec.Record(Record{Key: "nat", Model: "m1", Endpoint: "typhon", Status: 200, TotalTokens: 7})

	if c := rec.Today("nat"); c.Requests != 1 || c.Tokens != 7 {
		t.Errorf("counters did not reset on rotation: %+v", c)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Two day files, one summary with a single aggregated row for day 1.
	if got := len(readLines(t, filepath.Join(dir, "usage-2026-03-01.jsonl"))); got != 2 {
		t.Errorf("day 1 lines = %d, want 2", got)
	}
	if got := len(readLines(t, filepath.Join(dir, "usage-2026-03-02.jsonl"))); got != 1 {
		t.Errorf("day 2 lines = %d, want 1", got)
	}

	rows := readSummaryRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("summary rows = %d, want 1: %+v", len(rows), rows)
	}
	row := rows[0]
	if row.Day != "2026-03-01" || row.Key != "nat" || row.Provider != "typhon" || row.Model != "m1" {
		t.Errorf("unexpected summary row: %+v", row)
	}
	if row.Requests != 2 || row.PromptTokens != 300 || row.CompletionTokens != 30 || row.TotalTokens != 330 || row.DurationMSSum != 4000 {
		t.Errorf("unexpected aggregation: %+v", row)
	}
	if _, err := os.Stat(filepath.Join(dir, markerDirName, "2026-03-01")); err != nil {
		t.Errorf("marker missing after rotation: %v", err)
	}
}

func readSummaryRows(t *testing.T, dir string) []SummaryRow {
	t.Helper()
	lines := readLines(t, filepath.Join(dir, summaryFileName))
	rows := make([]SummaryRow, 0, len(lines))
	for _, line := range lines {
		var row SummaryRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("decode summary line %q: %v", line, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestSummarizeDayIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	writeRawDay(t, dir, "2026-02-10", []Record{
		{Key: "nat", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 5},
		{Key: "nat", Model: "m", Endpoint: "e", Status: 502, TotalTokens: 6},
	})

	if err := SummarizeDay(dir, "2026-02-10", nil); err != nil {
		t.Fatalf("SummarizeDay: %v", err)
	}
	first, err := os.ReadFile(filepath.Join(dir, summaryFileName))
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}

	// The marker makes a second run a no-op, byte for byte.
	if err := SummarizeDay(dir, "2026-02-10", nil); err != nil {
		t.Fatalf("SummarizeDay (second): %v", err)
	}
	second, err := os.ReadFile(filepath.Join(dir, summaryFileName))
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("summary changed on a re-run:\nfirst:  %q\nsecond: %q", first, second)
	}

	rows := readSummaryRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].Requests != 2 || rows[0].Errors != 1 || rows[0].TotalTokens != 11 {
		t.Errorf("unexpected aggregation: %+v", rows[0])
	}
}

func TestSummarizeDaySkipsMissingFile(t *testing.T) {
	dir := t.TempDir()
	if err := SummarizeDay(dir, "2026-02-11", nil); err != nil {
		t.Fatalf("SummarizeDay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, summaryFileName)); !os.IsNotExist(err) {
		t.Errorf("summary file should not be created for a day with no requests")
	}
	if _, err := os.Stat(filepath.Join(dir, markerDirName, "2026-02-11")); !os.IsNotExist(err) {
		t.Errorf("marker should not be written for a day with no requests")
	}
}

func TestSummarizeDayToleratesTornLine(t *testing.T) {
	dir := t.TempDir()
	writeRawDay(t, dir, "2026-02-12", []Record{
		{Key: "nat", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 5},
	})
	// Simulate a crash mid-write: append a truncated JSON object.
	f, err := os.OpenFile(filepath.Join(dir, rawFileName("2026-02-12")), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(`{"ts":"2026-02-12T00:00:00Z","key":"nat","tot`); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.Close()

	if err := SummarizeDay(dir, "2026-02-12", nil); err != nil {
		t.Fatalf("SummarizeDay: %v", err)
	}
	rows := readSummaryRows(t, dir)
	if len(rows) != 1 || rows[0].Requests != 1 {
		t.Errorf("torn line should be skipped, got %+v", rows)
	}
}

func TestCatchUpSummarizesCompletedDaysOnly(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	writeRawDay(t, dir, "2026-02-18", []Record{{Key: "nat", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 3}})
	writeRawDay(t, dir, "2026-02-19", []Record{{Key: "nat", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 4}})
	writeRawDay(t, dir, "2026-02-20", []Record{{Key: "nat", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 5}})

	if err := CatchUp(dir, now, nil); err != nil {
		t.Fatalf("CatchUp: %v", err)
	}
	rows := readSummaryRows(t, dir)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (today is not summarised)", len(rows))
	}
	for _, row := range rows {
		if row.Day == "2026-02-20" {
			t.Errorf("today must not be summarised by CatchUp")
		}
	}

	// A second run must not duplicate anything.
	if err := CatchUp(dir, now, nil); err != nil {
		t.Fatalf("CatchUp (second): %v", err)
	}
	if got := len(readSummaryRows(t, dir)); got != 2 {
		t.Errorf("rows after re-run = %d, want 2", got)
	}
}

func TestSweepDeletesOnlyExpiredRawFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	writeRawDay(t, dir, "2026-02-01", []Record{{Key: "old", Model: "m", Endpoint: "e"}})
	writeRawDay(t, dir, "2026-02-18", []Record{{Key: "new", Model: "m", Endpoint: "e"}})
	if err := SummarizeDay(dir, "2026-02-01", nil); err != nil {
		t.Fatalf("SummarizeDay: %v", err)
	}

	Sweep(dir, 7, now, nil)

	if _, err := os.Stat(filepath.Join(dir, rawFileName("2026-02-01"))); !os.IsNotExist(err) {
		t.Error("expired raw file was not removed")
	}
	if _, err := os.Stat(filepath.Join(dir, rawFileName("2026-02-18"))); err != nil {
		t.Errorf("recent raw file was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, summaryFileName)); err != nil {
		t.Errorf("summary must never be swept: %v", err)
	}
}

func TestSweepDisabledKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	writeRawDay(t, dir, "2020-01-01", []Record{{Key: "old", Model: "m", Endpoint: "e"}})
	Sweep(dir, 0, time.Now(), nil)
	if _, err := os.Stat(filepath.Join(dir, rawFileName("2020-01-01"))); err != nil {
		t.Errorf("retention 0 must keep every file: %v", err)
	}
}

func TestRecorderConcurrentRecord(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)}
	rec, dir := newTestRecorder(t, clock, 14)

	const goroutines, perGoroutine = 8, 25
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				rec.Record(Record{Key: "k", Model: "m", Endpoint: "e", Status: 200, TotalTokens: 1})
			}
		}()
	}
	wg.Wait()
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := len(readLines(t, filepath.Join(dir, rawFileName("2026-03-01")))); got != goroutines*perGoroutine {
		t.Errorf("lines = %d, want %d", got, goroutines*perGoroutine)
	}
}

func TestRecordAfterCloseIsDropped(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)}
	rec, dir := newTestRecorder(t, clock, 14)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rec.Record(Record{Key: "late", Model: "m", Endpoint: "e"})
	if got := len(readLines(t, filepath.Join(dir, rawFileName("2026-03-01")))); got != 0 {
		t.Errorf("a record after Close was written: %d lines", got)
	}
}

// writeRawDay writes a day file directly, for tests that start from existing
// files rather than from the recorder.
func writeRawDay(t *testing.T, dir, day string, recs []Record) {
	t.Helper()
	var b strings.Builder
	for _, rec := range recs {
		if rec.TS.IsZero() {
			ts, err := time.Parse(dayLayout, day)
			if err != nil {
				t.Fatalf("parse day: %v", err)
			}
			rec.TS = ts
		}
		rec.Instance = "test-instance"
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, rawFileName(day)), []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write day file: %v", err)
	}
}
