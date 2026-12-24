//go:build unix

package controller

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// #2467: install.sh and `mj update` replace the same files, and keep each other
// out with one lock. The installer takes it with the flock command on Linux and
// with Perl on macOS.
func TestReleaseUpgradeAndInstallScriptWaitForEachOther(t *testing.T) {
	installScript, err := filepath.Abs("../../../install.sh")
	requireNoError(t, err)
	root := t.TempDir()
	bin, tools, fixture := filepath.Join(root, "bin"), filepath.Join(root, "tools"), filepath.Join(root, "fixture")
	for _, directory := range []string{bin, tools, fixture} {
		requireNoError(t, os.Mkdir(directory, 0o700))
	}
	write := func(path, text string) { requireNoError(t, os.WriteFile(path, []byte(text), 0o700)) }
	names := []string{"mj-worker", "mj"}
	for _, name := range names {
		write(filepath.Join(bin, name), "old")
	}
	requireInstalled := func(want string) {
		t.Helper()
		for _, name := range names {
			requireFileText(t, filepath.Join(bin, name), want)
		}
	}

	const released = "#!/bin/sh\necho from the installer\n"
	const asset = "brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz"
	archive := releaseTar(t, []releaseEntry{{"mj", []byte(released)}, {"mj-worker", []byte(released)}})
	write(filepath.Join(fixture, asset), string(archive))
	write(filepath.Join(fixture, asset+".sha256"), fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), asset))
	write(filepath.Join(fixture, "v9.9.9"), fmt.Sprintf(`{"tag_name": "v9.9.9", "assets": [
		{"browser_download_url": "https://fixture.invalid/%[1]s"}, {"browser_download_url": "https://fixture.invalid/%[1]s.sha256"}]}`, asset))
	write(filepath.Join(tools, "uname"), "#!/bin/sh\ncase \"$1\" in -s) echo Linux;; -m) echo x86_64;; *) echo GNU/Linux;; esac\n")
	write(filepath.Join(tools, "curl"), `#!/bin/bash
while (($#)); do
  case "$1" in -o) dest="$2"; shift 2 ;; *) url="$1"; shift ;; esac
done
exec cp "$FIXTURE/${url##*/}" "$dest"
`)
	// The installer has replaced the worker and stops in front of mj. Reading the
	// named pipe waits until this test writes to it, or ends and closes it.
	const paused = "paused in front of mj"
	resumePath := filepath.Join(fixture, "resume")
	requireNoError(t, exec.Command("mkfifo", resumePath).Run())
	resumePipe, err := os.OpenFile(resumePath, os.O_RDWR, 0)
	requireNoError(t, err)
	defer func() { _ = resumePipe.Close() }()
	resume := func() {
		_, err := resumePipe.WriteString("\n")
		requireNoError(t, err)
	}
	write(filepath.Join(tools, "mv"), `#!/bin/bash
if [[ "$*" == */new/mj\ * ]]; then
  echo "`+paused+`"
  read -r _ <"$FIXTURE/resume"
fi
PATH=/usr/bin:/bin exec mv "$@"
`)
	startInstaller := func() *runningInstaller {
		command := exec.CommandContext(t.Context(), "bash", installScript)
		command.Env = []string{
			"HOME=" + root, "FIXTURE=" + fixture, "MJOLNIR_INSTALL_DIR=" + bin, "MJOLNIR_VERSION=v9.9.9",
			"PATH=" + tools + ":" + bin + ":/usr/bin:/bin:/usr/sbin:/sbin",
		}
		installer := &runningInstaller{printed: make(chan string, 1000), ended: make(chan error, 1)}
		command.Stdout, command.Stderr = installer, installer
		requireNoError(t, command.Start())
		go func() { installer.ended <- command.Wait() }()
		return installer
	}

	// The updater waits for the installer.
	installer := startInstaller()
	installer.requirePrints(t, paused)
	updated := make(chan error, 1)
	go func() {
		_, err := installReleaseArchive(t.Context(), filepath.Join(bin, "mj"), "release.tar.gz",
			releaseTar(t, []releaseEntry{{"mj", []byte("updated")}, {"mj-worker", []byte("updated")}}))
		updated <- err
	}()
	select {
	case err := <-updated:
		t.Errorf("the update did not wait for the installer: %v", err)
		updated <- err
	case <-time.After(100 * time.Millisecond):
	}
	resume()
	installer.requireSuccess(t)
	requireNoError(t, <-updated)
	requireInstalled("updated")

	// The installer waits for the updater, which holds the lock in this process.
	owner, err := core.AcquireFileLockBlocking(filepath.Join(bin, updateLockName))
	requireNoError(t, err)
	installer = startInstaller()
	installer.requirePrints(t, "waiting for another install or update of mj")
	requireInstalled("updated")
	requireNoError(t, owner.Release())
	installer.requirePrints(t, paused)
	resume()
	installer.requireSuccess(t)
	requireInstalled(released)
}

// runningInstaller is an install.sh in the background and what it prints.
type runningInstaller struct {
	printed chan string
	ended   chan error
	output  string
}

func (r *runningInstaller) Write(text []byte) (int, error) {
	r.printed <- string(text)
	return len(text), nil
}

// requirePrints waits until the installer has printed text.
func (r *runningInstaller) requirePrints(t *testing.T, text string) {
	t.Helper()
	for !strings.Contains(r.output, text) {
		select {
		case printed := <-r.printed:
			r.output += printed
		case err := <-r.ended:
			t.Fatalf("install.sh ended (%v) and did not print %q:\n%s", err, text, r.allOutput())
		}
	}
}

func (r *runningInstaller) requireSuccess(t *testing.T) {
	t.Helper()
	if err := <-r.ended; err != nil {
		t.Fatalf("install.sh: %v\n%s", err, r.allOutput())
	}
}

// allOutput is what an installer that has ended printed.
func (r *runningInstaller) allOutput() string {
	for len(r.printed) > 0 {
		r.output += <-r.printed
	}
	return r.output
}
