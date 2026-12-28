package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A target the session cannot use is a reason, in the reader's language, not
// to resume there. A recovery copy the controller cannot read is not: the
// controller could not check, and the read error stays in its log.
func TestAResumePreflightTellsARefusalFromACheckThatFailed(t *testing.T) {
	const child = "MJ_TEST_PHONE_RESUME_PREFLIGHT_FAILURES"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	checkout, _, _ := controller.CheckoutWithNetworkRemote(t)
	config, state, id := phoneRawMirrorSession(t, checkout, controller.FixtureFetchURL, true)

	refused := runResumePreflight(config, state, id, nil, "ssh-bare", false, new(atomic.Bool))
	unavailable, ok := refused.Value.(server.PreflightResumeUnavailable)
	if refused.Failed || !ok {
		t.Fatalf("an incompatible target answered %#v", refused)
	}
	french := unavailable.Words.In(l10n.For("fr"))
	if french == unavailable.Words.English() || !strings.Contains(french, checkout) {
		t.Errorf("the refusal is not worded for a French reader: %q", french)
	}

	if err := os.RemoveAll(core.CurrentDataLayout().SessionMirrorBuildDir(id, "")); err != nil {
		t.Fatal(err)
	}
	failed := runResumePreflight(config, state, id, nil, "podman", false, new(atomic.Bool))
	controllerFailure, ok := failed.Err.(server.PreflightFailureController)
	if !failed.Failed || !ok {
		t.Fatalf("an unreadable recovery copy answered %#v", failed)
	}
	if !strings.Contains(controllerFailure.Message, "read mirror manifest") {
		t.Errorf("the log loses why the check failed: %q", controllerFailure.Message)
	}
}

// A conversion the recovery copy cannot make is a reason, in the reader's
// language, not to resume there, and it does not repeat the recorded origin.
func TestAResumePreflightWordsAConversionItsRecoveryCopyCannotMake(t *testing.T) {
	const child = "MJ_TEST_PHONE_RESUME_PREFLIGHT_NO_NETWORK_ORIGIN"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	checkout, _, remote := controller.CheckoutWithNetworkRemote(t)
	config, state, id := phoneRawMirrorSession(t, checkout, remote, true)
	result := runResumePreflight(config, state, id, nil, "podman", false, new(atomic.Bool))
	unavailable, ok := result.Value.(server.PreflightResumeUnavailable)
	if result.Failed || !ok || strings.Contains(unavailable.Detail, remote) {
		t.Fatalf("a recovery copy without a network origin answered %#v", result)
	}
	if spanish := unavailable.Words.In(l10n.For("es")); spanish == "" || spanish == unavailable.Detail {
		t.Errorf("the refusal is not worded for a Spanish reader: %q", spanish)
	}
}

func TestResumePreflightsAgreeWithResumeForMissingWorkerBinary(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
	session := runtimeTestSession("0123456789abcdef0123456789abcdef", core.DefaultWorkspaceID, core.SessionStateStopped)
	session.TargetTemplateID = agreementChangedTarget
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &archive
	saveAgreementSessions(t, session)
	f := startAgreementRuntime(t)
	profile, target := session.LastProfile, session.TargetTemplateID
	web := f.web(session.ID, &profile, target)
	tui := f.tui(session.ID, &profile, target)
	err := f.state.ResumeSession(t.Context(), request(session, profile, target))
	resume := resumeAnswer(err)
	if resume.kind != "refused" || strings.Contains(resume.words, "missing-worker") || !strings.Contains(resume.words, "MJ_WORKER_BINARY") || !strings.Contains(resume.words, "unset") || strings.Contains(resume.words, "MJ_WORKER_DIR") {
		t.Errorf("Resume answered %s, want path-safe instructions to fix or unset the override", resume)
	}
	wantRefusal(t, "web preflight", web, resume.words)
	wantRefusal(t, "terminal preflight", tui, resume.words)
}
