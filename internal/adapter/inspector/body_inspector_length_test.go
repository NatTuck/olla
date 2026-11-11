package inspector

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// TestBodyInspector_UnknownLengthBodyKeepsModel covers the hop-to-hop case that
// broke production routing: the previous Olla sent a body with no Content-Length
// (0 on the wire), and gating inspection on ContentLength skipped the model, so
// the request was dispatched to any compatible endpoint instead of the one
// serving the requested model.
func TestBodyInspector_UnknownLengthBodyKeepsModel(t *testing.T) {
	logCfg := &logger.Config{Level: "debug", PrettyLogs: false}
	log, _, err := logger.New(logCfg)
	require.NoError(t, err)
	inspector, err := NewBodyInspector(&mockStyledLogger{underlying: log})
	require.NoError(t, err)

	body := `{"model":"realderpz/Swift-1.5-Qwen3.8-27B-FP8","messages":[{"role":"user","content":"hi"}]}`

	tests := []struct {
		name          string
		contentLength int64
	}{
		{name: "unknown length (0)", contentLength: 0},
		{name: "chunked (-1)", contentLength: -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &http.Request{
				Body:          io.NopCloser(bytes.NewReader([]byte(body))),
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				ContentLength: tt.contentLength,
			}
			profile := domain.NewRequestProfile("/v1/chat/completions")

			require.NoError(t, inspector.Inspect(context.Background(), req, profile))
			assert.Equal(t, "realderpz/swift-1.5-qwen3.8-27b-fp8", profile.ModelName)

			// The body must still be readable in full downstream.
			restored, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			assert.Equal(t, body, string(restored))
		})
	}
}
