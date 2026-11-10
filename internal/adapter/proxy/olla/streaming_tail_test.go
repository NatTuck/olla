package olla

import (
	"bytes"
	"testing"
)

func TestStreamStateAppendTailKeepsLastBytes(t *testing.T) {
	var s streamState

	s.appendTail([]byte("data: {\"usage\":{\"total_tokens\":10}}\n\n"))
	s.appendTail([]byte("data: [DONE]\n\n"))

	want := "data: {\"usage\":{\"total_tokens\":10}}\n\ndata: [DONE]\n\n"
	if got := string(s.tail()); got != want {
		t.Errorf("tail = %q, want %q", got, want)
	}
}

func TestStreamStateAppendTailTruncatesToBuffer(t *testing.T) {
	var s streamState

	// Write twice the buffer size: the tail must hold exactly the last
	// len(lastChunkBuf) bytes, in order.
	half := bytes.Repeat([]byte("a"), len(s.lastChunkBuf)/2)
	s.appendTail(half)
	s.appendTail(half)
	s.appendTail(half)
	s.appendTail(half)

	tail := s.tail()
	if len(tail) != len(s.lastChunkBuf) {
		t.Fatalf("tail length = %d, want %d", len(tail), len(s.lastChunkBuf))
	}
	if !bytes.Equal(tail, bytes.Repeat([]byte("a"), len(s.lastChunkBuf))) {
		t.Errorf("tail content is not the last buffer's worth of bytes")
	}
}

func TestStreamStateAppendTailSingleHugeChunk(t *testing.T) {
	var s streamState
	huge := bytes.Repeat([]byte("x"), len(s.lastChunkBuf)*3)
	s.appendTail(huge)

	tail := s.tail()
	if len(tail) != len(s.lastChunkBuf) {
		t.Fatalf("tail length = %d, want %d", len(tail), len(s.lastChunkBuf))
	}
	if !bytes.Equal(tail, huge[len(huge)-len(s.lastChunkBuf):]) {
		t.Errorf("tail is not the last buffer's worth of the huge chunk")
	}
}

func TestStreamStateAppendTailEmpty(t *testing.T) {
	var s streamState
	s.appendTail(nil)
	if len(s.tail()) != 0 {
		t.Errorf("tail = %q, want empty", s.tail())
	}
}
