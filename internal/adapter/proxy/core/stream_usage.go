package core

import (
	"encoding/json"
	"strings"
)

// OpenAIStreamingPath reports whether path is an OpenAI-compatible streaming
// endpoint, i.e. one where stream_options is meaningful. The Anthropic
// translator's passthrough route forwards the client's body verbatim and must
// not receive an OpenAI-only field.
func OpenAIStreamingPath(path string) bool {
	switch {
	case strings.HasSuffix(path, "/v1/chat/completions"),
		strings.HasSuffix(path, "/v1/completions"):
		return true
	}
	return false
}

// StreamsRequest reports whether a JSON request body asks for a streamed
// response. It is the request-side signal the usage log records, which is
// distinct from the response-side streaming mode used to decide flushing.
func StreamsRequest(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return false
	}
	raw, ok := fields["stream"]
	if !ok {
		return false
	}
	var stream bool
	if err := json.Unmarshal(raw, &stream); err != nil {
		return false
	}
	return stream
}

// EnsureStreamUsage makes a streaming request ask for a usage chunk.
//
// OpenAI-compatible backends only report prompt/completion token counts in a
// stream when the request carries stream_options.include_usage=true. vLLM and
// llama.cpp both honour the flag; without it the final usage chunk is simply
// absent, so usage accounting would silently record zero tokens for every
// streamed request - the common case for an agent client.
//
// The body is only rewritten when it is a JSON object that asks for
// stream=true. Everything else (non-JSON bodies, /completion-style native
// payloads, requests that already set the flag, and a stream_options value that
// is not an object) is returned unchanged, so this cannot corrupt a request it
// does not understand.
//
// Byte formatting is not preserved: the top-level fields are re-marshalled from
// their raw values (so values keep their exact encoding) with keys sorted. The
// alternative - splicing into an arbitrary JSON object - would have to find the
// right closing brace of a possibly-nested stream_options value, which is more
// fragile than the formatting cost is worth.
func EnsureStreamUsage(body []byte) []byte {
	if len(body) == 0 {
		return body
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}

	streamRaw, ok := fields["stream"]
	if !ok {
		return body
	}
	var stream bool
	if err := json.Unmarshal(streamRaw, &stream); err != nil || !stream {
		return body
	}

	if existing, ok := fields["stream_options"]; ok {
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(existing, &opts); err != nil {
			// Not an object (a string, a number, ...). Leave it alone rather
			// than guessing: a backend that rejects it will say so.
			return body
		}
		if opts == nil {
			// "stream_options": null decodes to a nil map with no error. Treat
			// it as "no options set" and replace it with the flag.
			fields["stream_options"] = json.RawMessage(`{"include_usage":true}`)
			out, err := json.Marshal(fields)
			if err != nil {
				return body
			}
			return out
		}
		// Overwrite rather than respect an explicit setting: a client that sends
		// include_usage:false would suppress the usage chunk and so evade a
		// token quota, which is a bound this proxy advertises.
		opts["include_usage"] = json.RawMessage("true")
		merged, err := json.Marshal(opts)
		if err != nil {
			return body
		}
		fields["stream_options"] = merged
	} else {
		fields["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}

	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}
