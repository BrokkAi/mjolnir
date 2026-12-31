//go:build !windows

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The terminal's repository preflight asks for another directory exactly when
// the controller confirms the attached one gone (#2429), and its receipt is
// the one a launch into the replacement presents to Resume.
func TestResumeRepositoryPreflightAsksForAnotherDirectoryOnlyWhenTheAttachedOneIsGone(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	ask := func(r *replacementResume, target string) (core.ResumeRepositorySourcePreflight, error) {
		return r.ctl.PreflightResumeRepositorySources(t.Context(), r.id, nil, target, core.ProcessExecutor{})
	}
	want, _ := core.RefusalOf(noRecoveryCopyRefusal())
	requireRefused := func(t *testing.T, what string, err error) {
		t.Helper()
		got, ok := core.RefusalOf(err)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: error = %#v, want the no-recovery-copy refusal %#v", what, err, want)
		}
	}
	requireMissing := func(t *testing.T, r *replacementResume, hasEdits bool, receiptPrefix string) core.ResumeRepositorySourceReceipt {
		t.Helper()
		preflight, err := ask(r, "local-bare")
		requireNoError(t, err)
		missing, ok := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory)
		if !ok || missing.OriginalDirectory != r.original || missing.TargetID != "local-bare" ||
			missing.HasSavedUncommittedEdits != hasEdits || !strings.HasPrefix(missing.Receipt.CheckpointSha256, receiptPrefix) {
			t.Fatalf("preflight = %#v, want missing directory %q with saved edits %v and a %q receipt", preflight, r.original, hasEdits, receiptPrefix)
		}
		return missing.Receipt
	}
	// Resume accepts the receipt for a launch into the replacement and goes on
	// to the injected launch failure.
	requireLaunchAccepts := func(t *testing.T, r *replacementResume, receipt core.ResumeRepositorySourceReceipt) {
		t.Helper()
		accepted := false
		err := r.resume(t, "local-bare", r.replacement, &receipt, func() { accepted = true })
		if !accepted || err == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
			t.Fatalf("accepted = %v, error = %v; want acceptance, then the injected launch failure", accepted, err)
		}
	}

	t.Run("stopped session whose copy holds saved edits", func(t *testing.T) {
		r := newSavedEditsResume(t, 300, nil)
		receipt := requireMissing(t, r, true, "mirror:")
		requireLaunchAccepts(t, r, receipt)
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if preflight, err := r.ctl.PreflightResumeRepositorySources(cancelled, r.id, nil, "local-bare", core.ProcessExecutor{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled preflight answered %#v, %v; want its cancellation, not an answer without saved edits", preflight, err)
		}
	})

	t.Run("stopped session whose copy holds none", func(t *testing.T) {
		r := newReplacementResume(t, fmt.Sprintf("%032x", 301), true, false, false)
		r.withOlderCompleteArchive(t)
		logs := core.NewCapturedLog()
		previous := slog.Default()
		slog.SetDefault(slog.New(logs))
		receipt := requireMissing(t, r, false, "legacy:")
		slog.SetDefault(previous)
		// Absence of saved edits is an answer, not a failure to inspect.
		if warnings := logs.At(slog.LevelWarn); len(warnings) != 0 {
			t.Fatalf("logged %q for a copy without saved edits", warnings)
		}
		requireLaunchAccepts(t, r, receipt)
	})

	t.Run("stopped session whose copy cannot be inspected", func(t *testing.T) {
		// The fixture's archive names no primary repository, which saved-edit
		// inspection reports as a failure rather than as absence.
		r := newReplacementResume(t, fmt.Sprintf("%032x", 302), true, false, false)
		logs := core.NewCapturedLog()
		previous := slog.Default()
		slog.SetDefault(slog.New(logs))
		requireMissing(t, r, false, "legacy:")
		slog.SetDefault(previous)
		warnings := logs.At(slog.LevelWarn)
		if len(warnings) != 1 || !strings.Contains(warnings[0], "session_id="+fmt.Sprintf("%q", r.id)) || !strings.Contains(warnings[0], "error=") {
			t.Fatalf("WARN lines = %q, want exactly one naming the session and the error", warnings)
		}
	})

	// Resume admission refuses a stopped session without a recovery copy, since
	// another directory would not help; both preflights say so too.
	t.Run("stopped session without a recovery copy", func(t *testing.T) {
		r := newReplacementResume(t, fmt.Sprintf("%032x", 307), true, false, false)
		r.ctl.State.Sessions.GetMut(r.id).Checkpoint = nil
		requireNoError(t, store.SaveState(&r.ctl.State))
		offer, err := r.ctl.PreflightMissingResumeDirectory(t.Context(), r.id, "local-bare", ResumeRepairPreflight{}, core.ProcessExecutor{})
		if offer != nil {
			t.Fatalf("offered %#v for a session with nothing to restore", offer)
		}
		requireRefused(t, "PreflightMissingResumeDirectory", err)
		preflight, err := ask(r, "local-bare")
		requireRefused(t, "PreflightResumeRepositorySources", err)
		if _, offered := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory); offered {
			t.Fatalf("terminal preflight offered %#v", preflight)
		}
	})

	// A stopped session that keeps its target holds the only copy of the work
	// there, so Resume recovers it without a verified copy, as it does for a
	// retained one (parentRecoverySelection). Cleanup keeps that target unless
	// a copy covers it or the person confirmed its discard
	// (StoppedCheckoutKept), and the preflight takes that decision from the
	// preflight that made it.
	t.Run("stopped session keeping its target without a recovery copy", func(t *testing.T) {
		r := newReplacementResume(t, fmt.Sprintf("%032x", 309), true, false, false)
		session := r.ctl.State.Sessions.GetMut(r.id)
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(r.id)}
		session.NativeSessionID = nil
		session.Checkpoint = nil
		requireNoError(t, store.SaveState(&r.ctl.State))

		offer, err := r.ctl.PreflightMissingResumeDirectory(t.Context(), r.id, "local-bare", ResumeRepairPreflight{keptTarget: true}, core.ProcessExecutor{})
		requireNoError(t, err)
		if offer == nil || offer.OriginalDirectory != r.original || offer.HasSavedUncommittedEdits {
			t.Fatalf("a kept target's offer = %#v, want another directory than %q without saved edits", offer, r.original)
		}
		offer, err = r.ctl.PreflightMissingResumeDirectory(t.Context(), r.id, "local-bare", ResumeRepairPreflight{}, core.ProcessExecutor{})
		if offer != nil {
			t.Fatalf("offered %#v for a target that is not kept", offer)
		}
		requireRefused(t, "a target that is not kept", err)

		// The public preflights decide the kept target themselves: the
		// checkout is the only copy until the person confirms its discard.
		requireMissing(t, r, false, "")
		// The person suspended it, confirming it has no checkpoint.
		suspended := *r.ctl.State.Sessions.GetShared(r.id)
		suspended.State = core.SessionStateRunning
		requireNoError(t, store.SaveSession(&suspended))
		requireNoError(t, store.SaveSuspensionIntent(&suspended, nil, &core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true}))
		suspended.State = core.SessionStateStopped
		requireNoError(t, store.SaveSuspendedSession(&suspended))
		if kept, err := r.ctl.StoppedCheckoutKept(t.Context(), r.ctl.State.Sessions.GetShared(r.id)); err != nil || kept {
			t.Fatalf("StoppedCheckoutKept after the confirmed discard = %v, %v; want false", kept, err)
		}
		preflight, err := ask(r, "local-bare")
		requireRefused(t, "PreflightResumeRepositorySources after the discard", err)
		if _, offered := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory); offered {
			t.Fatalf("offered %#v after the checkout's discard was confirmed", preflight)
		}
	})

	// A retained checkout without a native conversation recovers without a
	// copy (parentRecoverySelection), so a mirror that cannot be verified
	// does not stop the offer; it only means no saved edits.
	t.Run("retained session without a conversation and a damaged mirror", func(t *testing.T) {
		r := newReplacementResume(t, fmt.Sprintf("%032x", 308), true, false, false)
		session := r.ctl.State.Sessions.GetMut(r.id)
		session.State = core.SessionStateError
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(r.id)}
		session.NativeSessionID = nil
		session.Checkpoint = nil
		requireNoError(t, store.SaveState(&r.ctl.State))
		r.publishReplacementMirror(t, "damaged")
		offer, err := r.ctl.PreflightMissingResumeDirectory(t.Context(), r.id, "local-bare", ResumeRepairPreflight{}, core.ProcessExecutor{})
		requireNoError(t, err)
		if offer == nil || offer.OriginalDirectory != r.original || offer.TargetID != "local-bare" || offer.HasSavedUncommittedEdits {
			t.Fatalf("offer = %#v, want another directory than %q without saved edits", offer, r.original)
		}
		requireMissing(t, r, false, "")
	})

	t.Run("retained session on an ssh host", func(t *testing.T) {
		const directory = "/home/dev/project"
		config := ResumeCompatibilityConfig()
		template := config.Targets["ssh-bare"].(core.TargetTemplateSshBare)
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		runtime.Kind = "ssh-host-bare"
		session := RawSessionOn("ssh-bare", directory)
		session.State = core.SessionStateError
		session.Target = core.TargetLocatorSshHostBare{Host: template.SSH.Host, DataRoot: "/var/lib/mj"}
		session.TargetRuntime = &runtime
		ctl := preflightController(config, session)
		probe := func(output core.CommandOutput, err error) core.CommandExecutor {
			return &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return output, err }}
		}
		preflight, err := ctl.PreflightResumeRepositorySources(t.Context(), session.ID, nil, "ssh-bare", probe(core.CommandOutput{Stdout: []byte("absent\n")}, nil))
		requireNoError(t, err)
		want := core.ResumeRepositorySourcePreflightMissingDirectory{
			Receipt: AdvisoryResumeRepositoryReceipt(&session), OriginalDirectory: directory, TargetID: "ssh-bare",
		}
		if got, ok := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory); !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("preflight = %#v, want %#v", preflight, want)
		}
		// A probe that cannot tell absence from a failure is no offer.
		for name, executor := range map[string]core.CommandExecutor{
			"unreachable host": probe(core.CommandOutput{}, os.ErrDeadlineExceeded),
			"permission":       probe(core.CommandOutput{Status: 1, Stderr: []byte("Permission denied")}, nil),
			"file at the path": probe(core.CommandOutput{Stdout: []byte("not-directory\n")}, nil),
		} {
			preflight, _ := ctl.PreflightResumeRepositorySources(t.Context(), session.ID, nil, "ssh-bare", executor)
			if _, offered := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory); offered {
				t.Errorf("%s: asked for another directory", name)
			}
		}
	})

	t.Run("sessions the answer does not apply to", func(t *testing.T) {
		notOffered := func(what string, r *replacementResume, target string) {
			t.Helper()
			preflight, _ := ask(r, target)
			if _, offered := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory); offered {
				t.Errorf("%s: asked for another directory", what)
			}
		}
		notOffered("a directory that exists", newReplacementResume(t, fmt.Sprintf("%032x", 303), true, true, false), "local-bare")
		file := newReplacementResume(t, fmt.Sprintf("%032x", 304), true, false, false)
		requireNoError(t, os.WriteFile(file.original, []byte("a file"), 0o600))
		notOffered("a file at the path", file, "local-bare")
		notOffered("a managed worktree", newReplacementResume(t, fmt.Sprintf("%032x", 305), true, false, true), "local-bare")
		notOffered("another target", newReplacementResume(t, fmt.Sprintf("%032x", 306), true, false, false), "podman")
	})
}
