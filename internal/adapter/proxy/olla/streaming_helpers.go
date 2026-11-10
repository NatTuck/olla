package olla

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/logger"
)

// streamState manages the state during streaming
type streamState struct {
	disconnectTime       time.Time
	totalBytes           int
	bytesAfterDisconnect int
	// lastChunkLen/lastChunkBuf hold a rolling tail of the response body for
	// metrics extraction. Keeping only the final read was wrong for streamed
	// responses: the usage event arrives near the end, but a separate [DONE]
	// write is frequently the last read on its own, so the usage chunk was
	// dropped and token counts came back as zero. Sherpa already keeps a
	// rolling 8 KiB tail for exactly this reason.
	lastChunkLen       int
	lastChunkBuf       [8192]byte
	clientDisconnected bool
}

// tail returns the rolling response tail for metrics extraction.
func (s *streamState) tail() []byte { return s.lastChunkBuf[:s.lastChunkLen] }

// appendTail appends p to the rolling tail, keeping at most the last
// len(lastChunkBuf) bytes. Allocation-free: the fixed buffer is shifted in
// place, so a long stream costs no GC pressure.
func (s *streamState) appendTail(p []byte) {
	max := len(s.lastChunkBuf)
	if len(p) >= max {
		copy(s.lastChunkBuf[:], p[len(p)-max:])
		s.lastChunkLen = max
		return
	}
	if s.lastChunkLen+len(p) > max {
		drop := s.lastChunkLen + len(p) - max
		copy(s.lastChunkBuf[:], s.lastChunkBuf[drop:s.lastChunkLen])
		s.lastChunkLen = max - len(p)
	}
	copy(s.lastChunkBuf[s.lastChunkLen:], p)
	s.lastChunkLen += len(p)
}

// handleClientDisconnect processes client disconnection during streaming
func (s *Service) handleClientDisconnect(state *streamState, rlog logger.StyledLogger) {
	if !state.clientDisconnected {
		state.clientDisconnected = true
		state.disconnectTime = time.Now()
		rlog.Debug("client disconnected during streaming", "bytes_sent", state.totalBytes)

		// Publish client disconnect event
		s.PublishEvent(core.ProxyEvent{
			Type: core.EventTypeClientDisconnect,
			Metadata: core.ProxyEventMetadata{
				BytesSent: int64(state.totalBytes),
			},
		})
	}
}

// writeStreamData writes data to the response and handles flushing
func writeStreamData(w http.ResponseWriter, data []byte, isStreaming bool, rc *http.ResponseController) (int, error) {
	written, err := w.Write(data)
	if err != nil {
		return written, err
	}

	// Force data out for real-time streaming
	// ResponseController provides better error handling than direct Flusher interface
	if isStreaming {
		if flushErr := rc.Flush(); flushErr != nil {
			// Don't fail on flush errors - response may still succeed
			// Flush errors are typically benign (e.g., client already disconnected)
		}
	}

	return written, nil
}

// shouldStopAfterDisconnect checks if we should stop streaming after client disconnect
func shouldStopAfterDisconnect(bytesAfterDisconnect int, disconnectTime time.Time) bool {
	return bytesAfterDisconnect > ClientDisconnectionBytesThreshold ||
		time.Since(disconnectTime) > ClientDisconnectionTimeThreshold
}

// checkContexts checks for context cancellation and timeout.
// readTimeout is passed in (snapshotted from config at stream start) so this
// method has no dependency on s.configuration and stays off the atomic path.
func (s *Service) checkContexts(clientCtx, upstreamCtx context.Context, readDeadline *time.Timer, readTimeout time.Duration, state *streamState, rlog logger.StyledLogger) error {
	select {
	case <-clientCtx.Done():
		s.handleClientDisconnect(state, rlog)
		// Don't return error - let processStreamData handle client disconnect
		return nil
	case <-upstreamCtx.Done():
		return upstreamCtx.Err()
	case <-readDeadline.C:
		return fmt.Errorf("read timeout after %v", readTimeout)
	default:
		return nil
	}
}

// processStreamData reads from upstream and writes to client
func (s *Service) processStreamData(resp *http.Response, buffer []byte, state *streamState, w http.ResponseWriter, isStreaming bool, rc *http.ResponseController, rlog logger.StyledLogger) error {
	n, err := resp.Body.Read(buffer)
	if n > 0 {
		// OLLA-221: keep the rolling tail allocation-free (fixed buffer, in-place
		// shift) so a long stream adds no GC pressure on the hot path.
		state.appendTail(buffer[:n])

		// Handle data write
		if !state.clientDisconnected {
			written, writeErr := writeStreamData(w, buffer[:n], isStreaming, rc)
			state.totalBytes += written

			if writeErr != nil {
				rlog.Debug("write error during streaming", "error", writeErr, "bytes_written", state.totalBytes)
				return writeErr
			}
		} else {
			state.bytesAfterDisconnect += n

			if shouldStopAfterDisconnect(state.bytesAfterDisconnect, state.disconnectTime) {
				rlog.Debug("stopping stream after client disconnect",
					"bytes_after_disconnect", state.bytesAfterDisconnect,
					"time_since_disconnect", time.Since(state.disconnectTime))
				return context.Canceled
			}
		}
	}

	return err
}
