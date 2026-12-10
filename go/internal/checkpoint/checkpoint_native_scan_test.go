// Port of the tests in mj-checkpoint/src/checkpoint/native_scan.rs.

package checkpoint

import (
	"os"
	"path/filepath"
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
