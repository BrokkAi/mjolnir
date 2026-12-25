//go:build unix

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A direct Move finds the newest host worker that knows `authorized-keys`,
// also in a home whose name BusyBox ls prints with `?` (#2697), and whatever
// the shell's settings for patterns.
func TestTheHostWorkerIsTheNewestThatKnowsAuthorizedKeys(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hôme dir")
	store := filepath.Join(home, ".local/share/hel/workers/worker-binaries")
	knows := "#!/bin/sh\n[ \"$*\" = 'worker authorized-keys --help' ]\n"
	now := time.Now()
	worker := func(path, script string, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	worker(filepath.Join(store, "aaaa/hel"), knows, 3*time.Hour)
	newest := worker(filepath.Join(store, "bbbb/hel"), knows, 2*time.Hour)
	worker(filepath.Join(store, "cccc/hel"), "#!/bin/sh\nexit 1\n", time.Hour)
	worker(filepath.Join(store, ".gc-dddd/hel"), knows, 0)
	worker(filepath.Join(store, ".upload-eeee/hel"), knows, 0)
	nitro := filepath.Join(home, ".local/share/hel/microvm/hel")
	ls, err := exec.LookPath("ls")
	if err != nil {
		t.Fatal(err)
	}
	busybox := t.TempDir()
	worker(filepath.Join(busybox, "ls"), "#!/bin/sh\n"+core.PosixQuote(ls)+` "$@" | LC_ALL=C tr -c '\n -~' '?'`+"\n", 0)

	found := func(hostWorker hostWorker) string {
		t.Helper()
		shell := exec.Command("sh", "-c", hostWorkerScript(hostWorker))
		shell.Env = append(os.Environ(), "HOME="+home, "PATH="+busybox+":"+os.Getenv("PATH"),
			"SHELLOPTS=noglob", "BASHOPTS=failglob", "CDPATH=/")
		output, err := shell.Output()
		if err != nil {
			t.Fatalf("%T: %v", hostWorker, err)
		}
		return strings.TrimSuffix(string(output), "\n")
	}
	if got := found(hostWorkerFindOnPodmanHost{}); got != newest {
		t.Errorf("Podman host: %q, want %q", got, newest)
	}
	worker(nitro, "#!/bin/sh\nexit 1\n", 4*time.Hour)
	if got := found(hostWorkerFindOnNitroHost{}); got != newest {
		t.Errorf("Nitro host whose own worker does not know authorized-keys: %q, want %q", got, newest)
	}
	worker(nitro, knows, 4*time.Hour)
	if got := found(hostWorkerFindOnNitroHost{}); got != nitro {
		t.Errorf("Nitro host: %q, want %q", got, nitro)
	}
	if err := os.RemoveAll(store); err != nil {
		t.Fatal(err)
	}
	if got := found(hostWorkerFindOnPodmanHost{}); got != "" {
		t.Errorf("no store: %q", got)
	}
}
