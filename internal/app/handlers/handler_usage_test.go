package handlers

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/thushan/olla/internal/adapter/usage"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// fakeUsageRecorder captures records so a test can assert what the handler
// reported without touching the filesystem.
type fakeUsageRecorder struct {
	records []usage.Record
}

func (f *fakeUsageRecorder) Record(r usage.Record)       { f.records = append(f.records, r) }
func (f *fakeUsageRecorder) Today(string) usage.Counters { return usage.Counters{} }
func (f *fakeUsageRecorder) Flush() error                { return nil }
func (f *fakeUsageRecorder) Close() error                { return nil }

// usageTestRequest builds the minimal proxyRequest logRequestResult needs.
func usageTestRequest(key string) *proxyRequest {
	return &proxyRequest{
		stats: &ports.RequestStats{
			RequestID:    "req-1",
			StartTime:    time.Now().Add(-2 * time.Second),
			EndTime:      time.Now(),
			EndpointName: "typhon-8003",
			EndpointType: "vllm",
			ProviderMetrics: &domain.ProviderMetrics{
				InputTokens:  120,
				OutputTokens: 8,
				TotalTokens:  128,
			},
		},
		requestLogger: &mockStyledLogger{},
		model:         "default-model",
		keyName:       key,
	}
}

func TestLogRequestResultRecordsUsageOnSuccess(t *testing.T) {
	rec := &fakeUsageRecorder{}
	app := &Application{usageRecorder: rec}
	pr := usageTestRequest("nat")
	pr.upstreamStatus = http.StatusOK
	pr.isStreaming = true

	app.logRequestResult(pr, nil)

	if len(rec.records) != 1 {
		t.Fatalf("records = %d, want 1", len(rec.records))
	}
	got := rec.records[0]
	if got.Key != "nat" || got.Model != "default-model" || got.Endpoint != "typhon-8003" || got.EndpointType != "vllm" {
		t.Errorf("unexpected identity fields: %+v", got)
	}
	if got.Status != http.StatusOK || !got.Stream {
		t.Errorf("status/stream = %d/%v, want 200/true", got.Status, got.Stream)
	}
	if got.PromptTokens != 120 || got.CompletionTokens != 8 || got.TotalTokens != 128 {
		t.Errorf("token fields not copied from ProviderMetrics: %+v", got)
	}
	if got.RequestID != "req-1" {
		t.Errorf("request id = %q", got.RequestID)
	}
	if got.DurationMS < 1000 {
		t.Errorf("duration = %d ms, want >= 1000", got.DurationMS)
	}
}

func TestLogRequestResultRecordsUsageOnError(t *testing.T) {
	rec := &fakeUsageRecorder{}
	app := &Application{usageRecorder: rec}
	pr := usageTestRequest("nat")
	pr.upstreamStatus = http.StatusBadGateway

	app.logRequestResult(pr, errors.New("backend exploded"))

	if len(rec.records) != 1 {
		t.Fatalf("records = %d, want 1 (a failed request still consumed tokens)", len(rec.records))
	}
	if rec.records[0].Status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.records[0].Status)
	}
}

func TestLogRequestResultDefaultsStatusWhenUnknown(t *testing.T) {
	rec := &fakeUsageRecorder{}
	app := &Application{usageRecorder: rec}

	ok := usageTestRequest("")
	app.logRequestResult(ok, nil)
	if got := rec.records[0].Status; got != http.StatusOK {
		t.Errorf("success without an upstream status = %d, want 200", got)
	}

	failed := usageTestRequest("")
	failed.hadError = true
	app.logRequestResult(failed, errors.New("connection refused"))
	if got := rec.records[1].Status; got != http.StatusBadGateway {
		t.Errorf("failure without an upstream status = %d, want 502", got)
	}
	if rec.records[1].Key != "" {
		t.Errorf("unauthenticated request key = %q, want empty (unattributed)", rec.records[1].Key)
	}
}

func TestLogRequestResultWithoutRecorderIsSafe(t *testing.T) {
	// Usage disabled: the nil recorder must not panic or log.
	app := &Application{}
	app.logRequestResult(usageTestRequest("nat"), nil)
}
