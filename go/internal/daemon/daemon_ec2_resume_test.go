package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementResumeOriginGuardsAndPostStartFailure(t *testing.T) {
	isolateTestStore(t)
	installIsolatedWriter(t)
	operation := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	key := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
	ssh := core.SshConnection{Host: "host", IdentityFile: &key}
	config := core.DefaultConfig()
	config.Machines["box"] = core.MachineSsh{SSH: ssh}
	config.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh}
	session := runtimeTestSession("replacement-guard", core.DefaultWorkspaceID, core.SessionStateError)
	mirror := int64(1)
	session.PublishedMirrorAtMs = &mirror
	c := controller.Controller{Config: config, State: core.NewStateState()}
	c.State.Sessions.Insert(session.ID, session)
	c.State.EnvironmentOwners.Insert(session.ID, session.ID)
	origin := &hostReplacementResume{expectedUpdatedAt: session.UpdatedAt, expectedNewOperation: operation}
	check := func(want bool) {
		t.Helper()
		got, err := replacementResumeEligible(&c, session.ID, "box", origin)
		if err != nil || got != want {
			t.Fatalf("eligible=%v, want %v: %v", got, want, err)
		}
	}
	check(true)
	for _, tc := range []struct {
		name   string
		change func(*core.SessionRecord)
	}{
		{"manual suspend", func(s *core.SessionRecord) { s.State = core.SessionStateStopped }},
		{"updated", func(s *core.SessionRecord) { s.UpdatedAt = "changed" }},
		{"legacy archive", func(s *core.SessionRecord) { s.PublishedMirrorAtMs = nil }},
		{"mount", func(s *core.SessionRecord) { s.AdditionalMounts = []core.AdditionalMount{{}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := session
			tc.change(&changed)
			c.State.Sessions.Insert(session.ID, changed)
			check(false)
			c.State.Sessions.Insert(session.ID, session)
		})
	}
	// A machine renamed after creation still hosts the lineage's template.
	delete(c.Config.Machines, "box")
	c.Config.Machines["renamed"] = core.MachineSsh{SSH: ssh}
	check(true)
	delete(c.Config.Machines, "renamed")
	c.Config.Machines["box"] = core.MachineSsh{SSH: ssh}
	delete(c.Config.Targets, "box")
	check(false)
	c.Config.Targets["box"] = core.TargetTemplateLocalBare{}
	check(false)
	c.Config.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh}
	delete(c.Config.Machines, "box")
	check(false)
	c.Config.Machines["box"] = core.MachineSsh{SSH: ssh}
	other := filepath.Join(core.Ec2RecordsDir(), "other", "id_ed25519")
	c.Config.Machines["box"] = core.MachineSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &other}}
	check(false)

	// A failure fact is a compare-and-swap, including against a newly attached target.
	session.PublishedMirrorAtMs = nil
	resumeSaveSession(t, &session)
	words := l10n.Msg("Resume failed")
	ok, err := store.RecordEc2ReplacementResumeFailureIfUnchanged(session.ID, "changed", words.English(), &words)
	if err != nil || ok {
		t.Fatalf("stale failure: %v %v", ok, err)
	}
	ok, err = store.RecordEc2ReplacementResumeFailureIfUnchanged(session.ID, session.UpdatedAt, words.English(), &words)
	if err != nil || !ok {
		t.Fatalf("fenced failure: %v %v", ok, err)
	}
	current, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || current == nil || current.LastError == nil || *current.LastError != words.English() {
		t.Fatalf("failure missing: %+v %v", current, err)
	}
	current.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), session.ID)}
	resumeSaveSession(t, current)
	ok, err = store.RecordEc2ReplacementResumeFailureIfUnchanged(session.ID, session.UpdatedAt, "stale", nil)
	if err != nil || ok {
		t.Fatalf("attached target overwritten: %v %v", ok, err)
	}
	current, err = store.ReadDurableSessionRecord(session.ID)
	if err != nil || current == nil || current.Target == nil {
		t.Fatalf("attached target lost: %+v %v", current, err)
	}
	current.State = core.SessionStateRunning
	current.UpdatedAt = "new-version"
	resumeMust(t, store.SaveLifecycleSession(current))
	ok, err = store.RecordEc2ReplacementResumeFailureIfUnchanged(session.ID, session.UpdatedAt, "stale", nil)
	if err != nil || ok {
		t.Fatalf("manual recovery overwritten: %v %v", ok, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	outcome, err := state.resumeSessionForHostReplacement(t.Context(), core.Ec2ResumeCandidate{SessionID: session.ID, ExpectedUpdatedAt: session.UpdatedAt}, "box", "replacement", operation)
	if err != nil || outcome != "skipped" {
		t.Fatalf("manual recovery: %s %v", outcome, err)
	}
}

func TestEc2ReplacementResumeOriginRejectsArchiveFallback(t *testing.T) {
	isolateTestStore(t)
	installIsolatedWriter(t)
	session := runtimeTestSession("archive-only", core.DefaultWorkspaceID, core.SessionStateError)
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &archive
	resumeSaveSession(t, &session)
	c, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	try := func() error {
		return store.WorkerTestScopeAsync(t.Context(), session.ID, func(ctx context.Context) error {
			_, err := c.ResumeSessionWithConfirmedLoss(ctx, session.ID, session.LastProfile, "local", store.SessionResumeOptions{RequireVerifiedMirror: true}, nil, nil, core.ProcessExecutor{}, func() {}, nil, controller.LifecycleWorker{}, nil)
			return err
		})
	}
	err = try()
	if err == nil || !strings.Contains(err.Error(), "verified mirror is required") {
		t.Fatalf("expected mirror refusal, got %v", err)
	}
	_, err = store.PublishGeneration(session.ID, 1, 0, "missing-build", store.MirrorManifestSHA256([]byte("{}")), false)
	if err != nil {
		t.Fatal(err)
	}
	err = try()
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), "No recovery copy could be verified") {
		t.Fatalf("corrupt mirror fell back to archive: %v", err)
	}
}

func TestEc2ResumeOptionsOnlyContinueOnReplacement(t *testing.T) {
	request := client.ResumeSessionRequest{}
	manual := resumeOptions(request, nil, nil)
	replacement := resumeOptions(request, nil, &hostReplacementResume{})
	if manual.FromHostReplacement || manual.RequireVerifiedMirror || !replacement.FromHostReplacement || !replacement.RequireVerifiedMirror {
		t.Fatalf("manual options %+v, host replacement options %+v", manual, replacement)
	}
}
