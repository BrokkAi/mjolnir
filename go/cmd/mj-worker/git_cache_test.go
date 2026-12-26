// The clone-cache helper an SSH container host runs, as the controller runs
// it there.

//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A preparation that reaches the network asks for the token on standard
// output and waits for the answer on standard input. When the controller
// cannot look the token up, the helper stops and fails, leaving no lock or
// partial mirror behind.
func TestGitCacheHelperAsksForTheTokenAndStopsWhenItIsUnavailable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "git")
	request, err := json.Marshal(map[string]any{"prepare": map[string]any{
		"cache_root":          root,
		"key":                 "0123456789abcdef",
		"source":              "https://github.com/example/app.git",
		"snapshot":            filepath.Join(root, "sessions", "session-12345678", "app.git"),
		"source_id":           "fedcba9876543210",
		"stale_lock_attempts": 1500,
	}})
	if err != nil {
		t.Fatal(err)
	}
	input := &answeringInput{pending: append(request, '\n'), answer: []byte("{\"unavailable\":true}\n")}
	input.changed.L = &input.mu
	// The controller keeps the helper's input open until it exits.
	command := core.NewCommandSpec(workerExecutable, []string{"worker", "git-cache"}).
		WithKeepStdinOpen().WithStreamReply(input.observe)
	output, err := core.CancellableProcessExecutorWithTimeout(20*time.Second).ExecuteWithStdin(&command, input)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status == 0 || !input.asked {
		t.Fatalf("status %d, asked %v: %s %s", output.Status, input.asked, output.Stdout, output.Stderr)
	}
	if stdout := string(output.Stdout); stdout != "\nmj-git-cache-token-request\n" {
		t.Fatalf("stdout %q", stdout)
	}
	if !strings.Contains(string(output.Stderr), "could not look up the GitHub token") {
		t.Fatalf("stderr %s", output.Stderr)
	}
	for _, directory := range []string{"locks", "mirrors"} {
		entries, err := os.ReadDir(filepath.Join(root, directory))
		if err != nil || len(entries) != 0 {
			t.Fatalf("%s: %v %v", directory, entries, err)
		}
	}
}

// answeringInput is the helper's input: the request, then answer once the
// helper asks for the token. It ends with the helper's output.
type answeringInput struct {
	mu      sync.Mutex
	changed sync.Cond
	pending []byte
	answer  []byte
	asked   bool
	ended   bool
}

func (i *answeringInput) observe(chunk []byte) {
	i.mu.Lock()
	defer i.mu.Unlock()
	defer i.changed.Broadcast()
	if chunk == nil {
		i.ended = true
	} else if bytes.Contains(chunk, []byte("mj-git-cache-token-request")) {
		i.asked = true
	}
}

func (i *answeringInput) Read(buffer []byte) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for len(i.pending) == 0 {
		switch {
		case i.ended:
			return 0, io.EOF
		case i.asked && i.answer != nil:
			i.pending, i.answer = i.answer, nil
		default:
			i.changed.Wait()
		}
	}
	count := copy(buffer, i.pending)
	i.pending = i.pending[count:]
	return count, nil
}
