// The clone-cache helper an SSH container host runs, as the controller runs
// it there.

//go:build unix

package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A preparation that reaches the network with its token pending leaves with
// the token-request exit status and its reply on standard output, and
// reports no failure: the controller reads that status, not the output an SSH
// host's shell can add to, and runs the preparation again with the token.
func TestGitCacheHelperAsksForThePendingTokenWithItsExitStatus(t *testing.T) {
	root := filepath.Join(t.TempDir(), "git")
	request, err := json.Marshal(map[string]any{"prepare": map[string]any{
		"cache_root":          root,
		"key":                 "0123456789abcdef",
		"source":              "https://github.com/example/app.git",
		"snapshot":            filepath.Join(root, "sessions", "session-12345678", "app.git"),
		"token_pending":       true,
		"source_id":           "fedcba9876543210",
		"stale_lock_attempts": 1500,
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The controller keeps the helper's input open until it exits.
	command := core.NewCommandSpec(workerExecutable, []string{"worker", "git-cache"}).
		WithSensitiveStdin(append(request, '\n')).WithKeepStdinOpen()
	output, err := core.CancellableProcessExecutorWithTimeout(20 * time.Second).Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != buildcache.GitCacheTokenRequiredExitCode {
		t.Fatalf("status %d: %s %s", output.Status, output.Stdout, output.Stderr)
	}
	if stdout := string(output.Stdout); stdout != "\nmj-git-cache-reply:{\"observed_generation\":\"\"}\n" {
		t.Fatalf("stdout %q", stdout)
	}
	if strings.Contains(string(output.Stderr), "credentials") {
		t.Fatalf("the token request was reported as a failure: %s", output.Stderr)
	}
}
