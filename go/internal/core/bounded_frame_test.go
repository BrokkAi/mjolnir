// Port of the tests in mj-core/src/bounded_frame.rs.

package core

import (
	"bufio"
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"
)

// Frames larger than a pipe buffer arrive in many reads; each must come back
// whole, the stream must end cleanly after the last one, and a frame one byte
// over the limit must be refused without buffering all of it.
func TestFramesLargerThanAPipeBufferAreReadWholeAndBounded(t *testing.T) {
	const frame = 200 * 1024
	pipeReader, pipeWriter := io.Pipe()
	// The reader stops at the oversized frame, so the last write may fail.
	go func() {
		for _, b := range []byte("ab") {
			_, _ = pipeWriter.Write(bytes.Repeat([]byte{b}, frame))
			_, _ = pipeWriter.Write([]byte("\n"))
		}
		_, _ = pipeWriter.Write(bytes.Repeat([]byte{'c'}, frame+1))
	}()
	defer pipeReader.Close()
	reader := bufio.NewReaderSize(pipeReader, 64*1024)

	for _, b := range []byte("ab") {
		read, err := ReadBoundedFrame(reader, frame)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(read, BoundedFrameLine{Bytes: bytes.Repeat([]byte{b}, frame)}) {
			t.Fatalf("frame %c was not read whole", b)
		}
	}
	if _, err := ReadBoundedFrame(reader, frame); err != (BoundedFrameErrorTooLarge{}) {
		t.Fatalf("expected TooLarge, got %v", err)
	}
}

func TestEndOfStreamIsCleanBetweenFramesAndTruncatedInsideOne(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("one\npartial"))
	for _, expected := range []BoundedFrame{
		BoundedFrameLine{Bytes: []byte("one")},
		BoundedFrameTruncated{Bytes: []byte("partial")},
		BoundedFrameEnd{},
	} {
		read, err := ReadBoundedFrame(reader, 64)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(read, expected) {
			t.Fatalf("read %#v, expected %#v", read, expected)
		}
	}
}

func TestLargeRelayFrame(t *testing.T) {
	payload := bytes.Repeat([]byte("abcd"), 350000)
	wire := append(bytes.Clone(payload), '\n')
	var source bytes.Reader
	reader := bufio.NewReaderSize(&source, 65536)
	source.Reset(wire)
	reader.Reset(&source)
	frame, err := ReadBoundedFrame(reader, MaxFrameBytes)
	if err != nil || !bytes.Equal(frame.(BoundedFrameLine).Bytes, payload) {
		t.Fatal("large frame corrupted", err)
	}
	source.Reset(wire)
	reader.Reset(&source)
	_, err = ReadBoundedFrame(reader, 700000)
	if _, ok := err.(BoundedFrameErrorTooLarge); !ok || source.Len() == 0 {
		t.Fatal("limit was not enforced mid-frame")
	}
}

func BenchmarkLargeRelayFrame(b *testing.B) {
	wire := append(bytes.Repeat([]byte("abcd"), 350000), '\n')
	var source bytes.Reader
	reader := bufio.NewReaderSize(&source, 65536)
	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	for b.Loop() {
		source.Reset(wire)
		reader.Reset(&source)
		if _, err := ReadBoundedFrame(reader, MaxFrameBytes); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSmallSplitRelayFrame(t *testing.T) {
	reader := bufio.NewReaderSize(io.MultiReader(strings.NewReader("ab"), strings.NewReader("cd\n")), 65536)
	frame, err := ReadBoundedFrame(reader, MaxFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	line := frame.(BoundedFrameLine)
	if string(line.Bytes) != "abcd" || cap(line.Bytes) >= 32*1024 {
		t.Fatalf("small split frame %q has capacity %d", line.Bytes, cap(line.Bytes))
	}
}
