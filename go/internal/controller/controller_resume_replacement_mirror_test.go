//go:build !windows

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// withOlderCompleteArchive replaces the fixture's archive with an older one
// that holds the session's native conversation and every repository.
func (r *replacementResume) withOlderCompleteArchive(t *testing.T) {
	t.Helper()
	archive := writeCheckpointArchive(t.TempDir(), r.id, 0, []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(r.id)}, []core.NativeArtifact{{
		RelativePath: "sessions/native-session.jsonl", Data: core.NativeArtifactDataBytes([]byte("older conversation\n")), Mode: 0o600,
	}})
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	record := r.ctl.State.Sessions.GetMut(r.id)
	record.Checkpoint = &archive
	requireNoError(t, store.SaveState(&r.ctl.State))
}

// publishReplacementMirror publishes an unsealed mirror newer than the archive
// with the session's native conversation and no usable Git capture.
func (r *replacementResume) publishReplacementMirror(t *testing.T, gitPayload string) {
	t.Helper()
	root := core.CurrentDataLayout().SessionMirrorBuildDir(r.id, "")
	files := MirrorGitParts(r.id, nil)
	manifest := checkpoint.Manifest{Trigger: "test", Git: core.GitCaptureCaptured{}}
	switch gitPayload {
	case "history-only":
		manifest.HistoryOnly, manifest.Git = true, core.GitCaptureBorrowed{}
	case "missing", "damaged":
		files = MirrorGitParts(r.id, []string{"project"})
		manifest.RepositoriesCovered = []string{"project"}
	default:
		t.Fatalf("unknown mirror kind %q", gitPayload)
	}
	manifest.Files = append(files, mirrorConversationFile(t, r.id))
	publishTestGeneration(t, r.id, 1, gitPayload, mustMarshalManifest(t, &manifest))
	for _, file := range manifest.Files {
		switch {
		case gitPayload == "missing" && strings.HasPrefix(file.Path, "git/"):
			requireNoError(t, os.Remove(filepath.Join(root, file.Storage)))
		case gitPayload == "damaged" && file.Path == "git/project/metadata.json":
			requireNoError(t, os.WriteFile(filepath.Join(root, file.Storage), []byte("not the recorded bytes"), 0o666))
		}
	}
}

// The user's replacement supplies the workspace. Resume should use the
// newest native history even when the mirror has no usable Git payload.
func TestResumeInAReplacementDirectoryUsesTheNewestNativeHistory(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"history-only", "missing", "damaged"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+16), true, false, false)
			r.withOlderCompleteArchive(t)
			r.publishReplacementMirror(t, kind)

			// Full restore still needs the older archive for its workspace.
			session := r.ctl.State.Sessions.GetShared(r.id)
			full, err := selectRestoreSource(session, &r.ctl.Config, restoreScopeFullRestore, nil)
			requireNoError(t, err)
			requireLegacyArchiveSource(t, full)
			if len(full.MissingRepositories) != 0 {
				t.Fatalf("the archive is missing %v; the fixture needs a complete one", full.MissingRepositories)
			}

			// The receipt of the repository preflight must name the newer
			// mirror, and Resume must accept it.
			preflight, err := r.ctl.PreflightResumeRepositorySources(t.Context(), r.id, nil, "local-bare", core.ProcessExecutor{})
			requireNoError(t, err)
			ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
			if !ok || !strings.HasPrefix(ready.Value.CheckpointSha256, "mirror:") {
				t.Fatalf("preflight = %#v; want Ready with a mirror receipt", preflight)
			}
			// The fixture fails the first non-Git command after acceptance.
			var accepted bool
			err = r.resume(t, "local-bare", r.replacement, &ready.Value, func() { accepted = true })
			if !accepted || err == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
				t.Fatalf("accepted = %v, error = %v, want acceptance followed by the injected launch failure", accepted, err)
			}
			if got := r.replacementFiles(t); got != r.userFiles {
				t.Errorf("the replacement directory changed to %s, was %s", got, r.userFiles)
			}
		})
	}
}
