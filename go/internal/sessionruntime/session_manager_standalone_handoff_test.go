// Port of installed_prompt_handoff_is_journaled_and_persisted_without_a_user_turn
// from mj-session-runtime/src/session_manager/tests.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestInstalledPromptHandoffIsJournaledAndPersistedWithoutAUserTurn(t *testing.T) {
	const child = "MJ_TEST_PROMPT_HANDOFF_PERSISTENCE_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestInstalledPromptHandoffIsJournaledAndPersistedWithoutAUserTurn")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relayRoot := smRelayRoot(t)
	target := LeasedRelayTarget(relayRoot)
	connection, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	source, err := transcript.CanonicalSessionFromMaterialized(&connection.Materialized)
	if err != nil {
		t.Fatal(err)
	}
	text := transcript.ModelHandoffOpening +
		"verified model handoff\n\n<retained_recent_context>\nrecent work</retained_recent_context>"
	marked, err := transcript.EncodeHandoff(&source, text)
	if err != nil {
		t.Fatal(err)
	}

	if err := connection.InstallPromptContext(ctx, marked); err != nil {
		t.Fatal(err)
	}

	canonical, err := transcript.CanonicalSessionFromMaterialized(&connection.Materialized)
	if err != nil {
		t.Fatal(err)
	}
	reusable, ok := transcript.ReusableHandoff(&canonical)
	if !ok {
		t.Fatal("the installed handoff is not reusable")
	}
	wantSummary := "verified model handoff\n\n<retained_recent_context>\nrecent work</retained_recent_context>"
	if reusable.Summary != wantSummary {
		t.Fatalf("summary %q, want %q", reusable.Summary, wantSummary)
	}
	if len(canonical.Transcript) != 0 {
		t.Fatalf("the handoff opened a user turn: %d transcript items", len(canonical.Transcript))
	}
	log, err := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
	hasRequest := func(method string) bool {
		for _, request := range requests {
			if request == method {
				return true
			}
		}
		return false
	}
	if !hasRequest("submit") {
		t.Fatalf("the handoff was not journaled as a submit: %s", log)
	}
	if hasRequest("install_prompt_context") {
		t.Fatalf("the handoff used the install request: %s", log)
	}
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}
