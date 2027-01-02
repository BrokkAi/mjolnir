package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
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

	refused := runResumePreflight(t.Context(), config, state, id, nil, "ssh-bare", false, new(atomic.Bool))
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
	refused = runResumePreflight(t.Context(), config, state, id, nil, "podman", false, new(atomic.Bool))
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
	failed := runResumePreflight(t.Context(), config, state, id, nil, "podman", false, new(atomic.Bool))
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
	result := runResumePreflight(t.Context(), config, state, id, nil, "podman", false, new(atomic.Bool))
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

const (
	parkedDirectoryRefusal       = "This session is parked, so it wakes in the directory it already uses. Resume it without choosing another working directory."
	failedLaunchDirectoryRefusal = "Retry launch uses the session's stored launch request. Retry without choosing another working directory."
	runningDirectoryRefusal      = "This session is already running in its working directory. Another working directory applies only when a stopped session resumes."
)

// attachedPreflightFixture is a stopped session attached to directory on the
// named bare target, with no environment of its own.
func attachedPreflightFixture(t *testing.T, target, directory string) (core.Config, core.StateState, string) {
	t.Helper()
	config := controller.ResumeCompatibilityConfig()
	session := controller.RawSessionOn(target, directory)
	recordRuntime(&session, config)
	// Admission refuses a stopped session that has no copy to restore, so an
	// offer to choose another directory needs a verified one.
	archive := controller.WriteCheckpointGateArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &archive
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	return config, state, session.ID
}

// recordRuntime records the target's settings on the session, as provisioning
// does. Without them Resume cannot tell which system the session ran on, and
// refuses to bring it to a Windows host.
func recordRuntime(session *core.SessionRecord, config core.Config) {
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets[session.TargetTemplateID])
	session.TargetRuntime = &settings
}

// directoryProbeExecutor answers every command with one scripted outcome, as
// a target does for the directory probe, and records what was asked.
type directoryProbeExecutor struct {
	core.ProcessExecutor
	output   core.CommandOutput
	err      error
	purposes []string
}

func (e *directoryProbeExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	e.purposes = append(e.purposes, cmd.Purpose)
	return e.output, e.err
}

// requireMissingDirectory checks the wire answer: a resume whose attached
// directory is confirmed gone answers with that directory and the target, not
// with prose.
func requireMissingDirectory(t *testing.T, result resumePreflightResult, directory, target string) {
	t.Helper()
	if result.Failed {
		t.Fatalf("got a failed preflight %#v, want missing-directory", result)
	}
	encoded, err := json.Marshal(result.Value)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"kind": "missing-directory", "original_directory": directory, "target_id": target}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %v", encoded, want)
	}
}

func requireReady(t *testing.T, what string, result resumePreflightResult) {
	t.Helper()
	if _, ok := result.Value.(server.PreflightResumeReady); result.Failed || !ok {
		t.Fatalf("%s answered %#v, want ready", what, result)
	}
}

// Only a confirmed absence on the same bare target warrants the replacement
// command. A failed probe or a file at the path cannot establish absence.
func TestResumePreflightGivesReplacementGuidanceOnlyOnConfirmedAbsence(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	t.Run("local directory", func(t *testing.T) {
		directory := filepath.Join(t.TempDir(), "work tree")
		config, state, id := attachedPreflightFixture(t, "local-bare", directory)
		ask := func() resumePreflightResult {
			return runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "local-bare", false, core.ProcessExecutor{})
		}
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		requireReady(t, "a directory that exists", ask())
		if err := os.Remove(directory); err != nil {
			t.Fatal(err)
		}
		requireMissingDirectory(t, ask(), directory, "local-bare")
		if err := os.WriteFile(directory, []byte("a file"), 0o600); err != nil {
			t.Fatal(err)
		}
		requireReady(t, "a file at the path", ask())
	})

	t.Run("ssh directory", func(t *testing.T) {
		const directory = "/home/dev/project"
		for _, tc := range []struct {
			name    string
			probe   directoryProbeExecutor
			missing bool
		}{
			{"absent", directoryProbeExecutor{output: core.CommandOutput{Stdout: []byte("absent\n")}}, true},
			{"present", directoryProbeExecutor{output: core.CommandOutput{Stdout: []byte("present\n")}}, false},
			{"file at the path", directoryProbeExecutor{output: core.CommandOutput{Stdout: []byte("not-directory\n")}}, false},
			{"permission denied", directoryProbeExecutor{output: core.CommandOutput{Status: 1, Stderr: []byte("Permission denied")}}, false},
			{"unreachable host", directoryProbeExecutor{err: os.ErrDeadlineExceeded}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				config, state, id := attachedPreflightFixture(t, "ssh-bare", directory)
				probe := tc.probe
				result := runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "ssh-bare", false, &probe)
				if tc.missing {
					requireMissingDirectory(t, result, directory, "ssh-bare")
				} else {
					requireReady(t, tc.name, result)
				}
			})
		}
	})

	t.Run("retained ssh host-bare placement", func(t *testing.T) {
		const directory = "/home/dev/project"
		absent := directoryProbeExecutor{output: core.CommandOutput{Stdout: []byte("absent\n")}}
		// A kept environment records the host it ran on. The configured
		// ssh-bare target still naming that host is the placement the
		// session keeps; one repointed at another host is not, however
		// absent the directory looks from there.
		retained := func(configuredHost string) (core.Config, core.StateState, string) {
			config, state, id := attachedPreflightFixture(t, "ssh-bare", directory)
			template := config.Targets["ssh-bare"].(core.TargetTemplateSshBare)
			runtime := core.TargetRuntimeSettingsFromTemplate(template)
			runtime.Kind = "ssh-host-bare"
			session := *state.Sessions.GetShared(id)
			session.State = core.SessionStateError
			session.Target = core.TargetLocatorSshHostBare{Host: template.SSH.Host, DataRoot: "/var/lib/mj"}
			session.TargetRuntime = &runtime
			state.Sessions.Insert(id, session)
			template.SSH.Host = configuredHost
			config.Targets["ssh-bare"] = template
			return config, state, id
		}
		config, state, id := retained("builder")
		probe := absent
		requireMissingDirectory(t, runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "ssh-bare", false, &probe), directory, "ssh-bare")
		config, state, id = retained("other-builder")
		probe = absent
		requireReady(t, "a target repointed at another host", runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "ssh-bare", false, &probe))
	})

	t.Run("borrowed checkout", func(t *testing.T) {
		// A sub-agent that works in its parent's directory has no directory of
		// its own to replace, even when the parent's is gone.
		config, state, parentID := attachedPreflightFixture(t, "local-bare", filepath.Join(t.TempDir(), "gone"))
		child := *state.Sessions.GetShared(parentID)
		child.ID = "0123456789abcdef0123456789abcde1"
		state.EnvironmentOwners.Insert(child.ID, parentID)
		state.Sessions.Insert(child.ID, child)
		requireReady(t, "a borrowed checkout", runResumePreflightWithExecutor(t.Context(), config, state, child.ID, nil, "local-bare", false, core.ProcessExecutor{}))
		// The control: the owner's own directory is gone and is asked for.
		owner := state.Sessions.GetShared(parentID)
		requireMissingDirectory(t, runResumePreflightWithExecutor(t.Context(), config, state, parentID, nil, "local-bare", false, core.ProcessExecutor{}), *owner.ProjectDirectory, "local-bare")
	})

	t.Run("sessions that are not attached", func(t *testing.T) {
		// A managed worktree whose directory is gone from the disk is not an
		// attached directory the user can replace.
		config, state, _ := attachedPreflightFixture(t, "local-bare", filepath.Join(t.TempDir(), "gone"))
		managed := controller.ManagedRawSession(core.ManagedWorktreeTargetLocal{})
		recordRuntime(&managed, config)
		state.EnvironmentOwners.Insert(managed.ID, managed.ID)
		state.Sessions.Insert(managed.ID, managed)
		requireReady(t, "a managed worktree", runResumePreflightWithExecutor(t.Context(), config, state, managed.ID, nil, "local-bare", false, core.ProcessExecutor{}))
	})

	t.Run("another target", func(t *testing.T) {
		// The directory belongs to the session's own target; asked about
		// another one, the session is not resumed in place.
		config, state, id := attachedPreflightFixture(t, "local-bare", filepath.Join(t.TempDir(), "gone"))
		result := runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "podman", false, core.ProcessExecutor{})
		if _, offered := result.Value.(server.PreflightResumeMissingDirectory); offered {
			t.Fatalf("got %#v, want no request for another directory on a different target", result)
		}
		if runtime.GOOS == "windows" {
			// The container runs Linux, which is refused before anything else.
			want := "Resuming between Windows and another operating system is not supported because checkout and harness state compatibility has not been proven (#1957). Resume on the original target instead."
			if answer, ok := result.Value.(server.PreflightResumeUnavailable); result.Failed || !ok || answer.Detail != want || answer.Words.English() != want {
				t.Fatalf("got %#v, want unavailable %q", result, want)
			}
		}
	})
}

// cancelAfterProbe answers the directory probe "absent" and then cancels the
// request, so the recovery copy is verified for a request that is gone.
type cancelAfterProbe struct {
	core.ProcessExecutor
	cancel context.CancelFunc
}

func (e cancelAfterProbe) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	e.cancel()
	return core.CommandOutput{Stdout: []byte("absent\n")}, nil
}

// An abandoned request stops reading the recovery copy and gives up its
// preflight slot, and the cancellation is not logged as a failure.
func TestAbandonedMissingDirectoryPreflightStopsVerifyingAndReleasesItsSlot(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const directory = "/home/dev/project"
	logs, _ := captureFailureEvents(t)

	// Without cancellation the fixture reaches the verified copy and offers
	// another directory, so the cancelled run below stops at that step.
	config, state, id := attachedPreflightFixture(t, "ssh-bare", directory)
	probe := directoryProbeExecutor{output: core.CommandOutput{Stdout: []byte("absent\n")}}
	requireMissingDirectory(t, runResumePreflightWithExecutor(t.Context(), config, state, id, nil, "ssh-bare", false, &probe), directory, "ssh-bare")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := runResumePreflightWithExecutor(ctx, config, state, id, nil, "ssh-bare", false, cancelAfterProbe{cancel: cancel})
	if !result.Failed {
		t.Fatalf("a cancelled request answered %#v, want no answer", result)
	}

	// The same work under the backend's slot: it ends, and the slot is free.
	slots := async.NewSemaphore(1)
	slot, err := slots.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	_, err = cancellableBlocking(ctx, slot, func(*atomic.Bool) resumePreflightResult {
		return runResumePreflightWithExecutor(ctx, config, state, id, nil, "ssh-bare", false, cancelAfterProbe{cancel: cancel})
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled preflight failed with %v, want the cancellation", err)
	}
	waiting, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	next, err := slots.Acquire(waiting)
	if err != nil {
		t.Fatalf("the abandoned preflight kept its slot: %v", err)
	}
	next.Release()
	if got := logs.String(); got != "" {
		t.Fatalf("a cancelled preflight logged %q", got)
	}
}

// Resume refuses a replacement directory where nothing is restored: a parked
// wake, the retry of a failed first launch, and a session that is already
// running. Each refusal is final, because repeating the request cannot help,
// and each leaves the request that names no directory as it was.
func TestResumeRefusesAReplacementDirectoryWhereNothingIsRestored(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parked := agreementSession("b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1", core.SessionStateParked)
	failed := agreementSession("b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b2", core.SessionStateError)
	failed.Target = nil
	running := agreementSession("b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b3", core.SessionStateRunning)
	saveAgreementSessions(t, parked, failed, running)
	f := startAgreementRuntime(t)
	replacement := filepath.Join(t.TempDir(), "elsewhere")

	for _, tc := range []struct {
		name    string
		session core.SessionRecord
		want    string
		// resume starts the request: a parked wake and a failed launch refuse
		// before admission, a running session under it.
		resume func(client.ResumeSessionRequest) preflightAnswer
	}{
		{"parked", parked, parkedDirectoryRefusal, f.resume},
		{"failed launch", failed, failedLaunchDirectoryRefusal, f.resume},
		{"running", running, runningDirectoryRefusal, func(request client.ResumeSessionRequest) preflightAnswer {
			return resumeAnswer(f.state.ResumeSession(t.Context(), request))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.t = t
			named := request(tc.session, tc.session.LastProfile, tc.session.TargetTemplateID)
			named.ProjectDirectory = &replacement
			got := tc.resume(named)
			wantRefusal(t, "Resume", got, tc.want)
			if !got.final {
				t.Errorf("the refusal is not final: %s", got)
			}
			// Without a directory the same request is not refused for one.
			if again := tc.resume(request(tc.session, tc.session.LastProfile, tc.session.TargetTemplateID)); again.words == tc.want {
				t.Errorf("a request without a directory was refused as %q", again.words)
			}
		})
	}
}

// A Resume that must run again after a daemon restart reads its request back
// from the intent row it stored, and the replacement directory is part of it:
// without it the replay would resume in the directory that is gone. The same
// request keeps its directory into the options the store applies.
func TestResumeReplacementDirectoryIsStoredWithTheRequestAndReachesTheStore(t *testing.T) {
	directory := "/home/dev/moved project"
	original := resumeRequest("c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", "default", "codex", "local-bare")
	original.ProjectDirectory = &directory
	original.RestoreUncommittedEdits = true
	stored, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var replayed client.ResumeSessionRequest
	if err := json.Unmarshal(stored, &replayed); err != nil {
		t.Fatalf("replay reads %s: %v", stored, err)
	}
	if replayed.ProjectDirectory == nil || *replayed.ProjectDirectory != directory {
		t.Fatalf("replay read %v from %s", replayed.ProjectDirectory, stored)
	}
	if options := resumeOptions(replayed, nil, nil); !options.RestoreUncommittedEdits || options.ProjectDirectory == nil || *options.ProjectDirectory != directory {
		t.Fatalf("the store would apply %v", options.ProjectDirectory)
	}
	// A request that names none stores none, as older daemons wrote it.
	plain, err := json.Marshal(resumeRequest("c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", "default", "codex", "local-bare"))
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(plain, &members); err != nil {
		t.Fatal(err)
	}
	if _, present := members["project_directory"]; present {
		t.Fatalf("an absent directory was stored: %s", plain)
	}
}

// The bare-directory preflight says why a folder is plain, and the reason is
// the one Resume's saved-edit check refuses on, so a client that offers to
// restore saved edits into a directory agrees with the Resume it then asks for
// (#2429).
func TestNewPreflightPlainDirectoryAgreesWithTheSavedEditsCheck(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	git := func(dir string, args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		command.Dir = dir
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	plain, unborn, committed := t.TempDir(), t.TempDir(), t.TempDir()
	git(unborn, "init", "--quiet")
	git(committed, "init", "--quiet")
	git(committed, "commit", "--quiet", "--allow-empty", "-m", "first")
	config := controller.ResumeCompatibilityConfig()
	for _, tc := range []struct {
		name, directory string
		want            core.PlainDirectoryReason
	}{
		{"folder without a repository", plain, core.PlainDirectoryNoRepository},
		{"repository without a commit", unborn, core.PlainDirectoryNoCommit},
		{"committed checkout", committed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := tc.directory
			result, err := runNewPreflightWithExecutor(config, "", "local-bare", &directory, core.ProcessExecutor{})
			if err != nil || result.PlainDirectory != tc.want {
				t.Fatalf("preflight says %q (%v), want %q", result.PlainDirectory, err, tc.want)
			}
			// The wire form names the reason only for a plain folder.
			encoded, err := json.Marshal(result)
			if err != nil || strings.Contains(string(encoded), `"plain_directory"`) != (tc.want != "") || (tc.want != "" && !strings.Contains(string(encoded), `"plain_directory":"`+string(tc.want)+`"`)) {
				t.Fatalf("wrote %s (%v), want plain_directory %q", encoded, err, tc.want)
			}
			prepared, err := controller.PrepareDirectoryProject(config.Targets["local-bare"], directory, core.ProcessExecutor{})
			if err != nil || prepared.Plain != result.PlainDirectory {
				t.Fatalf("the saved-edits check reads %q (%v), the preflight %q", prepared.Plain, err, result.PlainDirectory)
			}
		})
	}
}
