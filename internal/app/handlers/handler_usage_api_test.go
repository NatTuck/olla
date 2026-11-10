package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
)

// usageTestApp builds an Application whose usage log points at dir.
func usageTestApp(t *testing.T, dir string, enabled bool) *Application {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Usage.Enabled = enabled
	cfg.Usage.Dir = dir
	return &Application{Config: cfg}
}

// writeUsageDay writes a raw day file directly.
func writeUsageDay(t *testing.T, dir, day string, lines []string) {
	t.Helper()
	body := ""
	for _, line := range lines {
		body += line + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "usage-"+day+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatalf("write day file: %v", err)
	}
}

// decodeUsageResponse decodes the handler's payload.
func decodeUsageResponse(t *testing.T, rec *httptest.ResponseRecorder) usageResponse {
	t.Helper()
	var out usageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v\n%s", err, rec.Body.String())
	}
	return out
}

func TestUsageStatsDisabled(t *testing.T) {
	app := usageTestApp(t, t.TempDir(), false)
	rec := httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	got := decodeUsageResponse(t, rec)
	if got.Enabled {
		t.Error("enabled = true for a disabled usage log")
	}
	if len(got.Rows) != 0 {
		t.Errorf("rows = %d, want 0", len(got.Rows))
	}
}

func TestUsageStatsGroupsByKeyAndProvider(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().UTC().Format(usageDayLayout)
	writeUsageDay(t, dir, day, []string{
		`{"ts":"` + day + `T10:00:00Z","instance":"t","key":"nat","model":"m1","endpoint":"typhon","endpoint_type":"vllm","status":200,"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"duration_ms":1000}`,
		`{"ts":"` + day + `T10:01:00Z","instance":"t","key":"nat","model":"m1","endpoint":"typhon","endpoint_type":"vllm","status":500,"prompt_tokens":50,"completion_tokens":5,"total_tokens":55,"duration_ms":3000}`,
		`{"ts":"` + day + `T10:02:00Z","instance":"t","key":"ndinda","model":"m2","endpoint":"pegasus","endpoint_type":"llamacpp","status":200,"prompt_tokens":10,"completion_tokens":1,"total_tokens":11,"duration_ms":500}`,
	})
	app := usageTestApp(t, dir, true)

	rec := httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage?group_by=key", nil))
	byKey := decodeUsageResponse(t, rec)
	if !byKey.Enabled || len(byKey.Rows) != 2 {
		t.Fatalf("by key: enabled=%v rows=%d, want true/2", byKey.Enabled, len(byKey.Rows))
	}
	// Default order is total tokens desc.
	if byKey.Rows[0].Name != "nat" || byKey.Rows[0].TotalTokens != 165 {
		t.Errorf("first row = %+v, want nat/165", byKey.Rows[0])
	}
	if byKey.Rows[0].Requests != 2 || byKey.Rows[0].Errors != 1 || byKey.Rows[0].AvgMS != 2000 {
		t.Errorf("nat aggregates = %+v", byKey.Rows[0])
	}
	if len(byKey.Rows[0].Daily) != 1 || byKey.Rows[0].Daily[0].Day != day || byKey.Rows[0].Daily[0].TotalTokens != 165 {
		t.Errorf("daily series = %+v", byKey.Rows[0].Daily)
	}
	if byKey.Totals.TotalTokens != 176 {
		t.Errorf("totals = %+v", byKey.Totals)
	}

	rec = httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage?group_by=provider", nil))
	byProvider := decodeUsageResponse(t, rec)
	if len(byProvider.Rows) != 2 || byProvider.Rows[0].Name != "typhon" {
		t.Fatalf("by provider rows = %+v", byProvider.Rows)
	}
}

func TestUsageStatsSortingAndLimit(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().UTC().Format(usageDayLayout)
	writeUsageDay(t, dir, day, []string{
		`{"ts":"` + day + `T10:00:00Z","key":"a","endpoint":"e","status":200,"total_tokens":10}`,
		`{"ts":"` + day + `T10:01:00Z","key":"b","endpoint":"e","status":200,"total_tokens":30}`,
		`{"ts":"` + day + `T10:02:00Z","key":"c","endpoint":"e","status":200,"total_tokens":20}`,
	})
	app := usageTestApp(t, dir, true)

	rec := httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage?sort=name&dir=asc", nil))
	got := decodeUsageResponse(t, rec)
	if len(got.Rows) != 3 || got.Rows[0].Name != "a" || got.Rows[2].Name != "c" {
		t.Errorf("name asc order = %+v", got.Rows)
	}

	rec = httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage?sort=total_tokens&dir=desc&limit=2", nil))
	got = decodeUsageResponse(t, rec)
	if len(got.Rows) != 2 || got.Rows[0].Name != "b" {
		t.Errorf("limit 2 desc = %+v", got.Rows)
	}
}

func TestUsageStatsRejectsBadDates(t *testing.T) {
	app := usageTestApp(t, t.TempDir(), true)
	for _, q := range []string{"from=yesterday", "to=2026-13-01"} {
		rec := httptest.NewRecorder()
		app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage?"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, rec.Code)
		}
	}
}

func TestUsageStatsNoStore(t *testing.T) {
	app := usageTestApp(t, t.TempDir(), true)
	rec := httptest.NewRecorder()
	app.usageStatsHandler(rec, httptest.NewRequest(http.MethodGet, "/internal/stats/usage", nil))
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
}
