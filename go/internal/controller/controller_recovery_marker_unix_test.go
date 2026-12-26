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
// metadata, and their marker must still read (#3052). Peer metadata that is
// there but cannot be read or used, even an empty file or a link to nothing,
// is reported, not taken for a missing one, and never costs the marker
// (#3117).
func TestRecoveryMarkerReadAnswersFromAPOSIXShell(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	parent := filepath.Join(t.TempDir(), `it's a "$root"`)
	requireNoError(t, os.Mkdir(parent, 0o700))
	root := filepath.Join(parent, session)
	marker := `{"version":3,"workspace_id":"ws-7","no_github_credentials":true,"session_id":"` + session + `","profile_id":"codex","bundle_id":"project","target_template_id":"t"}`
	peer := `{"session_id":"` + session + `","orchestrator":false,"oracle":false,"workspace":"/srv/work"}`
	peerPath := filepath.Join(root, core.WorkerPeerFile)
	writePeer := func(text string) func() {
		return func() {
			requireNoError(t, os.RemoveAll(peerPath))
			requireNoError(t, os.WriteFile(peerPath, []byte(text), 0o600))
		}
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, step := range []struct {
		name      string
		prepare   func()
		present   bool
		workspace string
		// unread is what the reason peer.json was not used says.
		unread string
		fails  bool
	}{
		{name: "no worker root", prepare: func() {}},
		{name: "a root without a marker", prepare: func() { requireNoError(t, os.Mkdir(root, 0o700)) }},
		{name: "an older worker without peer metadata", present: true, prepare: func() {
			requireNoError(t, os.WriteFile(filepath.Join(root, "ownership.json"), []byte(marker), 0o600))
		}},
		{name: "a worker with peer metadata", present: true, workspace: "/srv/work", prepare: writePeer(peer)},
		{name: "peer metadata that cannot be read", present: true, unread: "could not be read", prepare: func() {
			requireNoError(t, os.Remove(peerPath))
			requireNoError(t, os.Mkdir(peerPath, 0o700))
		}},
		{name: "peer metadata that is torn", present: true, unread: "not valid", prepare: writePeer(`{"session_id":`)},
		{name: "peer metadata of another session", present: true, unread: "names session", prepare: writePeer(strings.ReplaceAll(peer, session, "fedcba9876543210fedcba9876543210"))},
		{name: "empty peer metadata", present: true, unread: "not valid", prepare: writePeer("")},
		{name: "blank peer metadata", present: true, unread: "not valid", prepare: writePeer(" \n")},
		{name: "peer metadata with a NUL byte", present: true, unread: "not valid", prepare: writePeer(peer[:20] + "\x00" + peer[20:])},
		{name: "peer metadata and more", present: true, unread: "trailing data", prepare: writePeer(peer + `{}`)},
		{name: "peer metadata that ends like the probe", present: true, unread: "trailing data", prepare: writePeer(peer + "\n\"ok\"\n")},
		{name: "peer metadata that says ok", present: true, unread: "not valid", prepare: writePeer(`"ok"`)},
		{name: "peer metadata that says unreadable", present: true, unread: "not valid", prepare: writePeer(`"unreadable"`)},
		{name: "a link to no peer metadata", present: true, unread: "could not be read", prepare: func() {
			requireNoError(t, os.Remove(peerPath))
			requireNoError(t, os.Symlink("peer.missing", peerPath))
		}},
		{name: "peer metadata whose lookup fails", present: true, unread: "could not be read", prepare: func() {
			requireNoError(t, os.Remove(peerPath))
			requireNoError(t, os.Symlink(core.WorkerPeerFile, peerPath))
		}},
		{name: "a marker whose text is the absent answer", fails: true, prepare: func() {
			requireNoError(t, os.Remove(peerPath))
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
		if (workspace.unread == nil) != (step.unread == "") || workspace.unread != nil && !strings.Contains(workspace.unread.Error(), step.unread) {
			t.Errorf("%s: peer.json unread %v, want %q", step.name, workspace.unread, step.unread)
		}
		if gotWorkspace := ""; workspace.path != nil {
			gotWorkspace = *workspace.path
			if gotWorkspace != step.workspace {
				t.Errorf("%s: workspace %q, want %q", step.name, gotWorkspace, step.workspace)
			}
		} else if step.workspace != "" {
			t.Errorf("%s: no workspace, want %q", step.name, step.workspace)
		}
	}
}
