package core

import (
	"context"
	"net/http"
)

// NewProxyRequest builds the outbound request for a proxied call, carrying the
// inbound body framing across the hop.
//
// http.NewRequestWithContext only infers ContentLength for a handful of concrete
// reader types (*bytes.Buffer, *bytes.Reader, *strings.Reader). By the time the
// outbound request is built, Olla has usually re-armed the body as an
// io.NopCloser, a MultiReader (the inspector) or a readCloser, so the length
// comes back as zero and the request goes out without one. The next hop then
// sees ContentLength == 0, its body inspector skips the body, and the request is
// routed model-lessly - which is how a request for one model landed on a
// different backend, with a cold prefix cache, in production.
func NewProxyRequest(ctx context.Context, r *http.Request, targetURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, targetURL, r.Body)
	if err != nil {
		return nil, err
	}

	// The inbound request is authoritative: the retry handler re-arms Body and
	// sets ContentLength to match, and a chunked inbound request carries -1,
	// which keeps chunked framing on the way out.
	if req.ContentLength != r.ContentLength {
		req.ContentLength = r.ContentLength
	}
	// Copy rather than share: the transport may append to the slice, and the
	// inbound request must not be mutated after it has been dispatched.
	if len(r.TransferEncoding) > 0 {
		req.TransferEncoding = append([]string(nil), r.TransferEncoding...)
	}
	return req, nil
}
