package daemon

import (
	"errors"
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
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// An incompatible target or lack of a verified recovery copy is a refusal.
// A missing environment binding prevents the controller from checking at all.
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
	logs := captureLifecycleLogs(t)
	refused = runResumePreflight(config, state, id, nil, "podman", false, new(atomic.Bool))
	unavailable, ok = refused.Value.(server.PreflightResumeUnavailable)
	if refused.Failed || !ok || !strings.Contains(unavailable.Detail, "No recovery copy could be verified") {
		t.Fatalf("an unreadable recovery copy answered %#v", refused)
	}
	french = unavailable.Words.In(l10n.For("fr"))
	if french == unavailable.Detail || strings.Contains(french, "read mirror manifest") || strings.Contains(unavailable.Detail, "read mirror manifest") {
		t.Errorf("expected localized recovery guidance without the read error: %q, %q", unavailable.Detail, french)
	}
	if !strings.Contains(logs.String(), "read mirror manifest") {
		t.Errorf("the log loses why verification failed: %s", logs.String())
	}

	state.EnvironmentOwners.Remove(id)
	failed := runResumePreflight(config, state, id, nil, "podman", false, new(atomic.Bool))
	controllerFailure, ok := failed.Err.(server.PreflightFailureController)
	if !failed.Failed || !ok || !strings.Contains(controllerFailure.Message, "environment owner binding") {
		t.Fatalf("a missing environment binding answered %#v", failed)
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
	// The isolated child normally supplies its own worker. Exercise resolution
	// with neither a worker override nor an inherited checksum.
	for _, key := range []string{"MJ_WORKER_BINARY", "MJ_WORKER_DIR", "MJ_WORKER_SHA256"} {
		resumeMust(t, os.Unsetenv(key))
	}
	t.Setenv("MJ_WORKER_URL", "https://private-worker.invalid/{target}")
	session := runtimeTestSession("0123456789abcdef0123456789abcdef", core.DefaultWorkspaceID, core.SessionStateStopped)
	session.TargetTemplateID = agreementChangedTarget
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &archive
	saveAgreementSessions(t, session)
	f := startAgreementRuntime(t)
	profile, target := session.LastProfile, session.TargetTemplateID
	for _, tc := range []struct{ name, key, value, remedy string }{
		{"missing checksum", "", "", "unset MJ_WORKER_URL"},
		{"malformed checksum", "MJ_WORKER_SHA256", "private-digest", "unset MJ_WORKER_URL"},
		{"missing binary", "MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "private-binary"), "unset MJ_WORKER_BINARY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			web := f.web(session.ID, &profile, target)
			tui := f.tui(session.ID, &profile, target)
			resume := resumeAnswer(f.state.ResumeSession(t.Context(), request(session, profile, target)))
			if resume.kind != "refused" || !strings.Contains(resume.words, tc.remedy) || strings.Contains(resume.words, "private-") {
				t.Fatalf("Resume answered %s, want path-safe instructions to %s", resume, tc.remedy)
			}
			if tc.key != "MJ_WORKER_BINARY" && !strings.Contains(resume.words, "MJ_WORKER_SHA256") {
				t.Errorf("the refusal omits the required checksum setting: %s", resume)
			}
			wantRefusal(t, "web preflight", web, resume.words)
			wantRefusal(t, "terminal preflight", tui, resume.words)
			wantRefusal(t, "launch", resumeAnswer(checkLaunchWorkerSource(target, session.BundleID)), resume.words)
		})
	}
	// A valid local override precedes the still-unusable download settings.
	local := filepath.Join(t.TempDir(), "worker")
	resumeMust(t, os.WriteFile(local, workerstaging.StampedWorker([]byte("worker")), 0o700))
	t.Setenv("MJ_WORKER_BINARY", local)
	wantReady(t, "web preflight", f.web(session.ID, &profile, target))
	wantReady(t, "terminal preflight", f.tui(session.ID, &profile, target))
}

func TestLaunchWorkerSourceSeparatesReplacedControllerFromPinIO(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for _, key := range []string{"MJ_WORKER_BINARY", "MJ_WORKER_DIR", "MJ_WORKER_URL"} {
		resumeMust(t, os.Unsetenv(key))
	}
	const target = agreementChangedTarget
	const req = workerstaging.WorkerBinaryRequirementPortableLinux
	_, cause := workerstaging.WorkerBinaryPrerequisiteForCurrent("x86_64", req, "/private-controller/mj", func(string) bool { return false })
	err := controller.WorkerSourceRefusal(target, cause)
	refusal, ok := core.RefusalOf(err)
	if !ok || !errors.Is(err, cause) || !strings.Contains(refusal.Message(), "Restart the Mjolnir daemon") || strings.Contains(refusal.Message(), "private-controller") {
		t.Fatalf("expected path-safe restart guidance with the original cause, got %v", err)
	}

	saveAgreementSessions(t)
	// The startup pin points at a directory. Its read error is private
	// diagnostic context, never a caller refusal.
	dir := t.TempDir()
	entries := map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{}
	arches, err := workerstaging.PreflightArchitectures(controller.ResumeCompatibilityConfig().Targets[target])
	resumeMust(t, err)
	for _, arch := range arches {
		entries[workerstaging.WorkerBinarySourceKey{Arch: arch, Requirement: req}] = workerstaging.WorkerBinarySourceResult{
			Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: dir},
		}
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: entries})
	err = checkLaunchWorkerSource(target, "")
	var pathErr *os.PathError
	if _, refused := core.RefusalOf(err); refused || !errors.As(err, &pathErr) || pathErr.Path != dir {
		t.Fatalf("expected a private pin read error, got %v", err)
	}
}
