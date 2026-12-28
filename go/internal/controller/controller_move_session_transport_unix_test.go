//go:build unix

// Port of the `#[cfg(unix)]` test of the `#[cfg(test)]` block of
// mj-controller/src/controller/move_session/transport.rs.

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSameHostAndDaemonStreamTransferKeepDirWithSkip(t *testing.T) {
	dir := t.TempDir()
	// Tiny POSIX fake worker script that implements `export-move-stream`
	// and `receive-move-stream` via a tar of archive + keep_dir (excluding `--skip`).
	fakeWorker := filepath.Join(dir, "fake-mj-worker.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
shift # drop "worker"
subcmd="$1"; shift
archive=""
keep_dir=""
skips=()
while [ $# -gt 0 ]; do
  case "$1" in
    --archive) archive="$2"; shift 2 ;;
    --keep-dir) keep_dir="$2"; shift 2 ;;
    --expected-sha256) shift 2 ;;
    --skip) skips+=("$2"); shift 2 ;;
    *) shift ;;
  esac
done
if [ "$subcmd" = "export-move-stream" ]; then
  stage=$(mktemp -d)
  trap 'rm -rf "$stage"' EXIT
  cp "$archive" "$stage/archive.bin"
  if [ -n "$keep_dir" ] && [ -d "$keep_dir" ]; then
    mkdir -p "$stage/keep"
    cp -R "$keep_dir"/. "$stage/keep/"
    for s in "${skips[@]}"; do
      rm -rf "$stage/keep/$s"
    done
  fi
  tar cf - -C "$stage" .
elif [ "$subcmd" = "receive-move-stream" ]; then
  stage=$(mktemp -d)
  trap 'rm -rf "$stage"' EXIT
  tar xf - -C "$stage"
  mkdir -p "$(dirname "$archive")"
  cp "$stage/archive.bin" "$archive"
  if [ -n "$keep_dir" ] && [ -d "$stage/keep" ]; then
    mkdir -p "$keep_dir"
    cp -R "$stage/keep"/. "$keep_dir/"
  fi
fi
`
	transportWrite(t, filepath.Join(dir, "worker.bash"), []byte(script))
	core.InstallScriptOnlyFake(dir, "fake-mj-worker.sh", "exec /bin/bash \"${0%/*}/worker.bash\" \"$@\"\n")

	payload := strings.Repeat("archive-payload", 16384)
	srcArchive := filepath.Join(dir, "src.hel.zip")
	transportWrite(t, srcArchive, []byte(payload))
	sha := transportSHA256([]byte(payload))
	srcKeep := filepath.Join(dir, "src_keep")
	transportWrite(t, filepath.Join(srcKeep, "keep.txt"), []byte("must-arrive"))
	transportWrite(t, filepath.Join(srcKeep, "skip.txt"), []byte("must-skip"))

	stream := func(keepDest string) WorkerStreamConfig {
		return WorkerStreamConfig{
			SourceWorkerBin: fakeWorker, DestinationWorkerBin: fakeWorker,
			Keep: KeepTransferOptions{KeepDir: &srcKeep, KeepDest: &keepDest, Skip: []string{"skip.txt"}},
		}
	}
	mustExist := func(path string, want string) {
		t.Helper()
		if got := string(transportRead(t, path)); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	mustNotExist := func(path string) {
		t.Helper()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s must not exist (stat error: %v)", path, err)
		}
	}

	// 1. SameHost route carries archive + keep_dir (excluding skip.txt).
	sameDstArchive := filepath.Join(dir, "same/dst.hel.zip")
	sameDstKeep := filepath.Join(dir, "same/keep")
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: dir}
	receipt, err := TransferMoveStreamWithDirect(&local, srcArchive, &local, sameDstArchive, sha, core.ProcessExecutor{}, stream(sameDstKeep), nil, nil)
	if err != nil {
		t.Fatalf("same-host stream with keep: %v", err)
	}
	if receipt.Route != core.TransferRouteSameHost {
		t.Fatalf("unexpected route %v", receipt.Route)
	}
	mustExist(sameDstArchive, payload)
	mustExist(filepath.Join(sameDstKeep, "keep.txt"), "must-arrive")
	mustNotExist(filepath.Join(sameDstKeep, "skip.txt"))

	// 2. DaemonStream route carries archive + keep_dir (excluding skip.txt).
	daemonDstArchive := filepath.Join(dir, "daemon/dst.hel.zip")
	daemonDstKeep := filepath.Join(dir, "daemon/keep")
	sshA := transportSSHBare("user@host-a")
	sshB := transportSSHBare("user@host-b")
	cfg := stream(daemonDstKeep)
	if _, err := transferDaemonStreamWithConfig(&sshA, srcArchive, &sshB, daemonDstArchive, sha, &cfg, twoHostLocalStreamPipe{}); err != nil {
		t.Fatalf("daemon-stream with keep: %v", err)
	}
	mustExist(daemonDstArchive, payload)
	mustExist(filepath.Join(daemonDstKeep, "keep.txt"), "must-arrive")
	mustNotExist(filepath.Join(daemonDstKeep, "skip.txt"))

	// 3. Non-SSH SameHost route safely handles paths containing apostrophes.
	apoSrc := filepath.Join(dir, "it's-src.hel.zip")
	apoDst := filepath.Join(dir, "it's-dst.hel.zip")
	apoKeepDst := filepath.Join(dir, "it's-keep")
	transportWrite(t, apoSrc, []byte(payload))
	if _, err := TransferMoveStreamWithDirect(&local, apoSrc, &local, apoDst, sha, core.ProcessExecutor{}, stream(apoKeepDst), nil, nil); err != nil {
		t.Fatalf("same-host stream with apostrophe path: %v", err)
	}
	mustExist(apoDst, payload)
	mustExist(filepath.Join(apoKeepDst, "keep.txt"), "must-arrive")
}
