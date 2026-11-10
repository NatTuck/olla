package core

import (
	"encoding/json"
	"testing"
)

// decode is a helper that fails the test on invalid JSON.
func decode(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("result is not a JSON object: %v\n%s", err, body)
	}
	return out
}

func TestEnsureStreamUsageInjectsForStreamingRequests(t *testing.T) {
	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	got := EnsureStreamUsage(body)
	fields := decode(t, got)

	var opts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	if raw, ok := fields["stream_options"]; !ok {
		t.Fatalf("stream_options was not added: %s", got)
	} else if err := json.Unmarshal(raw, &opts); err != nil {
		t.Fatalf("stream_options is not an object: %v", err)
	} else if !opts.IncludeUsage {
		t.Errorf("include_usage was not set: %s", got)
	}

	// The rest of the request must be untouched.
	var model string
	if err := json.Unmarshal(fields["model"], &model); err != nil || model != "m" {
		t.Errorf("model changed: %s", got)
	}
	var stream bool
	if err := json.Unmarshal(fields["stream"], &stream); err != nil || !stream {
		t.Errorf("stream changed: %s", got)
	}
}

func TestEnsureStreamUsageAddsToExistingOptions(t *testing.T) {
	body := []byte(`{"stream":true,"stream_options":{"foo":1}}`)
	fields := decode(t, EnsureStreamUsage(body))

	var opts map[string]json.RawMessage
	if err := json.Unmarshal(fields["stream_options"], &opts); err != nil {
		t.Fatalf("stream_options: %v", err)
	}
	if _, ok := opts["include_usage"]; !ok {
		t.Errorf("include_usage not merged into existing options: %s", fields["stream_options"])
	}
	if _, ok := opts["foo"]; !ok {
		t.Errorf("existing option dropped: %s", fields["stream_options"])
	}
}

func TestEnsureStreamUsageForcesTheFlag(t *testing.T) {
	// A client that sends include_usage:false would suppress the usage chunk and
	// so evade a token quota, so the flag is forced on rather than respected.
	body := []byte(`{"stream":true,"stream_options":{"include_usage":false}}`)
	fields := decode(t, EnsureStreamUsage(body))
	var opts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	if err := json.Unmarshal(fields["stream_options"], &opts); err != nil {
		t.Fatalf("stream_options: %v", err)
	}
	if !opts.IncludeUsage {
		t.Errorf("include_usage:false was preserved: %s", fields["stream_options"])
	}

	// Already true: left alone.
	body = []byte(`{"stream":true,"stream_options":{"include_usage":true}}`)
	if got := EnsureStreamUsage(body); string(got) != string(body) {
		t.Errorf("an already-true flag was rewritten:\n got: %s\nwant: %s", got, body)
	}
}

func TestOpenAIStreamingPath(t *testing.T) {
	for _, path := range []string{
		"/olla/proxy/v1/chat/completions",
		"/olla/vllm/v1/chat/completions",
		"/olla/openai/v1/completions",
	} {
		if !OpenAIStreamingPath(path) {
			t.Errorf("%s should be treated as an OpenAI streaming path", path)
		}
	}
	for _, path := range []string{
		"/olla/anthropic/v1/messages",
		"/olla/anthropic/v1/messages/count_tokens",
		"/olla/ollama/api/generate",
		"/olla/proxy/v1/embeddings",
	} {
		if OpenAIStreamingPath(path) {
			t.Errorf("%s must not get stream_options injected", path)
		}
	}
}

func TestEnsureStreamUsageReplacesNullOptions(t *testing.T) {
	body := []byte(`{"stream":true,"stream_options":null}`)
	fields := decode(t, EnsureStreamUsage(body))

	var opts map[string]json.RawMessage
	if err := json.Unmarshal(fields["stream_options"], &opts); err != nil {
		t.Fatalf("stream_options: %v", err)
	}
	if _, ok := opts["include_usage"]; !ok {
		t.Errorf("null stream_options was not replaced: %s", fields["stream_options"])
	}
}

func TestEnsureStreamUsageLeavesNonStreamingAlone(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`{"model":"m","messages":[]}`),             // no stream field
		[]byte(`{"stream":false}`),                        // explicit false
		[]byte(`{"stream":"true"}`),                       // not a bool
		[]byte(`{"stream":null}`),                         // null
		[]byte(`{"stream":true,"stream_options":"nope"}`), // non-object options
		[]byte(`[{"stream":true}]`),                       // not an object
		[]byte(`not json`),                                // not JSON
		[]byte(``),                                        // empty
	} {
		got := EnsureStreamUsage(body)
		if string(got) != string(body) {
			t.Errorf("body was rewritten:\n got: %q\nwant: %q", got, body)
		}
	}
}

func TestEnsureStreamUsagePreservesLargeNumbers(t *testing.T) {
	body := []byte(`{"stream":true,"seed":4294967295,"temperature":0.949999988079071}`)
	fields := decode(t, EnsureStreamUsage(body))

	if string(fields["seed"]) != "4294967295" {
		t.Errorf("seed lost precision: %s", fields["seed"])
	}
	if string(fields["temperature"]) != "0.949999988079071" {
		t.Errorf("temperature changed: %s", fields["temperature"])
	}
}

func TestStreamsRequest(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"stream":true}`, true},
		{`{"stream":false}`, false},
		{`{"model":"m"}`, false},
		{`{"stream":"true"}`, false},
		{`{"stream":null}`, false},
		{`not json`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := StreamsRequest([]byte(c.body)); got != c.want {
			t.Errorf("StreamsRequest(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}
