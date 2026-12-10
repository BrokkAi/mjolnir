package core

import (
	"strings"
	"testing"
)

func TestNewPackedTextTrimsFrameCapacity(t *testing.T) {
	if empty := NewPackedText(""); empty.frame != nil || empty.plain != "" || empty.length != 0 {
		t.Fatalf("empty = %+v, want zero value", empty)
	}
	raw := strings.Repeat("compressible-log-line\n", 4096)
	packed := NewPackedText(raw)
	if packed.frame == nil {
		t.Fatal("expected compressible input to be stored compressed")
	}
	if got := packed.Text(); got != raw {
		t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(got), len(raw))
	}
	if cap(packed.frame) >= len(raw)/4 {
		t.Fatalf("compressed frame retained oversized backing array: len=%d cap=%d raw=%d", len(packed.frame), cap(packed.frame), len(raw))
	}
}
