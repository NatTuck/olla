package metrics

import (
	"testing"
)

func TestDocumentOfPlainJSON(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":5}}`)
	if got := documentOf(body); string(got) != string(body) {
		t.Errorf("plain JSON was rewritten: %q", got)
	}
}

func TestDocumentOfSSETail(t *testing.T) {
	// The shape a streamed response leaves in the rolling tail: two events, the
	// usage event second-to-last, then the sentinel.
	body := []byte("data: {\"choices\":[{\"delta\":{}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n" +
		"data: [DONE]\n\n")

	got := documentOf(body)
	want := `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	if string(got) != want {
		t.Errorf("documentOf(SSE) = %q, want %q", got, want)
	}
}

func TestDocumentOfSSEWithoutJSONPayload(t *testing.T) {
	body := []byte("data: [DONE]\n\n")
	// No parseable payload: return the original so the caller's gjson parse
	// fails the same way it did before, rather than silently using nil.
	if got := documentOf(body); string(got) != string(body) {
		t.Errorf("documentOf = %q, want the original buffer", got)
	}
}

func TestLastSSEPayloadSkipsInvalidLines(t *testing.T) {
	body := []byte(": keep-alive\n" +
		"event: message\n" +
		"data: not-json\n" +
		"data: {\"usage\":{\"total_tokens\":1}}\n" +
		"data: {\"usage\":{\"total_tokens\":2}}\n")
	got := lastSSEPayload(body)
	want := `{"usage":{"total_tokens":2}}`
	if string(got) != want {
		t.Errorf("lastSSEPayload = %q, want %q", got, want)
	}
}

func TestLastSSEPayloadEmpty(t *testing.T) {
	if got := lastSSEPayload([]byte("event: ping\n")); got != nil {
		t.Errorf("lastSSEPayload = %q, want nil", got)
	}
}

func TestDocumentOfEmpty(t *testing.T) {
	if got := documentOf(nil); got != nil {
		t.Errorf("documentOf(nil) = %q", got)
	}
}
