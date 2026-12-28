package daemon

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func checkEc2Refusal(t *testing.T, err error, replacing bool) {
	t.Helper()
	var admission *ec2AdmissionError
	refusal, ok := core.RefusalOf(err)
	phrase := "terminated or replaced"
	if replacing {
		phrase = "in progress"
	}
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || !errors.As(err, &admission) || admission.replacing != replacing || !strings.Contains(err.Error(), phrase) {
		t.Fatalf("want %s precondition, got %v", phrase, err)
	}
}

func TestEc2ReplacementAdmissionBlockSerializedWithClaim(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	old := filepath.Join(core.Ec2RecordsDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "id_ed25519")
	next := filepath.Join(core.Ec2RecordsDir(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "id_ed25519")
	cfg := core.DefaultConfig()
	cfg.Targets["primary"] = core.TargetTemplateSshBare{SSH: core.SshConnection{IdentityFile: &old}}
	cfg.Targets["alternate"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{IdentityFile: &old}}
	r := &RuntimeState{ownerField: async.NewMutex(newRuntimeStateOwner(controller.Controller{Config: cfg, State: core.NewStateState()}, func(string, l10n.Message) {}))}
	release, err := r.acquireEc2AdmissionGuard(&cfg, "primary")
	if err != nil || !r.hasPreSwapAdmissionsForEc2Identity(old) {
		t.Fatalf("admission: %v", err)
	}
	validated := make(chan struct{})
	resume := make(chan struct{})
	placed := make(chan bool, 1)
	go func() {
		validation, err := r.acquireEc2AdmissionGuard(&cfg, "primary")
		if err != nil {
			placed <- true
			return
		}
		validation()
		close(validated)
		<-resume
		dispatch, err := r.acquireEc2AdmissionGuard(&cfg, "primary")
		if err == nil {
			dispatch()
			placed <- true
			return
		}
		placed <- false
	}()
	<-validated
	r.markEc2OperationDead(old, "machine", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "terminated")
	close(resume)
	if <-placed {
		t.Fatal("placement crossed a dead operation claim")
	}

	for _, id := range []string{"primary", "alternate"} {
		if _, err := r.acquireEc2AdmissionGuard(&cfg, id); err == nil {
			t.Fatalf("dead target %s admitted", id)
		}
	}
	release()
	release()
	if r.hasPreSwapAdmissionsForEc2Identity(old) {
		t.Fatal("reservation leaked")
	}
	newCfg := cfg
	newCfg.Targets = map[string]core.TargetTemplate{"primary": core.TargetTemplateSshBare{SSH: core.SshConnection{IdentityFile: &next}}}
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = newCfg; return struct{}{} })
	r.clearEc2OperationDeadAfterReload(old)
	if _, err := r.acquireEc2AdmissionGuard(&cfg, "primary"); err == nil {
		t.Fatal("stale snapshot admitted")
	}
}

func TestEc2ReplacementAdmissionBlockHydration(t *testing.T) {
	isolateTestStore(t)
	installIsolatedWriter(t)
	cfg := core.DefaultConfig()
	for name, operation := range map[string]string{"standby": strings.Repeat("e", 32), "row": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "tombstone": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "paused": "cccccccccccccccccccccccccccccccc", "failed": "dddddddddddddddddddddddddddddddd"} {
		identity := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
		ssh := core.SshConnection{IdentityFile: &identity}
		cfg.Machines[core.MachineID(name)] = core.MachineSsh{SSH: ssh}
		cfg.Targets[name] = core.TargetTemplateSshBare{SSH: ssh}
	}
	row := core.Ec2HostReplacementRecord{TargetName: "row", ReplacementID: "r", OldOperation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	for name, phase := range map[string]core.Ec2HostReplacementPhase{"paused": core.Ec2ReplacementPhasePaused, "failed": core.Ec2ReplacementPhaseFailed} {
		operation := "cccccccccccccccccccccccccccccccc"
		if name == "failed" {
			operation = "dddddddddddddddddddddddddddddddd"
		}
		row.TargetName, row.OldOperation = name, operation
		if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", name, ok, err)
		}
		if _, ok, err := store.UpdateEc2HostReplacementCAS(name, "r", core.Ec2ReplacementPhaseFencing, func(row *core.Ec2HostReplacementRecord) error { row.Phase = phase; return nil }); err != nil || !ok {
			t.Fatalf("phase %s: %v %v", name, ok, err)
		}
	}
	row.TargetName, row.OldOperation, row.Phase = "standby", strings.Repeat("e", 32), core.Ec2ReplacementPhasePreprovisioning
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim standby: %v %v", ok, err)
	}
	const legacyOp = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	path := filepath.Join(core.Ec2RecordsDir(), legacyOp, "resources.json")
	resumeMust(t, os.MkdirAll(filepath.Dir(path), 0700))
	resumeMust(t, os.WriteFile(path, []byte(`{"operation":"`+legacyOp+`","target":"tombstone","region":"region","account":"account","state":"cleaned_up","instance_terminated":true,"replacement_tombstone":true}`), 0600))
	r := &RuntimeState{ownerField: async.NewMutex(newRuntimeStateOwner(controller.Controller{Config: cfg, State: core.NewStateState()}, func(string, l10n.Message) {}))}
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("legacy operation remains: %v", err)
	}
	if dead, err := store.IsEc2OperationTerminated(legacyOp); err != nil || !dead {
		t.Fatalf("legacy termination import: %v", err)
	}
	for _, id := range []string{"standby", "row", "tombstone", "paused", "failed"} {
		_, err := r.acquireEc2AdmissionGuard(&cfg, id)
		checkEc2Refusal(t, err, id == "standby" || id == "row")
		key := r.ec2IdentityForTargetInConfig(&cfg, id)
		if withOwner(r, func(o *runtimeStateOwner) bool { return o.deadConfiguredEc2Operations[key].Kind == ec2OperationDead }) == (id == "standby") {
			t.Errorf("incorrect death status for %s", id)
		}
	}
}

func TestEc2ReplacementAdmissionBlockRecoveredCreate(t *testing.T) {
	for _, kind := range []string{"row", "tombstone", "unreadable"} {
		t.Run(kind, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			operation := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			identity := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
			ssh := core.SshConnection{Host: "dead.example", IdentityFile: &identity}
			config := core.DefaultConfig()
			config.Machines[core.MachineID("spot")] = core.MachineSsh{SSH: ssh, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
			config.Targets["spot"] = core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			if kind == "row" {
				row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: operation, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
				if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
					t.Fatalf("claim: %v %v", ok, err)
				}
			} else if kind == "unreadable" {
				dir := filepath.Join(core.Ec2RecordsDir(), operation)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "resources.json"), []byte("bad json"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				record := controller.Ec2Record{Operation: operation, Target: "spot", Region: "region", Account: "account", State: controller.Ec2RecordStateCleanedUp, InstanceTerminated: true}
				if err := os.MkdirAll(filepath.Join(core.Ec2RecordsDir(), operation), 0700); err != nil {
					t.Fatal(err)
				}
				if err := record.Save(core.Ec2RecordsDir()); err != nil {
					t.Fatal(err)
				}
			}
			workspace, err := store.CreateWorkspace("Interrupted EC2 create")
			if err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateProvisioning)
			session.TargetTemplateID = "spot"
			if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			intents, err := store.LoadSessionCreateIntents()
			if err != nil || len(intents) != 1 {
				t.Fatalf("intents %v: %v", intents, err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			startup, err := core.UpgradeStartupRecovery()
			if err != nil {
				t.Fatal(err)
			}
			defer startup.Release()
			if err := state.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := state.recoverCreates(t.Context(), t.Context(), intents); err != nil {
				t.Fatalf("startup failed: %v", err)
			}
			startup.Release()
			pollDaemonTest(t, daemonTestWait, "dead create settlement", func() bool {
				record, err := store.ReadDurableSessionRecord(session.ID)
				return err == nil && record != nil && store.FailedFirstLaunch(record, false, nil)
			})
			present, err := store.HasSessionCreateIntent(session.ID)
			if err != nil || present {
				t.Fatalf("create intent remains: %v %v", present, err)
			}
		})
	}
}

func TestEc2ReplacementAdmissionUnreadableRecordDoesNotBlockStartup(t *testing.T) {
	defer l10n.Configure(string(l10n.Active()))
	l10n.Configure("en")
	isolateTestStore(t)
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	cfg := core.DefaultConfig()
	brokenOp := strings.Repeat("a", 32)
	healthyOp := strings.Repeat("b", 32)
	for name, op := range map[string]string{"broken": brokenOp, "healthy": healthyOp} {
		identity := filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519")
		ssh := core.SshConnection{IdentityFile: &identity}
		cfg.Machines[core.MachineID(name)] = core.MachineSsh{SSH: ssh}
		cfg.Targets[name] = core.TargetTemplateSshBare{SSH: ssh}
	}
	dir := filepath.Join(core.Ec2RecordsDir(), brokenOp)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "resources.json"), []byte("invalid json"), 0600); err != nil {
		t.Fatal(err)
	}
	healthy := controller.Ec2Record{Operation: healthyOp, Target: "healthy", Region: "region", State: controller.Ec2RecordStateActive}
	if err := healthy.Save(core.Ec2RecordsDir()); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.acquireEc2AdmissionGuard(&cfg, "broken"); err == nil {
		t.Fatal("broken target admitted")
	}
	release, err := r.acquireEc2AdmissionGuard(&cfg, "healthy")
	if err != nil {
		t.Fatalf("healthy target blocked: %v", err)
	}
	release()
	path := filepath.Join(brokenOp, "resources.json")
	notices := r.notices.Lock()
	defer r.notices.Unlock()
	for _, n := range *notices {
		if !strings.Contains(n.notice.Text, brokenOp) {
			continue
		}
		for lang, want := range map[l10n.Language]string{
			"en": "EC2 host broken record " + brokenOp + " could not be read: read " + path,
			"fr": "Impossible de lire le registre " + brokenOp + " de l’hôte EC2 broken : lecture de " + path,
		} {
			if got := n.notice.In(l10n.For(lang)).Text; !strings.HasPrefix(got, want) {
				t.Errorf("%s startup notice = %q, want prefix %q", lang, got, want)
			}
		}
		return
	}
	t.Fatal("missing broken-target notice")
}

func TestEc2AdmissionUnreadableRevalidation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	cfg := core.DefaultConfig()
	ops := map[string]string{"healthy": strings.Repeat("a", 32), "terminated": strings.Repeat("b", 32), "row": strings.Repeat("c", 32), "concurrent": strings.Repeat("d", 32)}
	for name, op := range ops {
		identity := filepath.Join(root, op, "id_ed25519")
		ssh := core.SshConnection{IdentityFile: &identity}
		cfg.Machines[core.MachineID(name)] = core.MachineSsh{SSH: ssh}
		cfg.Targets[name] = core.TargetTemplateSshBare{SSH: ssh}
		dir := filepath.Join(root, op)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "resources.json"), []byte("bad json"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	row := core.Ec2HostReplacementRecord{TargetName: "row", ReplacementID: "r", OldOperation: ops["row"], Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v", err)
	}
	if _, ok, err := store.UpdateEc2HostReplacementCAS("row", "r", row.Phase, func(r *core.Ec2HostReplacementRecord) error { r.Phase = core.Ec2ReplacementPhasePaused; return nil }); err != nil || !ok {
		t.Fatalf("pause %v", err)
	}
	r := testRuntimeState(t)
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectRefusal := func(name, contains string) {
		t.Helper()
		_, err := r.acquireEc2AdmissionGuard(&cfg, name)
		var refusal *ec2AdmissionError
		if !errors.As(err, &refusal) || !strings.Contains(err.Error(), contains) {
			t.Fatalf("%s error %v", name, err)
		}
	}
	expectRefusal("healthy", "could not be read")
	if err := os.Remove(filepath.Join(root, ops["healthy"], "resources.json")); err != nil {
		t.Fatal(err)
	}
	expectRefusal("healthy", "is missing")
	save := func(name string) {
		t.Helper()
		rec := controller.Ec2Record{Operation: ops[name], Target: name, Region: "region", State: controller.Ec2RecordStateActive}
		if err := rec.Save(root); err != nil {
			t.Fatal(err)
		}
	}
	save("healthy")
	release, err := r.acquireEc2AdmissionGuard(&cfg, "healthy")
	if err != nil {
		t.Fatalf("healthy repair %v", err)
	}
	release()
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{})
	s.wakes.stop()
	woken := make(chan string, 1)
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Second, func(_ context.Context, name string, _ bool) { woken <- name })
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: ops["terminated"], TargetName: "terminated"}))
	resumeMust(t, os.RemoveAll(filepath.Join(root, ops["terminated"])))
	expectRefusal("terminated", "terminated or replaced")
	select {
	case name := <-woken:
		if name != ops["terminated"] {
			t.Fatalf("wake %s", name)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement recovery not woken")
	}
	save("row")
	expectRefusal("row", "terminated or replaced")
	save("concurrent")
	identity := filepath.Join(root, ops["concurrent"], "id_ed25519")
	done := make(chan struct{})
	go func() { r.markEc2OperationDead(identity, "concurrent", ops["concurrent"], "confirmed"); close(done) }()
	<-done
	r.markEc2OperationUnreadable(identity, "concurrent", ops["concurrent"], "unreadable")
	expectRefusal("concurrent", "terminated or replaced")

	for range 25 {
		withOwner(r, func(o *runtimeStateOwner) struct{} {
			delete(o.deadConfiguredEc2Operations, identity)
			return struct{}{}
		})
		r.markEc2OperationUnreadable(identity, "concurrent", ops["concurrent"], "unreadable")
		start := make(chan struct{})
		marked := make(chan struct{})
		admitted := make(chan error, 1)
		go func() {
			<-start
			r.markEc2OperationDead(identity, "concurrent", ops["concurrent"], "confirmed")
			close(marked)
		}()
		go func() {
			<-start
			release, err := r.acquireEc2AdmissionGuard(&cfg, "concurrent")
			if err == nil {
				release()
			}
			admitted <- err
		}()
		close(start)
		<-marked
		err := <-admitted
		if err != nil {
			var refusal *ec2AdmissionError
			if !errors.As(err, &refusal) {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		expectRefusal("concurrent", "terminated or replaced")
	}
}

func TestEc2RecordedAdmissionForBorrowedRegistration(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	operation := strings.Repeat("a", 32)
	identity := filepath.Join(root, operation, "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(identity), 0700); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.TargetTemplateID = "spot"
	parent.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "owner", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(parent.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	parent.TargetRuntime = &runtime
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateLoadingTheStore(t)
	guard := func() (func(), error) { return r.acquireRecordedEc2AdmissionGuard(identity, parent.TargetTemplateID) }
	var refusal *ec2AdmissionError
	r.markEc2OperationUnreadable(identity, "spot", operation, "missing")
	if _, err := guard(); !errors.As(err, &refusal) {
		t.Fatalf("missing: %v", err)
	}
	instance := "i-1"
	record := controller.Ec2Record{Operation: operation, Target: "spot", Region: "region", InstanceID: &instance, State: controller.Ec2RecordStateActive}
	if err := record.Save(root); err != nil {
		t.Fatal(err)
	}
	release, err := guard()
	if err != nil || !r.hasPreSwapAdmissionsForEc2Identity(identity) {
		t.Fatalf("healthy repair: %v", err)
	}
	r.markEc2OperationReplacing(identity, "spot", operation, "notice")
	cfg := core.DefaultConfig()
	cfg.Targets["spot"] = core.TargetTemplateSshBare{SSH: core.SshConnection{IdentityFile: &identity}}
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	for _, acquire := range []func() (func(), error){guard, func() (func(), error) { return r.acquireEc2AdmissionGuard(&cfg, "spot") }, func() (func(), error) { return r.acquireEc2PreviewGuard(&cfg, "spot") }} {
		_, err := acquire()
		checkEc2Refusal(t, err, true)
	}
	dead := func() bool {
		return withOwner(r, func(o *runtimeStateOwner) bool { return o.sessionOnDeadEc2Host("parent") })
	}
	if dead() {
		t.Fatal("notice marked live parent dead")
	}
	r.markEc2OperationDeadReplacing(identity, "spot", operation, "confirmed")
	r.markEc2OperationReplacing(identity, "spot", operation, "late notice")
	r.clearEc2OperationReplacing(identity)
	if !dead() {
		t.Fatal("confirmation lost")
	}
	_, err = guard()
	checkEc2Refusal(t, err, true)
	r.settleTerminalEc2ReplacementAdmission(root, core.Ec2HostReplacementRecord{OldOperation: operation, Phase: core.Ec2ReplacementPhaseFailed})
	_, err = guard()
	checkEc2Refusal(t, err, false)

	if _, err := guard(); !errors.As(err, &refusal) {
		t.Fatalf("marked dead: %v", err)
	}
	release()
	release()
	if r.hasPreSwapAdmissionsForEc2Identity(identity) {
		t.Fatal("admission not released")
	}
	if err := recordSpotHostTerminatedLocked(&record, root); err != nil {
		t.Fatal(err)
	}
	r.clearEc2OperationDeadAfterReload(identity)
	if _, err := guard(); !errors.As(err, &refusal) {
		t.Fatalf("after reload: %v", err)
	}
	request := sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, RequestKey: "start", TaskName: "task", ProfileID: "codex", InitialPrompt: "work"}
	if _, err := r.StartSubagentSession(t.Context(), request); !errors.As(err, &refusal) || refusal.target != "spot" {
		t.Fatalf("registration: %v", err)
	}
	if ids, err := store.ListSubagentIDs(parent.ID); err != nil || len(ids) != 0 {
		t.Fatalf("registered children %v: %v", ids, err)
	}
}

func TestEc2RecordedAdmissionForBorrowedCreateAfterSwap(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	saveHost := func(operation, instance string, terminated bool) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, operation), 0700); err != nil {
			t.Fatal(err)
		}
		record := controller.Ec2Record{Operation: operation, Target: "spot", Region: "region", InstanceID: &instance, State: controller.Ec2RecordStateActive, InstanceTerminated: terminated}
		if err := record.Save(root); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(root, operation, "id_ed25519")
	}
	old := saveHost(strings.Repeat("a", 32), "i-old", true)
	next := saveHost(strings.Repeat("b", 32), "i-new", false)
	owner := ec2PodmanTestSession(old, "owner", "group", core.SessionStateRunning, nil)
	child := ec2PodmanTestSession(old, "borrower", "group", core.SessionStateProvisioning, &owner.ID)
	owner.TargetTemplateID, child.TargetTemplateID = "spot", "spot"
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	relation := runtimeTestSubagent(child.ID, owner.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, state.hydrateDeadConfiguredEc2Operations(t.Context()))
	loaded := withOwner(state, func(o *runtimeStateOwner) controller.Controller {
		o.controllerField.Config.Targets["spot"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{IdentityFile: &next}}
		return o.controllerField
	})
	var refusal *ec2AdmissionError
	if _, err := state.acquireSessionCreateEc2AdmissionGuard(&loaded, child.ID); !errors.As(err, &refusal) {
		t.Fatalf("borrower create: %v", err)
	}
	release, err := state.acquireSessionCreateEc2AdmissionGuard(&loaded, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !state.hasPreSwapAdmissionsForEc2Identity(next) || state.hasPreSwapAdmissionsForEc2Identity(old) {
		t.Fatal("owner did not use the replacement identity")
	}
	release()
	// Legacy borrowers may only have an identity on their environment owner.
	loaded.State.Sessions.IndexMut(child.ID).TargetRuntime = nil
	if _, err := state.acquireSessionCreateEc2AdmissionGuard(&loaded, child.ID); !errors.As(err, &refusal) {
		t.Fatalf("borrower without runtime: %v", err)
	}
	loaded.State.Sessions.IndexMut(owner.ID).TargetRuntime = nil
	state.markEc2OperationDead(next, "spot", strings.Repeat("b", 32), "confirmed")
	if _, err := state.acquireSessionCreateEc2AdmissionGuard(&loaded, child.ID); !errors.As(err, &refusal) {
		t.Fatalf("borrower without recorded identities: %v", err)
	}
}

func TestHydrateEc2TerminatedOperations(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	state := testRuntimeState(t)
	id := "i-terminated"
	save := func(name, letter string, status controller.Ec2RecordState, terminated bool) string {
		t.Helper()
		rec := controller.Ec2Record{Operation: strings.Repeat(letter, 32), Target: name, Region: "region", Account: "123", State: status, InstanceTerminated: terminated}
		if terminated {
			rec.InstanceID = &id
		}
		resumeMust(t, rec.Save(root))
		return rec.Operation
	}
	active := save("active", "a", controller.Ec2RecordStateActive, true)
	history := save("history", "b", controller.Ec2RecordStateCleanedUp, false)
	conflict := save("conflict", "c", controller.Ec2RecordStateCleanedUp, true)
	busy := save("busy", "d", controller.Ec2RecordStateCleanedUp, true)
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: conflict, InstanceID: "i-other"}))
	lock, err := controller.Ec2LockTargetContext(t.Context(), root, "busy")
	resumeMust(t, err)
	defer lock.Drop()
	resumeMust(t, state.hydrateDeadConfiguredEc2Operations(t.Context()))
	for _, op := range []string{active, history, conflict, busy} {
		if _, found, err := controller.LoadEc2Record(root, op); err != nil || !found {
			t.Fatalf("lost record %s: %v", op, err)
		}
	}
	if proof, found, err := store.LoadEc2TerminatedOperation(busy); err != nil || !found || proof.InstanceID != id {
		t.Fatalf("busy target import: %+v %v", proof, err)
	}
	resumeMust(t, lock.Release())
	resumeMust(t, state.hydrateDeadConfiguredEc2Operations(t.Context()))
	if _, err := os.Stat(filepath.Join(root, busy)); !os.IsNotExist(err) {
		t.Fatalf("unlocked record remains: %v", err)
	}
}

func TestEc2StartupImportConflictAndConfiguredAdmission(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	conflictOp := strings.Repeat("a", 32)
	goodOp := strings.Repeat("b", 32)
	manualOp := strings.Repeat("c", 32)
	if err := store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: conflictOp, InstanceID: "i-original", Region: "us-east-1", Account: "111111111111", TargetName: "spot-conflict"}); err != nil {
		t.Fatal(err)
	}
	saveTerminated := func(op, target, instance string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, op), 0700); err != nil {
			t.Fatal(err)
		}
		rec := controller.Ec2Record{Operation: op, Target: target, Region: "us-east-1", Account: "111111111111", InstanceID: &instance, State: controller.Ec2RecordStateActive, InstanceTerminated: true}
		if err := rec.Save(root); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(root, op, "id_ed25519")
	}
	conflictKey := saveTerminated(conflictOp, "spot-conflict", "i-conflicting")
	_ = saveTerminated(goodOp, "spot-good", "i-good")
	manualKey := filepath.Join(root, manualOp, "id_ed25519")
	cfg := core.DefaultConfig()
	cfg.Machines["spot-conflict"] = core.MachineSsh{SSH: core.SshConnection{IdentityFile: &conflictKey}}
	cfg.Targets["spot-conflict"] = core.TargetTemplateSshBare{SSH: core.SshConnection{IdentityFile: &conflictKey}}
	cfg.Machines["spot-manual"] = core.MachineSsh{SSH: core.SshConnection{IdentityFile: &manualKey}}
	cfg.Targets["spot-manual"] = core.TargetTemplateSshBare{SSH: core.SshConnection{IdentityFile: &manualKey}}

	r := testRuntimeState(t)
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	if err := r.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatalf("conflict aborted startup hydration: %v", err)
	}
	if rec, found, err := store.LoadEc2TerminatedOperation(goodOp); err != nil || !found || rec.InstanceID != "i-good" {
		t.Fatalf("unrelated termination not imported: %+v found=%v err=%v", rec, found, err)
	}
	if rec, found, err := store.LoadEc2TerminatedOperation(conflictOp); err != nil || !found || rec.InstanceID != "i-original" {
		t.Fatalf("existing termination overwritten: %+v found=%v err=%v", rec, found, err)
	}
	var refusal *ec2AdmissionError
	if _, err := r.acquireEc2AdmissionGuard(&cfg, "spot-conflict"); !errors.As(err, &refusal) {
		t.Fatalf("conflicting terminated target admitted: %v", err)
	}

	// Manual destroy records SQLite termination before config removal; a live
	// daemon must refuse configured admission immediately and after restart.
	if err := store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: manualOp, InstanceID: "i-manual", Region: "us-east-1", Account: "111111111111", TargetName: "spot-manual"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.acquireEc2AdmissionGuard(&cfg, "spot-manual"); !errors.As(err, &refusal) {
		t.Fatalf("live daemon admitted manually terminated target: %v", err)
	}
	restarted := testRuntimeState(t)
	withOwner(restarted, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	if err := restarted.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.acquireEc2AdmissionGuard(&cfg, "spot-manual"); !errors.As(err, &refusal) {
		t.Fatalf("restarted daemon admitted manually terminated target: %v", err)
	}

	// Traversal paths must be classified identically by admission and core.
	traversal := filepath.Join(root, manualOp) + "/../" + manualOp + "/id_ed25519"
	if got := canonicalEc2Identity(traversal); got != "" {
		t.Fatalf("canonicalEc2Identity accepted traversal %q -> %q", traversal, got)
	}
	if op, ok := core.Ec2OperationOf(core.SshConnection{IdentityFile: &traversal}); ok {
		t.Fatalf("Ec2OperationOf accepted traversal %q -> %q", traversal, op)
	}
}

func TestEc2StartupOwnerWarningPushesNotice(t *testing.T) {
	sharedConfig := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", sharedConfig)
	root := core.Ec2RecordsDir()
	marker := filepath.Join(root, ".owner")

	var firstDB string
	t.Run("first_store", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		installIsolatedWriter(t)
		first := testRuntimeState(t)
		if err := first.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
			t.Fatalf("first startup hydration: %v", err)
		}
		body, err := os.ReadFile(marker)
		if err != nil || strings.TrimSpace(string(body)) == "" {
			t.Fatalf("first startup did not record owner before first EC2 host: %q %v", body, err)
		}
		firstDB = strings.TrimSpace(string(body))
		notices := first.notices.Lock()
		got := append([]surfaceNotice(nil), (*notices)...)
		first.notices.Unlock()
		if len(got) != 0 {
			t.Fatalf("unexpected notices on first store: %+v", got)
		}
	})

	// Second store sharing the same MJ_CONFIG_DIR before any EC2 host exists
	// must surface a user-visible startup notice without overwriting .owner.
	t.Run("second_store", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		installIsolatedWriter(t)
		second := testRuntimeState(t)
		if err := second.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
			t.Fatalf("second startup hydration: %v", err)
		}
		if body, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(body)) != firstDB {
			t.Fatalf("second startup overwrote owner: got %q (%v), want %q", body, err, firstDB)
		}
		notices := second.notices.Lock()
		found := false
		for _, n := range *notices {
			if strings.Contains(n.notice.Text, firstDB) && strings.Contains(n.notice.Text, root) && strings.Contains(n.notice.Text, marker) {
				if n.notice.Words == nil || n.notice.Words.IsZero() {
					second.notices.Unlock()
					t.Fatalf("startup ownership notice missing l10n words: %+v", n.notice)
				}
				if spanish := n.notice.In(l10n.For("es")).Text; spanish == n.notice.Text || !strings.Contains(spanish, firstDB) {
					second.notices.Unlock()
					t.Fatalf("startup ownership notice not localized per client: %q", spanish)
				}
				found = true
				break
			}
		}
		got := append([]surfaceNotice(nil), (*notices)...)
		second.notices.Unlock()
		if !found {
			t.Fatalf("missing startup ownership notice for %q in %+v", firstDB, got)
		}
	})
}

// unreadableEc2Destination is a daemon over an isolated store whose "ec2"
// target's host record could not be read at startup, with a stopped local
// session to move and a replacement service that reports its wakes.
type unreadableEc2Destination struct {
	r         *RuntimeState
	s         *ec2ReplacementService
	cfg       core.Config
	root      string
	operation string
	identity  string
	session   core.SessionRecord
	woken     chan ec2TestWake
}

type ec2TestWake struct {
	name string
	hint bool
}

func newUnreadableEc2Destination(t *testing.T) *unreadableEc2Destination {
	t.Helper()
	ctx := t.Context()
	d := &unreadableEc2Destination{root: core.Ec2RecordsDir(), operation: strings.Repeat("e", 32), woken: make(chan ec2TestWake, 8)}
	d.identity = filepath.Join(d.root, d.operation, "id_ed25519")
	ssh := core.SshConnection{Host: "ec2.test", IdentityFile: &d.identity, ExtraArgs: []string{}}
	d.cfg = core.DefaultConfig()
	d.cfg.Machines["ec2"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	d.cfg.Targets["ec2"] = core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeYolo, WorkspacePrefix: "work"}
	resumeMust(t, d.cfg.Save())
	resumeMust(t, os.MkdirAll(filepath.Join(d.root, d.operation), 0700))
	resumeMust(t, os.WriteFile(filepath.Join(d.root, d.operation, "resources.json"), []byte("bad json"), 0600))
	d.session = runtimeTestSession(strings.Repeat("1", 32), core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&d.session))
	d.r = testRuntimeStateLoadingTheStore(t)
	if !d.r.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx)) {
		t.Fatal("the profile catalog was already installed")
	}
	resumeMust(t, d.r.hydrateDeadConfiguredEc2Operations(ctx))
	d.s = newEc2ReplacementServiceWithConfig(d.r, ctx, ec2ReplacementServiceConfig{retryBaseBackoff: 10 * time.Millisecond, retryMaxBackoff: 40 * time.Millisecond})
	d.s.wakes.stop()
	d.s.wakes = newEc2ReplacementWakes(d.s.ctx, time.Second, func(_ context.Context, name string, hint bool) {
		select {
		case d.woken <- ec2TestWake{name, hint}:
		default:
			t.Errorf("unexpected extra wake of %s", name)
		}
	})
	d.r.setEc2ReplacementService(d.s)
	t.Cleanup(func() { d.r.setEc2ReplacementService(nil); d.s.stop() })
	return d
}

func (d *unreadableEc2Destination) repair(t *testing.T, terminated bool) {
	t.Helper()
	record := controller.Ec2Record{Operation: d.operation, Target: "ec2", Region: "region", State: controller.Ec2RecordStateActive, InstanceTerminated: terminated}
	resumeMust(t, record.Save(d.root))
}

func (d *unreadableEc2Destination) unreadable() bool {
	return withOwner(d.r, func(o *runtimeStateOwner) bool {
		info, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(d.identity)]
		return ok && info.Kind == ec2OperationUnreadable
	})
}

func (d *unreadableEc2Destination) wakeScheduled() bool {
	d.s.wakes.mu.Lock()
	defer d.s.wakes.mu.Unlock()
	return d.s.wakes.operations[d.operation] != nil
}

func (d *unreadableEc2Destination) recorded(t *testing.T) bool {
	t.Helper()
	terminated, err := store.IsEc2OperationTerminated(d.operation)
	resumeMust(t, err)
	return terminated
}

// A real admission records the termination, marks the host dead and wakes
// replacement.
func (d *unreadableEc2Destination) expectAdmissionActsOnTermination(t *testing.T) {
	t.Helper()
	var refusal *ec2AdmissionError
	if _, err := d.r.acquireEc2AdmissionGuard(&d.cfg, "ec2"); !errors.As(err, &refusal) {
		t.Fatalf("admission error %v, want an EC2 admission refusal", err)
	}
	if !d.recorded(t) {
		t.Error("admission did not record the EC2 termination")
	}
	if d.unreadable() {
		t.Error("admission did not mark the operation dead")
	}
	d.expectOneRecoveryWake(t)
}

// expectOneRecoveryWake waits for the replacement wake of the host's operation
// that follows recorded termination evidence: a recovery wake, not a Spot
// hint, and only one.
func (d *unreadableEc2Destination) expectOneRecoveryWake(t *testing.T) {
	t.Helper()
	select {
	case wake := <-d.woken:
		if wake != (ec2TestWake{name: d.operation}) {
			t.Fatalf("wake %+v, want a recovery wake of %s", wake, d.operation)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EC2 replacement was not woken")
	}
	select {
	case wake := <-d.woken:
		t.Fatalf("second wake %+v", wake)
	case <-time.After(100 * time.Millisecond):
	}
}

// eventually waits for cond, which the background recheck makes true.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A Move preview must not act on termination evidence that only its own
// recheck of an unreadable record found; the next real admission does.
func TestMovePrepareRefusesRepairedTerminatedEc2RecordWithoutRecordingIt(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	d := newUnreadableEc2Destination(t)
	d.repair(t, true)

	destination := "ec2"
	_, err := d.r.PrepareMoveSession(t.Context(), core.MoveSelection{SessionID: d.session.ID, TargetTemplateID: &destination})
	var refusal *ec2AdmissionError
	if !errors.As(err, &refusal) {
		t.Fatalf("prepare error %v, want an EC2 admission refusal", err)
	}
	if d.recorded(t) {
		t.Error("prepare recorded the EC2 termination")
	}
	if !d.unreadable() {
		t.Error("prepare marked the unreadable operation dead")
	}
	if d.wakeScheduled() {
		t.Error("prepare woke EC2 replacement")
	}

	d.expectAdmissionActsOnTermination(t)
}

// A preview that finds the repaired record live admits but keeps the
// unreadable marker, so a real admission still rechecks the record after it
// later reports termination.
func TestEc2PreviewOfRepairedLiveRecordKeepsTheUnreadableMarker(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	d := newUnreadableEc2Destination(t)
	d.repair(t, false)

	release, err := d.r.acquireEc2PreviewGuard(&d.cfg, "ec2")
	if err != nil {
		t.Fatalf("preview of a live record: %v", err)
	}
	if !d.r.hasPreSwapAdmissionsForEc2Identity(d.identity) {
		t.Error("preview does not hold the swap exclusion")
	}
	release()
	if !d.unreadable() {
		t.Fatal("preview removed the unreadable marker")
	}

	d.repair(t, true)
	d.expectAdmissionActsOnTermination(t)
}

// A record startup could not read and that is repaired to show a terminated
// host is acted on by the daemon itself, as a restart would act on it, with
// no admission, preview or configuration change on that target.
func TestRepairedTerminatedEc2RecordIsReadAgainWithoutAnAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	d := newUnreadableEc2Destination(t)
	d.s.startStartupRecovery()
	// Let passes over the still broken record run first.
	time.Sleep(50 * time.Millisecond)
	if !d.unreadable() || d.recorded(t) {
		t.Fatal("a pass over the broken record changed the marker or the store")
	}
	d.repair(t, true)

	eventually(t, "the termination is recorded and the host marked dead", func() bool {
		dead := withOwner(d.r, func(o *runtimeStateOwner) bool {
			info, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(d.identity)]
			return ok && info.Kind == ec2OperationDead
		})
		return dead && d.recorded(t)
	})
	d.expectOneRecoveryWake(t)
}

// setMachines replaces the daemon's machines, as a configuration reload
// that renames or removes the "ec2" machine would.
func (d *unreadableEc2Destination) setMachines(edit func(map[core.MachineID]core.Machine)) {
	withOwner(d.r, func(o *runtimeStateOwner) struct{} {
		cfg := o.controllerField.Config
		cfg.Machines = maps.Clone(cfg.Machines)
		edit(cfg.Machines)
		o.controllerField.Config = cfg
		return struct{}{}
	})
}

func (d *unreadableEc2Destination) renameMachine(name string) {
	d.setMachines(func(machines map[core.MachineID]core.Machine) {
		machines[core.MachineID(name)] = machines["ec2"]
		delete(machines, "ec2")
	})
}

func (d *unreadableEc2Destination) deadMark() (deadEc2OperationInfo, bool) {
	return withOwner(d.r, func(o *runtimeStateOwner) deadEc2OperationInfo {
			return o.deadConfiguredEc2Operations[canonicalEc2Identity(d.identity)]
		}), !d.unreadable() && withOwner(d.r, func(o *runtimeStateOwner) bool {
			_, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(d.identity)]
			return ok
		})
}

// A machine renamed while its record is unreadable still names the same
// host: the target stays blocked, and the repaired termination, whether the
// background recheck or a real admission finds it first, wakes the
// replacement of its host by operation.
func TestRenamedMachineKeepsItsUnreadableEc2RecordBlocked(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	expectRenamedMachineWoken(t, true)
}

func TestAdmissionOfARenamedMachineWakesItsHostByOperation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	expectRenamedMachineWoken(t, false)
}

func expectRenamedMachineWoken(t *testing.T, byRecheck bool) {
	t.Helper()
	d := newUnreadableEc2Destination(t)
	d.renameMachine("renamed")
	if byRecheck {
		d.s.startStartupRecovery()
		time.Sleep(50 * time.Millisecond)
		if !d.unreadable() {
			t.Fatal("renaming the machine unblocked its unreadable host")
		}
		d.repair(t, true)
		eventually(t, "the termination is recorded", func() bool { return d.recorded(t) && !d.unreadable() })
	} else {
		d.repair(t, true)
		var refusal *ec2AdmissionError
		if _, err := d.r.acquireEc2AdmissionGuard(&d.cfg, "ec2"); !errors.As(err, &refusal) {
			t.Fatalf("admission error %v, want an EC2 admission refusal", err)
		}
	}
	if mark, dead := d.deadMark(); !dead || mark.TargetName != "renamed" {
		t.Errorf("dead mark %+v (dead %v), want one for the renamed machine", mark, dead)
	}
	d.expectOneRecoveryWake(t)
}

// A host no machine names any more still has sessions recorded on it, so
// its unreadable marker keeps blocking their admissions until the record
// is read; the termination found then wakes no machine.
func TestUnreadableEc2RecordOfARemovedMachineKeepsBlockingRecordedPlacements(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	d := newUnreadableEc2Destination(t)
	d.setMachines(func(machines map[core.MachineID]core.Machine) { delete(machines, "ec2") })
	d.s.startStartupRecovery()
	time.Sleep(50 * time.Millisecond)
	if !d.unreadable() {
		t.Fatal("removing the machine dropped its unreadable marker")
	}
	var refusal *ec2AdmissionError
	if _, err := d.r.acquireRecordedEc2AdmissionGuard(d.identity, "ec2"); !errors.As(err, &refusal) {
		t.Fatalf("recorded admission error %v, want an EC2 admission refusal", err)
	}
	d.repair(t, true)

	eventually(t, "the termination is recorded", func() bool { return d.recorded(t) && !d.unreadable() })
	if _, dead := d.deadMark(); !dead {
		t.Error("the terminated host is not marked dead")
	}
	select {
	case wake := <-d.woken:
		t.Errorf("a host no machine names woke replacement: %+v", wake)
	case <-time.After(100 * time.Millisecond):
	}
}

// A live read that removes the marker while another read of the same
// record finds it terminated must not leave the host unmarked and without
// a replacement wake; once a swap has moved the machine to another host,
// the old host is not marked again.
func TestEc2TerminationFoundAfterALiveReadRemovedTheMarker(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	expectTerminationAfterLiveRead(t, false)
}

func TestEc2TerminationFoundAfterASwapDoesNotMarkTheOldHostAgain(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	expectTerminationAfterLiveRead(t, true)
}

func expectTerminationAfterLiveRead(t *testing.T, swapped bool) {
	t.Helper()
	d := newUnreadableEc2Destination(t)
	identity := canonicalEc2Identity(d.identity)
	info := withOwner(d.r, func(o *runtimeStateOwner) deadEc2OperationInfo { return o.deadConfiguredEc2Operations[identity] })
	if _, changed := d.r.settleUnreadableEc2Operation(identity, info, false); !changed {
		t.Fatal("the live read did not remove the marker")
	}
	if swapped {
		d.setMachines(func(machines map[core.MachineID]core.Machine) {
			other := filepath.Join(d.root, strings.Repeat("f", 32), "id_ed25519")
			ssh := machines["ec2"].(core.MachineSsh)
			ssh.SSH.IdentityFile = &other
			machines["ec2"] = ssh
		})
	}
	d.repair(t, true)

	terminated, err := d.r.ec2OperationTerminated(identity, "ec2", &info, true)
	if err != nil || !terminated {
		t.Fatalf("terminated %v, error %v", terminated, err)
	}
	if !d.recorded(t) {
		t.Error("the termination was not recorded")
	}
	_, dead := d.deadMark()
	if swapped {
		if dead {
			t.Error("the old host was marked dead again after the swap")
		}
		select {
		case wake := <-d.woken:
			t.Errorf("the old host woke replacement after the swap: %+v", wake)
		case <-time.After(100 * time.Millisecond):
		}
		return
	}
	if !dead {
		t.Error("the terminated host is not marked dead")
	}
	d.expectOneRecoveryWake(t)
}

// A record that is still broken, then missing, keeps the target blocked;
// once it is restored and live, the daemon unblocks the target without an
// admission and wakes no replacement.
func TestRepairedLiveEc2RecordUnblocksTheTargetWithoutAnAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	d := newUnreadableEc2Destination(t)
	d.s.startStartupRecovery()
	time.Sleep(50 * time.Millisecond)
	resumeMust(t, os.Remove(filepath.Join(d.root, d.operation, "resources.json")))
	time.Sleep(50 * time.Millisecond)
	if !d.unreadable() {
		t.Fatal("a missing record unblocked the target")
	}
	d.repair(t, false)

	eventually(t, "the unreadable marker is cleared", func() bool {
		return withOwner(d.r, func(o *runtimeStateOwner) bool {
			_, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(d.identity)]
			return !ok
		})
	})
	if d.recorded(t) {
		t.Error("a live record was recorded as terminated")
	}
	select {
	case wake := <-d.woken:
		t.Errorf("a live repair woke replacement: %+v", wake)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestEc2PreprovisionClaimSerializesWithAdmissionAndRollsBackOnRefusal(t *testing.T) {
	isolateTestStore(t)
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	op := strings.Repeat("f", 32)
	instanceID := "i-preprov-serial"
	identity := filepath.Join(root, op, "id_ed25519")
	rec := &controller.Ec2Record{
		Operation:   op,
		Target:      "spot",
		Account:     "123456789012",
		Region:      "us-east-1",
		InstanceID:  &instanceID,
		Spot:        true,
		AutoReplace: true,
		State:       controller.Ec2RecordStateActive,
		HostReady:   true,
		LaunchSpec: &controller.Ec2LaunchSpec{
			InstanceTypes: []string{"m8id.large"},
			Zones:         []string{"us-east-1a"},
			Runtime:       controller.Ec2Runtime("podman"),
		},
	}
	resumeMust(t, rec.Save(root))
	cfg := core.DefaultConfig()
	tpl := core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}
	ssh := core.SshConnection{Host: "198.51.100.1", IdentityFile: &identity}
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "mj-workspaces"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: tpl}
	configPath := core.ConfigPath()
	resumeMust(t, cfg.SaveTo(configPath))
	r := &RuntimeState{ownerField: async.NewMutex(newRuntimeStateOwner(controller.Controller{Config: cfg, State: core.NewStateState()}, func(string, l10n.Message) {}))}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	noticeAt := now.Add(-time.Second)
	var sawBlockedDuringSave bool
	region := "us-east-1"
	cloud := controller.NewEc2Cloud(&region, nil, &ec2FiveEIPExecutor{oldOp: op, running: true})
	deps := ec2ClaimEIPDeps{
		recordsRoot: root,
		configPath:  configPath,
		nowFunc:     func() time.Time { return now },
		preprovisionNoticeTime: func(got string) (time.Time, *ec2RetryEpisode) {
			if got == op {
				return noticeAt, &ec2RetryEpisode{}
			}
			return time.Time{}, nil
		},
		newID: func() (string, error) {
			// Checked before ClaimEc2HostReplacement writes SQLite: admission is already refused.
			_, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
			if err != nil {
				checkEc2Refusal(t, err, true)
				sawBlockedDuringSave = true
			}
			return "repl-1", nil
		},
	}
	res, err := claimEc2HostPreprovision(t.Context(), r, deps, rec, cloud, now.Format(time.RFC3339Nano))
	if err != nil || !res.Claimed || !sawBlockedDuringSave {
		t.Fatalf("claim=%+v err=%v sawBlocked=%v", res, err, sawBlockedDuringSave)
	}
	// Duplicate claim for the same in-flight op keeps its replacing mark intact.
	resDup, err := claimEc2HostPreprovision(t.Context(), r, deps, rec, cloud, now.Format(time.RFC3339Nano))
	if err != nil || resDup.Claimed {
		t.Fatalf("expected duplicate claim to be refused: %+v %v", resDup, err)
	}
	if _, err := r.acquireEc2AdmissionGuard(&cfg, "spot"); err == nil {
		t.Fatal("duplicate pre-provision claim cleared active replacing mark")
	} else {
		checkEc2Refusal(t, err, true)
	}
	// A failed claim on a fresh operation rolls back its speculative replacing mark.
	op2 := strings.Repeat("d", 32)
	identity2 := filepath.Join(root, op2, "id_ed25519")
	rec2 := *rec
	rec2.Operation = op2
	resumeMust(t, rec2.Save(root))
	ssh2 := core.SshConnection{Host: "198.51.100.1", IdentityFile: &identity2}
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh2, WorkspacePrefix: "mj-workspaces"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh2, ContainerTemplate: tpl}
	resumeMust(t, cfg.SaveTo(configPath))
	withOwner(r, func(o *runtimeStateOwner) struct{} { o.controllerField.Config = cfg; return struct{}{} })
	deps.preprovisionNoticeTime = func(got string) (time.Time, *ec2RetryEpisode) {
		if got == op2 {
			return noticeAt, &ec2RetryEpisode{}
		}
		return time.Time{}, nil
	}
	deps.newID = func() (string, error) { return "repl-2", nil }
	res2, err := claimEc2HostPreprovision(t.Context(), r, deps, &rec2, cloud, now.Format(time.RFC3339Nano))
	if err != nil || res2.Claimed {
		t.Fatalf("expected busy refusal on second op while first is in flight: %+v %v", res2, err)
	}
	release, err := r.acquireEc2AdmissionGuard(&cfg, "spot")
	if err != nil {
		t.Fatalf("speculative mark leaked after refused claim: %v", err)
	}
	release()
}
