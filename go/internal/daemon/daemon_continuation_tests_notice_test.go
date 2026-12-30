// Port of mj-daemon/src/daemon/continuation/tests.rs, lines 1090 to 1540
// (dmn-t2): the quota notices that may leave the daemon, and who owns a
// session when the tick decides to keep a timed recovery.

package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"

	"github.com/BurntSushi/toml"
)

// privateQuotaMoveError is `private_quota_move_error`: a real TOML diagnostic
// that carries a credential, under the context a failed read gives it.
func privateQuotaMoveError(t *testing.T) error {
	t.Helper()
	text := `experimental_bearer_token = "quota-secret-canary" unexpected`
	var value map[string]any
	_, refused := toml.Decode(text, &value)
	if refused == nil {
		t.Fatal("the fixture TOML parsed")
	}
	cause := core.TOMLDocumentError(text, refused)
	err := &errorContext{message: "read /private/profile/config.toml on secret-ssh-host", cause: cause}
	if !strings.Contains(strings.Join(core.ErrorChain(err), ": "), "quota-secret-canary") {
		t.Fatalf("the real TOML diagnostic carries the credential: %v", core.ErrorChain(err))
	}
	return err
}

// Hard-won: #1470: raw preparation diagnostics leaked credentials through the quota recovery command.
func TestQuotaMovePreparationNoticesOnlyExposeCertifiedDiagnostics(t *testing.T) {
	for _, safetyRefusal := range []bool{false, true} {
		var r core.QuotaRecovery
		setNotice(&r, l10n.Msg("%s", "Quota."))
		var refusal core.Refusal
		if safetyRefusal {
			refusal = core.RefusalPrecondition("A sub-agent would be stopped").WithCode(controller.QuotaMoveSafetyRefusal)
		} else {
			refusal = core.RefusalPrecondition("private refusal quota-secret-canary")
		}
		base := privateQuotaMoveError(t)
		err := &errorContext{message: refusal.Message(), cause: base, value: refusal}
		preparationRefused(&r, "one", "destination", err, "prepare-reference")
		raw, e := json.Marshal(r)
		if e != nil {
			t.Fatal(e)
		}
		notice := string(raw)
		if strings.Contains(notice, "quota-secret-canary") {
			t.Fatalf("%s", notice)
		}
		expected := "prepare-reference"
		if safetyRefusal {
			expected = "A sub-agent would be stopped"
		}
		if !strings.Contains(r.Notice, expected) {
			t.Fatalf("%s", notice)
		}
	}
}

func TestAnAppendedErrorIsCutOnACharacterBoundaryWithinTheWorkerLimit(t *testing.T) {
	var r core.QuotaRecovery
	setNotice(&r, l10n.Msg("%s", "Quota."))
	appendNotice(&r, l10n.Msg("%s", "short error."))
	if r.Notice != "Quota. short error." {
		t.Fatal(r.Notice)
	}
	appendNotice(&r, l10n.Msg("%s", strings.Repeat("é", 5000)))
	notice := r.Notice
	if len(notice) > noticeBytes {
		t.Fatalf("%d bytes", len(notice))
	}
	if !strings.HasSuffix(notice, "\n…") {
		t.Fatalf("the cut text does not end with an ellipsis: %q", notice[len(notice)-20:])
	}
	if !isValidUTF8(notice) {
		t.Fatal("the cut text is not valid UTF-8")
	}

	setNotice(&r, l10n.Msg("%s", strings.Repeat("x", noticeBytes)))
	appendNotice(&r, l10n.Msg("%s", "more"))
	if len(r.Notice) != noticeBytes || !strings.HasSuffix(r.Notice, "\n…") {
		t.Fatalf("unexpected cut at %d bytes", len(r.Notice))
	}
}

func isValidUTF8(text string) bool {
	return strings.ToValidUTF8(text, "�") == text
}

// The tick decides whether to keep a timed quota record from one `claim`, so a
// Move that fails between two reads cannot make a free session look owned.
// Each answer below reads the lifecycle entry, the Move owner, and the setting.
func TestClaimReadsTheSessionOwnerOnce(t *testing.T) {
	state := testRuntimeState(t)
	const session = "claim-session"
	claimNow := func() claim { return continuationClaim(state, session) }
	describe := func(value claim) string {
		return fmt.Sprintf("%d", int(value))
	}
	if got := claimNow(); got != claimBlocked {
		t.Fatalf("a session the controller does not know is not claimable: %s", describe(got))
	}
	records := core.NewStateState()
	records.Sessions.Insert(session, store.CheckpointTestSession(session))
	for _, kind := range []core.SubagentKind{core.SubagentKindWorker, core.SubagentKindOracle, core.SubagentKindReviewer} {
		id := "claim-" + string(kind)
		records.Sessions.Insert(id, store.CheckpointTestSession(id))
		relation := runtimeTestSubagent(id, "claim-parent")
		relation.Kind = kind
		records.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installController(controller.Controller{Config: core.DefaultConfig(), State: records})
		return struct{}{}
	})
	if got := claimNow(); got != claimAllowed {
		t.Fatalf("a known, idle session is claimable: %s", describe(got))
	}

	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle[session] = lifecycleControlOperation(lifecycleKindResume, NewLifecycleControl())
		return struct{}{}
	})
	if got := claimNow(); got != claimBlocked {
		t.Fatalf("another lifecycle owns the session: %s", describe(got))
	}

	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle[session] = lifecycleControlOperation(lifecycleKindMove, NewLifecycleControl())
		return struct{}{}
	})
	if got := claimNow(); got != claimMove {
		t.Fatalf("a Move lifecycle owns the session: %s", describe(got))
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		delete(owner.lifecycle, session)
		return struct{}{}
	})

	// The Move owner alone, before its lifecycle entry exists or after the
	// entry is gone, is still a Move.
	guard, err := sessionruntime.ReserveMoveMutation(session)
	if err != nil {
		t.Fatal(err)
	}
	if got := claimNow(); got != claimMove {
		t.Fatalf("the Move owner alone still owns the session: %s", describe(got))
	}
	guard.Close()
	if got := claimNow(); got != claimAllowed {
		t.Fatalf("the session is free again once the Move owner is gone: %s", describe(got))
	}
	for _, test := range []struct {
		kind core.SubagentKind
		want claim
	}{
		{core.SubagentKindWorker, claimAllowed},
		{core.SubagentKindOracle, claimAllowed},
		{core.SubagentKindReviewer, claimBlocked},
	} {
		if got := continuationClaim(state, "claim-"+string(test.kind)); got != test.want {
			t.Fatalf("%s child claim = %s, want %s", test.kind, describe(got), describe(test.want))
		}
	}
}
