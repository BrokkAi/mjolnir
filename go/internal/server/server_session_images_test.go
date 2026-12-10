// Port of the tests of mj-server/src/server/session_images.rs.

package server

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1493: borrowed stdin kept Podman waiting for EOF.
func TestImageEngineInputClosesAtEofWhileBothPipesExceedCapacity(t *testing.T) {
	operation := newImageOperation(context.Background())
	// A POSIX shell plays the engine: it writes more than a pipe holds before
	// reading its input to the end.
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec(shell, []string{"-c", "head -c 131072 /dev/zero; cat; printf done >&2"}).
		WithPurpose("build EOF regression")
	input := bytes.Repeat([]byte{'x'}, 131072)
	type result struct {
		output core.CommandOutput
		err    error
	}
	finished := make(chan result, 1)
	go func() {
		output, err := engineCommand(core.ImageHost{Kind: core.ImageHostLocalPodman}, command, input, operation)
		finished <- result{output, err}
	}()
	// The observed missing-EOF deadlock must fail the test rather than leave
	// its engine process waiting forever.
	select {
	case got := <-finished:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.output.Status != 0 {
			t.Fatalf("status = %d, want 0", got.output.Status)
		}
		want := append(make([]byte, 131072), input...)
		if !bytes.Equal(got.output.Stdout, want) {
			t.Fatalf("stdout is %d bytes, want the zeroes and then the input (%d bytes)", len(got.output.Stdout), len(want))
		}
		if string(got.output.Stderr) != "done" {
			t.Fatalf("stderr = %q, want %q", got.output.Stderr, "done")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine waited for stdin EOF")
	}
}

func TestImageLogOffsetsPreserveUtf8SplitAcrossEngineReads(t *testing.T) {
	builds := NewImageBuilds()
	operation := newImageOperation(context.Background())
	builds.mu.Lock()
	builds.operations["unicode"] = operation
	builds.mu.Unlock()
	message := []byte("tool 🦀 ready\n")
	operation.log(message[:7])
	first, err := builds.Follow(context.Background(), "unicode", 0)
	if err != nil || first == nil {
		t.Fatalf("first follow = %v, %v", first, err)
	}
	if first.Log != "tool " {
		t.Fatalf("first log = %q, want %q", first.Log, "tool ")
	}
	// A follow at the end of the complete text waits for the rest of the
	// split character.
	type followed struct {
		follow *client.ImageFollow
		err    error
	}
	pending := make(chan followed, 1)
	go func() {
		follow, err := builds.Follow(context.Background(), "unicode", first.NextOffset)
		pending <- followed{follow, err}
	}()
	select {
	case got := <-pending:
		t.Fatalf("follow answered before the rest of the character arrived: %v, %v", got.follow, got.err)
	case <-time.After(100 * time.Millisecond):
	}
	operation.log(message[7:])
	var rest *client.ImageFollow
	select {
	case got := <-pending:
		if got.err != nil || got.follow == nil {
			t.Fatalf("follow = %v, %v", got.follow, got.err)
		}
		rest = got.follow
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not answer after the rest of the character arrived")
	}
	if first.Log+rest.Log != string(message) {
		t.Fatalf("log = %q, want %q", first.Log+rest.Log, message)
	}
	if rest.NextOffset != len(message) {
		t.Fatalf("next offset = %d, want %d", rest.NextOffset, len(message))
	}
	operation.mu.Lock()
	operation.state.result = &imageOutcome{failure: "done"}
	operation.mu.Unlock()
	last, err := builds.Follow(context.Background(), "unicode", rest.NextOffset)
	if err != nil || last == nil {
		t.Fatalf("last follow = %v, %v", last, err)
	}
	if last.Result == nil {
		t.Fatal("the finished operation has no result")
	}
	// Hard-won: review of aca53d0: releasing a finished operation lost its result and log for a repeated follow.
	repeated, err := builds.Follow(context.Background(), "unicode", 0)
	if err != nil || repeated == nil {
		t.Fatalf("repeated follow = %v, %v", repeated, err)
	}
	if repeated.Log != string(message) {
		t.Fatalf("repeated log = %q, want %q", repeated.Log, message)
	}
	if repeated.Result == nil {
		t.Fatal("the repeated follow lost the result")
	}
}
