// Port of the tests in mj-checkpoint/src/checkpoint/native_scan.rs.

package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// antigravityBrain is the directory per conversation beside the databases.
const antigravityBrain = "antigravity-cli/brain"

// antigravityScratch is the agent's own working directory inside a
// conversation's `brain`.
func antigravityScratch(sessionID string) string {
	return core.Join(core.Join(antigravityBrain, sessionID), "scratch")
}

func TestAntigravityCaptureRequiresItsOwnConversationAndKeepsLegacyPayload(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	id := "literal-id"
	brain := core.Join(antigravityBrain, id)
	log := core.Join(brain, "transcript.jsonl")
	other := core.Join(antigravityConversations, "other.pb")
	for _, directory := range []string{brain, antigravityConversations} {
		if err := os.MkdirAll(filepath.Join(home, directory), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, log), []byte("transcript"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, other), []byte("unrelated conversation"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := CollectNativeArtifacts(core.HarnessKindAntigravity, home, id, false)
	if err == nil || !strings.Contains(err.Error(), NoSessionArtifacts) {
		t.Fatalf("collect without the conversation: %v", err)
	}

	conversation := core.Join(antigravityConversations, id+".pb")
	if err := os.WriteFile(filepath.Join(home, conversation), []byte("legacy conversation"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(home, antigravityScratch(id), "copy")
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	// Hard-won: suspend failed with "archive manifest is too large" when
	// an agent's scratch held 260,000 files, each captured as a payload.
	if err := os.WriteFile(filepath.Join(scratch, "Cargo.lock"), []byte("throwaway copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	artifacts := checkpointMust(CollectNativeArtifacts(core.HarnessKindAntigravity, home, id, false))(t)
	if got, want := nativeArtifactPaths(artifacts), []string{log, conversation}; !checkpointSamePaths(got, want) {
		t.Fatalf("artifacts %q, want %q", got, want)
	}
}

// Copilot CLI 1.0.128 keeps a session in `session-state/<ID>/`, writes its
// conversation at the first prompt, and holds locks beside and inside that
// directory that must not travel with the session.
func TestCopilotCaptureTakesItsSessionDirectoryWithoutLocks(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	id := "bf74cccc-2449-4dd6-991a-c222afffde6c"
	session := core.Join("session-state", id)
	write := func(relative string) {
		path := filepath.Join(home, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(relative), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	kept := []string{
		core.Join(session, "workspace.yaml"),
		core.Join(session, "checkpoints/index.md"),
		core.Join(session, "files/plan.md"),
		core.Join(session, "rewind-file-snapshots/tracking.json"),
	}
	for _, relative := range append([]string{
		core.Join(session, ".workspace-fork.lock"),
		core.Join(session, "inuse.4242.lock"),
		"session-state/.session-operation-locks/" + id + ".lock",
		"session-state/7e755b9c-3153-4032-9117-4913e7e9c2b9/events.jsonl",
		"session-store.db",
		"logs/process-1797496364329-81997.log",
	}, kept...) {
		write(relative)
	}
	// `session/new` alone leaves no conversation to keep.
	if _, err := CollectNativeArtifacts(core.HarnessKindCopilot, home, id, false); err == nil || !strings.Contains(err.Error(), NoSessionArtifacts) {
		t.Fatalf("collect before the first prompt: %v", err)
	}

	events := core.Join(session, "events.jsonl")
	write(events)
	kept = append(kept, events)
	artifacts := checkpointMust(CollectNativeArtifacts(core.HarnessKindCopilot, home, id, false))(t)
	got := nativeArtifactPaths(artifacts)
	slices.Sort(got)
	slices.Sort(kept)
	if !checkpointSamePaths(got, kept) {
		t.Fatalf("artifacts %q, want %q", got, kept)
	}
}

func TestVibeCaptureKeepsCommittedGenerationsAndJournal(t *testing.T) {
	home := t.TempDir()
	const id = "conversation"
	session := "logs/session/unified/" + id + "/"
	// Without these Vibe answers `plugin_snapshot_unavailable` on resume.
	plugins := []string{"logs/session/plugins/blobs/01/01b3", "logs/session/plugins/manifests/0a/0ad0"}
	write := func(relative string) {
		path := filepath.Join(home, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(relative), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		session + "meta.json",
		session + "generations/.staging-incomplete/manifest.json",
		session + "journal/writer.lock",
		"logs/session/active/" + id + ".lock",
		"logs/session/unified/other/journal/0000.jsonl",
		"logs/session/plugins/packages/0a/0ad0/plugin.json",
		"logs/session/plugins/data/" + id + "/.install-keys.json",
		"logs/session/plugins/tmp/partial",
		plugins[0], plugins[1],
	} {
		write(path)
	}
	if _, err := CollectNativeArtifacts(core.HarnessKindVibe, home, id, false); err == nil || !strings.Contains(err.Error(), NoSessionArtifacts) {
		t.Fatalf("collected an uncommitted conversation: %v", err)
	}

	kept := []string{
		plugins[0], plugins[1],
		session + "CURRENT",
		session + "chunks/0000.json",
		session + "generations/0000/manifest.json",
		session + "journal/0000.jsonl",
		session + "meta.json",
	}
	for _, path := range kept {
		write(path)
	}
	artifacts := checkpointMust(CollectNativeArtifacts(core.HarnessKindVibe, home, id, false))(t)
	got := nativeArtifactPaths(artifacts)
	slices.Sort(got)
	if !checkpointSamePaths(got, kept) {
		t.Fatalf("artifacts %q, want %q", got, kept)
	}
}
