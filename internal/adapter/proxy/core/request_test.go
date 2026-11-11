package core

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewProxyRequestCarriesContentLength pins the fix for a production routing
// bug: http.NewRequestWithContext only infers ContentLength for a few concrete
// reader types, so an inbound body that Olla had re-armed (NopCloser, MultiReader)
// went out with no length. The next hop saw ContentLength 0, skipped body
// inspection and dispatched the request model-lessly.
func TestNewProxyRequestCarriesContentLength(t *testing.T) {
	const body = `{"model":"m","messages":[]}`

	tests := []struct {
		name           string
		body           io.ReadCloser
		contentLength  int64
		transferEncode []string
		wantLength     int64
	}{
		{
			name:          "nopcloser body keeps its length",
			body:          io.NopCloser(strings.NewReader(body)),
			contentLength: int64(len(body)),
			wantLength:    int64(len(body)),
		},
		{
			name:          "chunked inbound stays chunked",
			body:          io.NopCloser(strings.NewReader(body)),
			contentLength: -1,
			transferEncode: []string{
				"chunked",
			},
			wantLength: -1,
		},
		{
			name:          "absent body stays zero",
			body:          http.NoBody,
			contentLength: 0,
			wantLength:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound := &http.Request{
				Method:           http.MethodPost,
				Body:             tt.body,
				ContentLength:    tt.contentLength,
				TransferEncoding: tt.transferEncode,
				Header:           make(http.Header),
			}

			outbound, err := NewProxyRequest(context.Background(), inbound, "http://backend/v1/chat/completions")
			require.NoError(t, err)
			assert.Equal(t, tt.wantLength, outbound.ContentLength)
			assert.Equal(t, tt.transferEncode, outbound.TransferEncoding)

			if tt.body != http.NoBody {
				got, err := io.ReadAll(outbound.Body)
				require.NoError(t, err)
				assert.Equal(t, body, string(got))
			}
		})
	}
}
