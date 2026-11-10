package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// dayLayout is the UTC day key used in file names, markers and summaries.
	dayLayout = "2006-01-02"
	// rawPrefix/rawSuffix name the per-day request log: usage-YYYY-MM-DD.jsonl
	rawPrefix = "usage-"
	rawSuffix = ".jsonl"
	// summaryFileName holds one line per (day, key, provider, model).
	summaryFileName = "usage-summary.jsonl"
	// markerDirName holds one empty file per summarised day.
	markerDirName = ".summarized"
	// maxLineBytes bounds a raw line; a request line is a few hundred bytes,
	// so this only guards against a corrupt file.
	maxLineBytes = 1 << 20
)

// SummaryRow is one aggregated line in usage-summary.jsonl: the durable,
// queryable shape of usage, independent of how long raw detail is retained.
type SummaryRow struct {
	Day              string `json:"day"`
	Instance         string `json:"instance"`
	Key              string `json:"key"`
	Provider         string `json:"provider"`
	ProviderType     string `json:"provider_type,omitempty"`
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	DurationMSSum    int64  `json:"duration_ms_sum"`
}

// groupKey is the aggregation key: the dimensions a report can group by.
type groupKey struct {
	key, provider, providerType, model string
}

// dayString formats a timestamp as the UTC day key.
func dayString(t time.Time) string { return t.UTC().Format(dayLayout) }

// rawFileName is the per-day request log's name.
func rawFileName(day string) string { return rawPrefix + day + rawSuffix }

// parseDayFileName extracts the day from a raw file name, reporting false for
// anything that is not a raw day file (usage-summary.jsonl in particular).
func parseDayFileName(name string) (string, bool) {
	if !strings.HasPrefix(name, rawPrefix) || !strings.HasSuffix(name, rawSuffix) {
		return "", false
	}
	day := strings.TrimSuffix(strings.TrimPrefix(name, rawPrefix), rawSuffix)
	if _, err := time.Parse(dayLayout, day); err != nil {
		return "", false
	}
	return day, true
}

// SummarizeDay aggregates one finished day's raw file into usage-summary.jsonl.
//
// Idempotent by marker: a day that already has a marker is skipped, so rotation
// and CatchUp can both call it. The marker is written after the summary lines,
// which means a crash in that window would append the day's rows a second time;
// readers dedupe on the full row key, keeping the last occurrence, so a re-run
// is safe in the presence of that window (and the duplicate is harmless).
func SummarizeDay(dir, day string, logger Logger) error {
	if _, err := time.Parse(dayLayout, day); err != nil {
		return fmt.Errorf("usage: invalid day %q: %w", day, err)
	}
	marker := filepath.Join(dir, markerDirName, day)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}

	rawPath := filepath.Join(dir, rawFileName(day))
	f, err := os.Open(rawPath)
	if err != nil {
		if os.IsNotExist(err) {
			// No requests that day: nothing to summarise, and no marker, so a
			// file that appears later (clock skew, backfill) is still picked up.
			return nil
		}
		return fmt.Errorf("usage: open %s: %w", rawPath, err)
	}
	defer f.Close()

	rows := make(map[groupKey]*SummaryRow)
	if err := aggregateRecords(f, day, func(rec Record) {
		gk := groupKey{key: rec.Key, provider: rec.Endpoint, providerType: rec.EndpointType, model: rec.Model}
		row := rows[gk]
		if row == nil {
			row = &SummaryRow{
				Day:          day,
				Instance:     rec.Instance,
				Key:          rec.Key,
				Provider:     rec.Endpoint,
				ProviderType: rec.EndpointType,
				Model:        rec.Model,
			}
			rows[gk] = row
		}
		row.Requests++
		if rec.Status >= 500 {
			row.Errors++
		}
		row.PromptTokens += int64(rec.PromptTokens)
		row.CompletionTokens += int64(rec.CompletionTokens)
		row.TotalTokens += int64(rec.TotalTokens)
		row.DurationMSSum += rec.DurationMS
	}); err != nil {
		return err
	}

	if len(rows) > 0 {
		out, err := os.OpenFile(filepath.Join(dir, summaryFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("usage: open summary: %w", err)
		}
		w := bufio.NewWriter(out)
		for _, row := range sortedRows(rows) {
			line, err := json.Marshal(row)
			if err != nil {
				out.Close()
				return fmt.Errorf("usage: encode summary row: %w", err)
			}
			if _, err := w.Write(append(line, '\n')); err != nil {
				out.Close()
				return fmt.Errorf("usage: write summary: %w", err)
			}
		}
		if err := w.Flush(); err != nil {
			out.Close()
			return fmt.Errorf("usage: flush summary: %w", err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("usage: close summary: %w", err)
		}
	}

	if err := os.MkdirAll(filepath.Join(dir, markerDirName), 0o700); err != nil {
		return fmt.Errorf("usage: create marker dir: %w", err)
	}
	if err := os.WriteFile(marker, []byte(day+"\n"), 0o600); err != nil {
		return fmt.Errorf("usage: write marker: %w", err)
	}
	if logger != nil {
		logger.Info("usage: summarised day", "day", day, "rows", len(rows))
	}
	return nil
}

// CatchUp summarises every completed day file that has no marker yet: the
// process was down across midnight, or the files predate the summary feature.
func CatchUp(dir string, now time.Time, logger Logger) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("usage: read dir %s: %w", dir, err)
	}
	today := dayString(now)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseDayFileName(e.Name())
		if !ok || day >= today {
			continue
		}
		if err := SummarizeDay(dir, day, logger); err != nil {
			return err
		}
	}
	return nil
}

// Sweep deletes raw day files older than retentionDays. Summaries are never
// deleted: they are the durable record. A zero or negative retention keeps
// everything.
func Sweep(dir string, retentionDays int, now time.Time, logger Logger) {
	if retentionDays <= 0 {
		return
	}
	cutoff := dayString(now.AddDate(0, 0, -retentionDays))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseDayFileName(e.Name())
		if !ok || day >= cutoff {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := os.Remove(path); err != nil {
			if logger != nil {
				logger.Warn("usage: could not remove expired day file", "path", path, "error", err)
			}
			continue
		}
		if logger != nil {
			logger.Info("usage: removed expired day file", "day", day)
		}
	}
}

// aggregateRecords decodes a raw JSONL stream, skipping blank and malformed
// lines (a torn final line is expected after a crash). The day is used only to
// fill in a missing timestamp so a hand-edited line cannot move a row to
// another day.
func aggregateRecords(r io.Reader, day string, fn func(Record)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec.TS.IsZero() {
			if t, err := time.Parse(dayLayout, day); err == nil {
				rec.TS = t
			}
		}
		fn(rec)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("usage: read day file: %w", err)
	}
	return nil
}

// sortedRows returns the aggregated rows in a deterministic order, so repeated
// summarisation of the same day produces byte-identical output.
func sortedRows(rows map[groupKey]*SummaryRow) []*SummaryRow {
	out := make([]*SummaryRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.ProviderType != b.ProviderType {
			return a.ProviderType < b.ProviderType
		}
		return a.Model < b.Model
	})
	return out
}
