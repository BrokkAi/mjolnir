//go:build unix

package daemon

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func daemonPurgeChild(t *testing.T) bool {
	t.Helper()
	const child = "MJ_GO_DAEMON_PURGE_TEST"
	if os.Getenv(child) != "" {
		return false
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("daemon::purge::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "purge-daemon-test").IsolatedStore(t.TempDir()))
	return true
}

func daemonPurgeSave(t *testing.T, id string, configure ...func(*checkpoint.RepositorySnapshot)) core.CheckpointMetadata {
	t.Helper()
	var buf bytes.Buffer
	tarball := tar.NewWriter(&buf)
	data := bytes.Repeat([]byte{'a'}, 8192)
	requireNoError(t, tarball.WriteHeader(&tar.Header{Name: "pad.txt", Size: int64(len(data)), Mode: 0644, Typeflag: tar.TypeReg, Format: tar.FormatGNU}))
	_, err := tarball.Write(data)
	requireNoError(t, err)
	requireNoError(t, tarball.Close())
	branch := "main"
	repo := checkpoint.RepositorySnapshot{Metadata: core.RepositoryMetadata{ID: "project", RelativeDestination: "project", Origin: "https://github.com/example/project.git", BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), Branch: &branch, SavedRefs: map[string]string{}, StashStack: []core.SavedStashEntry{}, PushURLs: []string{}}, CommittedBundle: []byte("bundle-project"), StagedPatch: []byte("staged"), UnstagedPatch: []byte("unstaged"), UntrackedTar: buf.Bytes(), LinkedWorktrees: []checkpoint.LinkedWorktreeSnapshot{}}
	for _, f := range configure {
		f(&repo)
	}
	input := controller.CheckpointArchiveInput(id, 7, []checkpoint.RepositorySnapshot{repo}, []core.NativeArtifact{})
	dir := core.CurrentDataLayout().SessionsDir()
	requireNoError(t, os.MkdirAll(dir, 0777))
	path := filepath.Join(dir, fmt.Sprintf("%s-7-archive-0123456789abcdef0123456789abcdef.hel.zip", id))
	verified, err := checkpoint.WriteArchiveAtomic(path, &input)
	requireNoError(t, err)
	meta := core.CheckpointMetadata{ArchivePath: path, Sha256: verified.ArchiveSha256, CreatedAt: "2026-08-14T12:00:00Z", EventFrontier: 7}
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateStopped
	session.Checkpoint = &meta
	requireNoError(t, store.SaveSession(&session))
	return meta
}
