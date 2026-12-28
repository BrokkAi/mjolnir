// Tests of the migration stream protocol of
// mj-controller/src/migrate/protocol.rs. The Rust file has no tests of its
// own (migrate/transfer/tests.rs drives it through the sender and receiver);
// these pin what the two ends of a migration must agree on: the header JSON
// serde writes and reads, and the frame bounds.

package controller

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The expected headers are what serde_json 1.0.157 prints for the same Rust
// values: the tag first, a newtype variant's struct flattened beside it, a
// `BTreeMap<PathBuf, _>` in `Path` order, and no escaping of `<>&` or U+2028.
func TestProtocolHeadersAreWhatSerdeWrites(t *testing.T) {
	cases := []struct {
		header any
		want   string
	}{
		{RequestHello{Value: Hello{MjVersion: "1.0", SchemaVersion: 7, ProtocolVersion: 1, OSFamily: "unix"}},
			`{"type":"hello","mj_version":"1.0","schema_version":7,"protocol_version":1,"os_family":"unix"}`},
		{RequestProbePaths{Paths: []string{"a/b", "c"}}, `{"type":"probe_paths","paths":["a/b","c"]}`},
		{RequestPutFileStart{
			Scope:   TransferScopeSessionWiki,
			RelPath: "x/y",
			Kind:    FileKindRegular{Size: 5, Mode: 0o644, MtimeNs: -3},
		}, `{"type":"put_file_start","scope":"session_wiki","rel_path":"x/y","kind":{"kind":"regular","size":5,"mode":420,"mtime_ns":-3}}`},
		{RequestPatchBlocksEnd{}, `{"type":"patch_blocks_end"}`},
		{RequestDone{}, `{"type":"done"}`},
		{ResponseAck{}, `{"type":"ack"}`},
		{ResponseError{Message: "bad <>&\u2028"}, "{\"type\":\"error\",\"message\":\"bad <>&\u2028\"}"},
		{ResponseProbePathsAck{Exists: map[string]bool{"a-b": true, "a/b": false}},
			`{"type":"probe_paths_ack","exists":{"a/b":false,"a-b":true}}`},
		{ResponseCommitPublicationAck{Value: CommitPublicationAckActivated{DaemonStarted: true, Summary: PublicationSummary{}}},
			// serde writes the summary too; the member order is the one the struct declares.
			`{"type":"commit_publication_ack","outcome":"activated","summary":{"store":{"session_targets":0,"environment_workers":0,"sessions":0,"environments":0,"moves":0,"pinned_memory_keys":0},"home_targets":0,"data_entries":0,"sessionwiki":false,"warnings":[]},"daemon_started":true}`},
		{ResponseCommitPublicationAck{Value: CommitPublicationAckFailedBeforeCommit{Error: "e"}},
			`{"type":"commit_publication_ack","outcome":"failed_before_commit","error":"e"}`},
		{DestinationStatusEmpty{}, `{"status":"empty"}`},
		{DestinationStatusExistingStore{HasDb: true, HasConfig: false}, `{"status":"existing_store","has_db":true,"has_config":false}`},
		{FileKindSymlink{Target: "t"}, `{"kind":"symlink","target":"t"}`},
	}
	for _, c := range cases {
		got, err := core.SerdeJSON(c.header)
		requireNoError(t, err)
		if string(got) != c.want {
			t.Errorf("%T:\n got %s\nwant %s", c.header, got, c.want)
		}
	}
}

func TestProtocolHeadersAreReadAsSerdeReadsThem(t *testing.T) {
	// A unit variant ignores the members it does not name.
	for text, want := range map[string]Request{
		`{"type":"done","extra":1}`:                                      RequestDone{},
		`{"type":"patch_blocks_end","x":1}`:                              RequestPatchBlocksEnd{},
		`{"type":"probe_paths","paths":["a"]}`:                           RequestProbePaths{Paths: []string{"a"}},
		`{"extra":0,"type":"remove_file","scope":"home","rel_path":"r"}`: RequestRemoveFile{Scope: TransferScopeHome, RelPath: "r"},
	} {
		got, err := UnmarshalRequest([]byte(text))
		requireNoError(t, err)
		if !requestsEqual(got, want) {
			t.Errorf("%s decoded as %#v, want %#v", text, got, want)
		}
	}
	for text, want := range map[string]string{
		`{"type":"nope"}`:           "unknown variant `nope`, expected one of `hello`, `probe_paths`, `probe_ssh`, `stage_manifest`, `put_file_start`, `put_file_chunk`, `put_file_end`, `patch_blocks_begin`, `patch_block`, `patch_blocks_end`, `remove_file`, `commit_publication`, `done`",
		`{}`:                        "missing field `type`",
		`{"type":"put_file_chunk"}`: "missing field `raw_len`",
	} {
		if _, err := UnmarshalRequest([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want it to say %q", text, err, want)
		}
	}
	response, err := UnmarshalResponse([]byte(`{"type":"commit_publication_ack","outcome":"activated","summary":{"store":{"session_targets":1,"environment_workers":2,"sessions":3,"environments":4,"moves":5,"pinned_memory_keys":6},"home_targets":7,"data_entries":8,"sessionwiki":true,"warnings":["w"]},"daemon_started":true}`))
	requireNoError(t, err)
	activated, ok := response.(ResponseCommitPublicationAck).Value.(CommitPublicationAckActivated)
	if !ok || !activated.DaemonStarted || activated.Summary.Store.PinnedMemoryKeys != 6 || activated.Summary.Warnings[0] != "w" {
		t.Fatalf("response = %#v", response)
	}
}

func requestsEqual(a Request, b Request) bool {
	encodedA, errA := core.SerdeJSON(a)
	encodedB, errB := core.SerdeJSON(b)
	return errA == nil && errB == nil && bytes.Equal(encodedA, encodedB)
}

// A frame carries far more than a pipe buffer holds, so the writer and the
// reader must run at the same time.
func TestAFrameLargerThanAPipeBufferCrossesAPipeIntact(t *testing.T) {
	payload := make([]byte, 4*1024*1024)
	for i := range payload {
		payload[i] = byte(i * 31)
	}
	reader, writer := io.Pipe()
	written := make(chan error, 1)
	go func() {
		defer writer.Close()
		written <- WriteFrame(context.Background(), writer, RequestPutFileChunk{RawLen: uint32(len(payload))}, payload)
	}()
	header, got, ok, err := ReadFrame[Request](context.Background(), reader)
	requireNoError(t, err)
	requireNoError(t, <-written)
	if !ok {
		t.Fatal("the stream ended before the frame")
	}
	if chunk, isChunk := header.(RequestPutFileChunk); !isChunk || chunk.RawLen != uint32(len(payload)) {
		t.Fatalf("header = %#v", header)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("the payload changed in transit")
	}
	// The stream ended between frames: no frame, no error.
	if _, _, ok, err := ReadFrame[Request](context.Background(), reader); ok || err != nil {
		t.Fatalf("after the last frame: ok = %v, err = %v", ok, err)
	}
}

func TestFrameBoundsAreEnforcedOnBothEnds(t *testing.T) {
	ctx := context.Background()
	var sink bytes.Buffer
	err := WriteFrame(ctx, &sink, RequestPutFileChunk{RawLen: 1}, make([]byte, MaxFrameBytes))
	if err == nil || !strings.Contains(err.Error(), "exceeds the 8388608 byte limit") {
		t.Fatalf("an oversized frame was written: %v", err)
	}
	if sink.Len() != 0 {
		t.Fatalf("%d bytes of a refused frame were written", sink.Len())
	}
	for name, stream := range map[string][]byte{
		"a length below the header length field": {0, 0, 0, 3, 1, 2, 3},
		"a length above the limit":               {0x01, 0, 0, 0},
	} {
		if _, _, _, err := ReadFrame[Request](ctx, bytes.NewReader(stream)); err == nil || !strings.Contains(err.Error(), "is outside 4..=8388608") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	// A header longer than its frame.
	if _, _, _, err := ReadFrame[Request](ctx, bytes.NewReader([]byte{0, 0, 0, 5, 0, 0, 0, 2, 'x'})); err == nil || !strings.Contains(err.Error(), "frame header length 2 exceeds its frame") {
		t.Errorf("a header longer than its frame: %v", err)
	}
	// A stream that ends inside a frame.
	if _, _, _, err := ReadFrame[Request](ctx, bytes.NewReader([]byte{0, 0, 0, 9, 0, 0})); err == nil || !strings.Contains(err.Error(), "stream ended inside a frame") {
		t.Errorf("a truncated frame: %v", err)
	}
}

func TestATransferChunkIsDecompressedOnlyToItsDeclaredLength(t *testing.T) {
	raw := bytes.Repeat([]byte("migrate "), 100_000)
	compressed, err := Compress(raw)
	requireNoError(t, err)
	if len(compressed) >= len(raw) {
		t.Fatalf("%d bytes compressed to %d", len(raw), len(compressed))
	}
	got, err := Decompress(compressed, uint32(len(raw)))
	requireNoError(t, err)
	if !bytes.Equal(got, raw) {
		t.Fatal("the chunk changed in a round trip")
	}
	if _, err := Decompress(compressed, uint32(len(raw)-1)); err == nil {
		t.Fatal("a payload that expands past its declared length was accepted")
	}
	if _, err := Decompress(compressed, uint32(len(raw)+1)); err == nil || !strings.Contains(err.Error(), "decompressed to") {
		t.Fatalf("a payload shorter than its declared length: %v", err)
	}
	// A payload that expands far past its declared length is refused while it
	// is decoded, not after it has been inflated.
	zeros, err := Compress(make([]byte, 64*1024*1024))
	requireNoError(t, err)
	if _, err := Decompress(zeros, 10); err == nil {
		t.Fatal("a payload that expands to 64 MiB was accepted for a 10 byte chunk")
	}
	if _, err := Decompress(compressed, uint32(BlockBytes+1)); err == nil || !strings.Contains(err.Error(), "exceeds the block size") {
		t.Fatalf("a length past the block size: %v", err)
	}
}

func TestHelloAckSharedRootsCompatibility(t *testing.T) {
	for _, shared := range []bool{false, true} {
		header, err := core.SerdeJSON(ResponseHelloAck{Value: &HelloAck{
			DestinationStatus: DestinationStatusEmpty{},
			SessionwikiStatus: SessionWikiStatusAbsent,
			SharedRoots:       shared,
		}})
		requireNoError(t, err)
		response, err := UnmarshalResponse(header)
		requireNoError(t, err)
		ack := response.(ResponseHelloAck).Value
		if !ack.reportsSharedRoots || ack.SharedRoots != shared {
			t.Errorf("shared roots %v lost in %s", shared, header)
		}
	}

	legacy := `{"type":"hello_ack","mj_version":"1","schema_version":1,"protocol_version":1,"os_family":"unix","home_dir":"/home","data_dir":"/data","config_dir":"/config","sessionwiki_db":"/wiki","destination_status":{"status":"empty"},"sessionwiki_status":"absent"}`
	response, err := UnmarshalResponse([]byte(legacy))
	requireNoError(t, err)
	ack := response.(ResponseHelloAck).Value
	if ack.reportsSharedRoots || ack.SharedRoots {
		t.Error("legacy receiver reported shared roots capability")
	}
}
