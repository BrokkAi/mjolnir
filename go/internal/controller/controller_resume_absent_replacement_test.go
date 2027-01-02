//go:build !windows

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// keepingABareLocator turns a replacementResume into a session in Error that kept
// its bare locator. The worker root is kept or gone, as the test chooses;
// the attached directory is gone either way, so a gone root is Absent.
func (r *replacementResume) keepingABareLocator(t *testing.T, rootExists bool) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "workers", r.id)
	if rootExists {
		requireNoError(t, os.MkdirAll(root, 0o777))
	}
	session := r.ctl.State.Sessions.GetMut(r.id)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	requireNoError(t, store.SaveState(&r.ctl.State))
	r.binding = r.recordedBinding(t)
}

func (r *replacementResume) withoutRecoveryCopy(t *testing.T, native bool) {
	t.Helper()
	session := r.ctl.State.Sessions.GetMut(r.id)
	session.Checkpoint = nil
	if !native {
		session.NativeSessionID = nil
	}
	requireNoError(t, store.SaveState(&r.ctl.State))
	r.binding = r.recordedBinding(t)
}

// resumeProbing is resume for a session that keeps a locator, whose Resume
// probes the target before it restores anything: commands run as they would,
// except the harness's launch preflight, which fails before any worker starts.
func (r *replacementResume) resumeProbing(t *testing.T, directory string, receipt *core.ResumeRepositorySourceReceipt, onAccepted func()) error {
	t.Helper()
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "sh" && command.Purpose == "preflight managed harness Node.js" {
			r.failed = append(r.failed, command.Program+": "+command.Purpose)
			return core.CommandOutput{Status: 1, Stderr: []byte("stop before the worker starts")}, nil
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	return store.WorkerTestScopeAsync(t.Context(), r.id, func(ctx context.Context) error {
		_, err := r.ctl.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
			ctx, r.id, "codex", "local-bare", store.SessionResumeOptions{ProjectDirectory: &directory, RestoreUncommittedEdits: r.restoreEdits}, receipt, executor, onAccepted)
		return err
	})
}

// preflights returns what the terminal and the web path ask of a person.
func (r *replacementResume) preflights(t *testing.T) (terminal core.ResumeRepositorySourcePreflight, terminalErr error, web *MissingResumeDirectoryOffer, webErr error) {
	t.Helper()
	terminal, terminalErr = r.ctl.PreflightResumeRepositorySources(t.Context(), r.id, nil, "local-bare", core.ProcessExecutor{})
	repair, err := r.ctl.PreflightResumeRepair(t.Context(), r.id, nil, "local-bare", core.ProcessExecutor{})
	if err != nil {
		return terminal, terminalErr, nil, err
	}
	web, webErr = r.ctl.PreflightMissingResumeDirectory(t.Context(), r.id, "local-bare", repair, core.ProcessExecutor{})
	return terminal, terminalErr, web, webErr
}

// A session in Error whose bare environment is confirmed gone holds nothing
// to repair, so a replacement directory restores the recovery copy there as
// it does for a stopped session (#2429). A failed launch leaves it the way a
// failed Resume leaves any session: Stopped, without the target it no longer
// has, in the directory it had, and with the failure recorded.
func TestResumeInAReplacementDirectoryOfAnAbsentBareEnvironment(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	newAbsent := func(t *testing.T, n int, edits bool) *replacementResume {
		var r *replacementResume
		if edits {
			r = newSavedEditsResume(t, n, nil)
		} else {
			r = newReplacementResume(t, fmt.Sprintf("%032x", n), true, false, false)
			r.withOlderCompleteArchive(t)
		}
		r.keepingABareLocator(t, false)
		if _, ok := classifyResumeEnvironment(t.Context(), r.ctl, r.id, core.ProcessExecutor{}).(resumeEnvironmentAbsent); !ok {
			t.Fatalf("the fixture is not an absent environment: %#v", classifyResumeEnvironment(t.Context(), r.ctl, r.id, core.ProcessExecutor{}))
		}
		return r
	}
	for _, edits := range []bool{false, true} {
		t.Run(fmt.Sprintf("saved edits %v", edits), func(t *testing.T) {
			r := newAbsent(t, 320+map[bool]int{false: 0, true: 1}[edits], edits)
			terminal, err, web, webErr := r.preflights(t)
			requireNoError(t, err)
			requireNoError(t, webErr)
			missing, ok := terminal.(core.ResumeRepositorySourcePreflightMissingDirectory)
			if !ok || missing.OriginalDirectory != r.original || missing.HasSavedUncommittedEdits != edits {
				t.Fatalf("terminal preflight = %#v, want another directory than %q, edits %v", terminal, r.original, edits)
			}
			if web == nil || web.OriginalDirectory != missing.OriginalDirectory || web.HasSavedUncommittedEdits != edits || !reflect.DeepEqual(web.Receipt, missing.Receipt) {
				t.Fatalf("web preflight = %#v, want the terminal's %#v", web, missing)
			}

			var atAcceptance *core.SessionRecord
			err = r.resumeProbing(t, r.replacement, &missing.Receipt, func() {
				atAcceptance, _ = store.LoadSessionRecord(r.id)
			})
			if err == nil || atAcceptance == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
				t.Fatalf("accepted = %v, error = %v; want acceptance, then the injected launch failure", atAcceptance != nil, err)
			}
			if refusal, refused := core.RefusalOf(err); refused && reflect.DeepEqual(refusal, directoryReplacementRefusalValue()) {
				t.Fatalf("admission refused the directory the preflight offered: %v", err)
			}
			if atAcceptance.ProjectDirectory == nil || *atAcceptance.ProjectDirectory != r.replacement {
				t.Errorf("when accepted the record held directory %v, want %q", atAcceptance.ProjectDirectory, r.replacement)
			}

			// The rollback of any failed Resume (applyFailedResumeRollbackWithOwnership):
			// Stopped without a target, the directory it had, the failure recorded.
			after, err := store.LoadSessionRecord(r.id)
			requireNoError(t, err)
			if after.State != core.SessionStateStopped || after.Target != nil || after.LastError == nil ||
				!strings.HasPrefix(*after.LastError, "resume failed: ") ||
				after.ProjectDirectory == nil || *after.ProjectDirectory != r.original || after.BundleID != "attached-project" {
				t.Errorf("after the failure: state %v, target %v, directory %v, bundle %q, error %v", after.State, after.Target, after.ProjectDirectory, after.BundleID, after.LastError)
			}
			if _, err := os.Lstat(r.original); !os.IsNotExist(err) {
				t.Errorf("the deleted directory exists again: %v", err)
			}
			if edits {
				requireSavedEdits(t, r.replacement)
			} else if got := r.replacementFiles(t); got != r.userFiles {
				t.Errorf("the replacement directory changed to %s, was %s", got, r.userFiles)
			}
		})
	}

	// Without a recovery copy another directory has nothing to restore:
	// Resume refuses before it writes anything, whether or not the record
	// names a native conversation.
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("no recovery copy, native conversation %v", native), func(t *testing.T) {
			r := newAbsent(t, 330+map[bool]int{false: 0, true: 1}[native], false)
			r.withoutRecoveryCopy(t, native)
			before, err := store.LoadSessionRecord(r.id)
			requireNoError(t, err)
			beforeJSON, err := core.SerdeJSON(before)
			requireNoError(t, err)
			moveBefore, err := store.LoadMoveOperation(r.id)
			requireNoError(t, err)

			accepted := false
			err = r.resumeProbing(t, r.replacement, nil, func() { accepted = true })
			refusal, ok := core.RefusalOf(err)
			want, _ := core.RefusalOf(absentNoCheckpointRefusal(r.id))
			if accepted || !ok || !reflect.DeepEqual(refusal, want) {
				t.Fatalf("accepted = %v, error = %#v; want the absent-environment refusal", accepted, err)
			}
			after, err := store.LoadSessionRecord(r.id)
			requireNoError(t, err)
			afterJSON, err := core.SerdeJSON(after)
			requireNoError(t, err)
			moveAfter, err := store.LoadMoveOperation(r.id)
			requireNoError(t, err)
			if string(afterJSON) != string(beforeJSON) || after.State != core.SessionStateError || after.Target == nil || after.LastError != nil || !reflect.DeepEqual(moveBefore, moveAfter) {
				t.Errorf("the refusal wrote to the store:\nbefore %s\nafter  %s", beforeJSON, afterJSON)
			}
			if got := r.replacementFiles(t); got != r.userFiles {
				t.Errorf("the replacement directory changed to %s, was %s", got, r.userFiles)
			}
		})
	}
}

// Whatever the environment class, a replacement directory the preflights
// offer is one Resume does not refuse as unusable (directoryReplacementRefusal),
// and where there is no recovery copy to restore they refuse instead of offering.
func TestAnOfferedReplacementDirectoryIsNeverRefusedAsUnusable(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	n := 340
	for _, class := range []string{"stopped", "absent", "absent, empty worker root"} {
		for _, copy := range []bool{true, false} {
			for _, native := range []bool{true, false} {
				n++
				name := fmt.Sprintf("%s, copy %v, native %v", class, copy, native)
				t.Run(name, func(t *testing.T) {
					r := newReplacementResume(t, fmt.Sprintf("%032x", n), true, false, false)
					r.withOlderCompleteArchive(t)
					switch class {
					case "absent":
						r.keepingABareLocator(t, false)
					case "absent, empty worker root":
						r.keepingABareLocator(t, true)
					}
					if !copy {
						r.withoutRecoveryCopy(t, native)
					} else if !native {
						r.ctl.State.Sessions.GetMut(r.id).NativeSessionID = nil
						requireNoError(t, store.SaveState(&r.ctl.State))
					}
					terminal, err, web, webErr := r.preflights(t)
					if !copy {
						// With nothing to restore another directory does not help:
						// both preflights refuse, as admission does, instead of
						// offering what Resume would then refuse.
						want := noRecoveryCopyRefusal()
						if class != "stopped" {
							want = absentNoCheckpointRefusal(r.id)
						}
						wantRefusal, _ := core.RefusalOf(want)
						for what, got := range map[string]error{"terminal preflight": err, "web preflight": webErr} {
							if refusal, ok := core.RefusalOf(got); !ok || !reflect.DeepEqual(refusal, wantRefusal) {
								t.Errorf("%s: error = %#v, want %#v", what, got, want)
							}
						}
						if _, offered := terminal.(core.ResumeRepositorySourcePreflightMissingDirectory); offered || web != nil {
							t.Errorf("offered another directory: terminal %#v, web %#v", terminal, web)
						}
						if class != "stopped" {
							accepted := false
							err = r.resumeProbing(t, r.replacement, nil, func() { accepted = true })
							if refusal, ok := core.RefusalOf(err); accepted || !ok || !reflect.DeepEqual(refusal, wantRefusal) {
								t.Errorf("admission: accepted = %v, error = %#v, want the preflights' refusal", accepted, err)
							}
						}
						return
					}
					requireNoError(t, err)
					requireNoError(t, webErr)
					missing, terminalOffers := terminal.(core.ResumeRepositorySourcePreflightMissingDirectory)
					if !terminalOffers || web == nil || !reflect.DeepEqual(web.Receipt, missing.Receipt) {
						t.Fatalf("terminal preflight = %#v, web preflight = %#v; want both to offer, with one receipt", terminal, web)
					}
					err = r.resumeProbing(t, r.replacement, &missing.Receipt, func() {})
					if refusal, ok := core.RefusalOf(err); ok && reflect.DeepEqual(refusal, directoryReplacementRefusalValue()) {
						t.Fatalf("offered the directory, then refused it as unusable: %v", err)
					}
				})
			}
		}
	}
}

func directoryReplacementRefusalValue() core.Refusal {
	refusal, _ := core.RefusalOf(directoryReplacementRefusal())
	return refusal
}
