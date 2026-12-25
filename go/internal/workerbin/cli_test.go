//go:build linux

// Golden test of the worker's command line (mj-worker-bin/src/main.rs).
//
// testdata/cli-parse.txt was captured from the Rust `mj-worker` (clap 4.6):
// for each case, the words given, what clap printed (help on standard
// output, usage errors on standard error) and the exit status. No case
// parses successfully, so none of them runs a worker command. The capture is
// the Linux build's, whose commands the help lists. Version
// output is left out: it names the build's version. The last case was added
// later: the daemon relies on a worker refusing an option it does not know
// with clap's usage status, 2, and its "unexpected argument" message, to run
// a request on its current build (launchfence.RejectedCommandLine,
// `push-branch --session-git-environment`).

package workerbin

import (
	"context"
	"encoding/json"
	"path/filepath"

	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"os"
	"strings"
	"testing"
)

// Hard-won: #1885: a repeated option stayed in the matcher, so the usage of a later error named it
func TestWorkerCommandLineHelpAndErrorsMatchClap(t *testing.T) {
	expected, err := os.ReadFile("testdata/cli-parse.txt")
	if err != nil {
		t.Fatal(err)
	}
	var actual strings.Builder
	for _, line := range strings.Split(string(expected), "\n") {
		header, ok := strings.CutPrefix(line, "=== ")
		if !ok {
			continue
		}
		fmt.Fprintf(&actual, "=== %s\n", header)
		_, err := parseCli(append([]string{cliBinaryName}, strings.Fields(header)...))
		var clapErr *clapError
		if !errors.As(err, &clapErr) {
			t.Fatalf("%q parsed: %v", header, err)
		}
		fmt.Fprintf(&actual, "%sexit=%d\n", clapErr.text, clapErr.exitCode())
	}
	if actual.String() != string(expected) {
		expectedCases := strings.Split(string(expected), "=== ")
		actualCases := strings.Split(actual.String(), "=== ")
		for i := range min(len(expectedCases), len(actualCases)) {
			if expectedCases[i] != actualCases[i] {
				t.Fatalf("case differs\n--- Rust:\n%s\n--- Go:\n%s", expectedCases[i], actualCases[i])
			}
		}
		t.Fatalf("output differs in length: %d cases expected, %d produced", len(expectedCases), len(actualCases))
	}
}

func TestWindowsStoreCommandParsesArguments(t *testing.T) {
	parsed, err := parseCli([]string{cliBinaryName, "worker", "windows-store", "--operation", "publish", "--store", `C:\store`, "--upload", `C:\upload.exe`, "--expected-digest", "digest", "--root", `C:\root.exe`})
	if err != nil {
		t.Fatal(err)
	}
	top, ok := parsed.command.(commandWorker)
	if !ok {
		t.Fatalf("command: %#v", parsed.command)
	}
	cmd, ok := top.workerArgs.command.(workerCommandWindowsStore)
	if !ok {
		t.Fatalf("worker command: %#v", top.workerArgs.command)
	}
	if cmd.operation != "publish" || cmd.store != `C:\store` || cmd.upload != `C:\upload.exe` || cmd.digest != "digest" || cmd.root != `C:\root.exe` {
		t.Fatalf("parsed: %#v", cmd)
	}
}

func TestWindowsProbeNameArguments(t *testing.T) {
	parsed, err := parseCli([]string{cliBinaryName, "worker", "windows-probe", "--root", "root", "--mode", "probe", "--settings-name", "settings", "--startup-name", "startup", "--exit-name", "exit"})
	if err != nil {
		t.Fatal(err)
	}
	got := parsed.command.(commandWorker).command.(workerCommandWindowsProbe)
	if got.settingsName != "settings" || got.startupName != "startup" || got.exitName != "exit" {
		t.Fatalf("names: %+v", got)
	}
}

func TestRestoreKeepS3Command(t *testing.T) {
	dest := filepath.Join(t.TempDir(), ".mj", "keep", "id")
	specPath := filepath.Join(t.TempDir(), "spec.json")
	data, err := json.Marshal(checkpoint.KeepS3RestoreSpec{DestinationKeepDir: dest})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	parsed, err := parseCli([]string{cliBinaryName, "worker", "restore-keep-s3", "--spec", specPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dest); err != nil || !info.IsDir() {
		t.Fatalf("destination: %v", err)
	}
}
