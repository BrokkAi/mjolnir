//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Every POSIX target reads a worker's ownership marker through sh, so a real
// shell checks the probe's quoting and its answers. Older workers wrote no peer
// metadata, and their marker must still read (#3052); peer metadata that is
// there but cannot be read or decoded, even an empty file or a link to
// nothing, is an error, not a missing one (#3117).
func TestRecoveryMarkerReadAnswersFromAPOSIXShell(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	parent := filepath.Join(t.TempDir(), `it's a "$root"`)
	requireNoError(t, os.Mkdir(parent, 0o700))
	root := filepath.Join(parent, session)
	marker := `{"version":3,"workspace_id":"ws-7","no_github_credentials":true,"session_id":"` + session + `","profile_id":"codex","bundle_id":"project","target_template_id":"t"}`
	peer := `{"session_id":"` + session + `","orchestrator":false,"oracle":false,"workspace":"/srv/work"}`
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, step := range []struct {
		name      string
		prepare   func()
		present   bool
		workspace string
		fails     bool
	}{
		{name: "no worker root", prepare: func() {}},
		{name: "a root without a marker", prepare: func() { requireNoError(t, os.Mkdir(root, 0o700)) }},
		{name: "an older worker without peer metadata", present: true, prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, "ownership.json"), []byte(marker), 0o600))
		}},
		{name: "a worker with peer metadata", present: true, workspace: "/srv/work", prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerPeerFile), []byte(peer), 0o600))
		}},
		{name: "peer metadata that cannot be read", fails: true, prepare: func() {
			requireNoError(t, os.Remove(filepath.Join(root, core.WorkerPeerFile)))
			requireNoError(t, os.Mkdir(filepath.Join(root, core.WorkerPeerFile), 0o700))
		}},
		{name: "peer metadata that is torn", fails: true, prepare: func() {
			requireNoError(t, os.Remove(filepath.Join(root, core.WorkerPeerFile)))
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerPeerFile), []byte(`{"session_id":`), 0o600))
		}},
		{name: "peer metadata of another session", fails: true, prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerPeerFile), []byte(strings.ReplaceAll(peer, session, "fedcba9876543210fedcba9876543210")), 0o600))
		}},
		{name: "empty peer metadata", fails: true, prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerPeerFile), nil, 0o600))
		}},
		{name: "blank peer metadata", fails: true, prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerPeerFile), []byte(" \n"), 0o600))
		}},
		{name: "a link to no peer metadata", fails: true, prepare: func() {
			requireNoError(t, os.Remove(filepath.Join(root, core.WorkerPeerFile)))
			requireNoError(t, os.Symlink("peer.missing", filepath.Join(root, core.WorkerPeerFile)))
		}},
		{name: "peer metadata whose lookup fails", fails: true, prepare: func() {
			requireNoError(t, os.Remove(filepath.Join(root, core.WorkerPeerFile)))
			requireNoError(t, os.Symlink(core.WorkerPeerFile, filepath.Join(root, core.WorkerPeerFile)))
		}},
		{name: "a marker whose text is the absent answer", fails: true, prepare: func() {
			requireNoError(t, os.Rename(filepath.Join(root, core.WorkerPeerFile), filepath.Join(root, "peer.saved")))
			requireNoError(t, os.WriteFile(filepath.Join(root, "ownership.json"), []byte("absent\n"), 0o600))
		}},
		{name: "a marker that cannot be read", fails: true, prepare: func() {
			requireNoError(t, os.Remove(filepath.Join(root, "ownership.json")))
			requireNoError(t, os.Mkdir(filepath.Join(root, "ownership.json"), 0o700))
		}},
	} {
		step.prepare()
		got, workspace, present, err := readRecoveryMarker(&backend, root, session, core.ProcessExecutor{})
		switch {
		case step.fails:
			if err == nil {
				t.Errorf("%s: present %v, want an error", step.name, present)
			}
			continue
		case err != nil:
			t.Fatalf("%s: %v", step.name, err)
		case present != step.present:
			t.Errorf("%s: present %v, want %v", step.name, present, step.present)
		case present && (got.WorkspaceID != "ws-7" || !got.NoGithubCredentials):
			t.Errorf("%s: marker %+v", step.name, got)
		}
		if gotWorkspace := ""; workspace != nil {
			gotWorkspace = *workspace
			if gotWorkspace != step.workspace {
				t.Errorf("%s: workspace %q, want %q", step.name, gotWorkspace, step.workspace)
			}
		} else if step.workspace != "" {
			t.Errorf("%s: no workspace, want %q", step.name, step.workspace)
		}
	}
}
