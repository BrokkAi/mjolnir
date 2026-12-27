package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The Resume preview confirms an EC2 loss with a read-only AWS query. It must
// not record the termination: only the Resume that follows commits the loss.
// "recorded identity differs" reaches the loss in recordedPlacementLoss; "host
// unreachable" reaches it at the end of ClassifyTargetLoss.
func TestResumePreflightDoesNotRecordEc2Termination(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	controller, id, _, _, _ := mirroredRawHost(t)
	terminated := "terminated"
	executor := awsFake(t, &terminated)
	records := core.Ec2RecordsDir()
	for _, tc := range []struct {
		name      string
		operation string
		// configuredIdentity makes the configured host use the recorded SSH
		// identity, so only an unreachable host shows the loss.
		configuredIdentity bool
	}{
		{"recorded identity differs", strings.Repeat("a", 32), false},
		{"host unreachable", strings.Repeat("b", 32), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation := filepath.Join(records, tc.operation)
			requireNoError(t, os.MkdirAll(operation, 0o777))
			requireNoError(t, os.WriteFile(filepath.Join(operation, "resources.json"), []byte(fmt.Sprintf(`{"operation":%q,"region":"us-east-1","account":"123","instance_id":"i-test","state":"active"}`, tc.operation)), 0o666))
			identity := filepath.Join(operation, "id_ed25519")
			session := *controller.State.Sessions.GetShared(id)
			session.TargetRuntime = &core.TargetRuntimeSettings{
				Kind:            core.LocatorKindName(session.Target),
				Connection:      core.TargetConnectionSsh{SSH: core.SshConnection{Host: "gone.example.test", IdentityFile: &identity}},
				ExecutionPolicy: core.ExecutionPolicyUnconstrained,
			}
			requireNoError(t, store.SaveSession(&session))
			controller.State.Sessions.Insert(id, session)
			// Commit reloads the configuration under its lock, so the file
			// carries the host the controller classifies against.
			hostConfig := "version = 1\n[machines.lost-host]\nkind = \"ssh\"\nhost = \"gone.example.test\"\n"
			if tc.configuredIdentity {
				hostConfig += fmt.Sprintf("identity_file = %s\n", tomlBasicString(identity))
			}
			hostConfig += "[targets.lost-host]\nkind = \"bare\"\nmachine = \"lost-host\"\n"
			configPath := core.CurrentConfigLayout().ConfigTOML()
			requireNoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
			requireNoError(t, os.WriteFile(configPath, []byte(hostConfig), 0o600))
			loaded, err := core.ConfigLoadFrom(configPath)
			requireNoError(t, err)
			controller.Config.Machines = loaded.Machines
			controller.Config.Targets["lost-host"] = loaded.Targets["lost-host"]

			preview, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, executor)
			requireNoError(t, err)
			if _, ok := preview.(core.ResumeRepositorySourcePreflightConvertingRawCheckout); !ok {
				t.Fatalf("the preview did not recognise the loss and convert the checkout: %#v", preview)
			}
			if term, found, err := store.LoadEc2TerminatedOperation(tc.operation); err != nil || found {
				t.Fatalf("the preview wrote the EC2 termination %+v (err %v)", term, err)
			}
			// The loss is recognised without a stored row, so Commit can act on it.
			classified, err := ClassifyTargetLoss(controller, id, executor)
			requireNoError(t, err)
			lost, ok := classified.(TargetLossClassificationLost)
			if !ok {
				t.Fatalf("classification = %#v, want a loss", classified)
			}
			if term, found, err := store.LoadEc2TerminatedOperation(tc.operation); err != nil || found {
				t.Fatalf("classification wrote the EC2 termination %+v (err %v)", term, err)
			}
			durable, err := store.ReadDurableSessionRecord(id)
			requireNoError(t, err)
			if durable == nil || !lost.Value.StillMatches(durable, &controller.Config) {
				t.Fatal("the loss no longer matches the session while its termination is unrecorded")
			}
			// The lifecycle operation that acts on the loss persists the termination.
			_, err = CommitConfirmedTargetLoss(durable, lost.Value)
			requireNoError(t, err)
			term, found, err := store.LoadEc2TerminatedOperation(tc.operation)
			requireNoError(t, err)
			if !found || term.InstanceID != "i-test" || term.Region != "us-east-1" || term.Account != "123" {
				t.Fatalf("Commit recorded %+v (found %v)", term, found)
			}
		})
	}
}

// Retiring an environment with a confirmed loss persists the EC2 termination
// before it acts, the same way Commit does for the session.
func TestRetiringAnEnvironmentRecordsItsConfirmedEc2Termination(t *testing.T) {
	const test = "retiring_an_environment_records_its_confirmed_ec2_termination"
	if !isolatedEnvironmentChild(t, "MJ_TEST_RETIRE_RECORDS_EC2_TERMINATION") {
		return
	}
	installIsolatedWriter(t)
	records := core.Ec2RecordsDir()
	operation := strings.Repeat("c", 32)
	operationDir := filepath.Join(records, operation)
	requireNoError(t, os.MkdirAll(operationDir, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(operationDir, "resources.json"), []byte(fmt.Sprintf(`{"operation":%q,"region":"us-east-1","account":"123","instance_id":"i-test","state":"active"}`, operation)), 0o666))
	configPath := filepath.Join(filepath.Dir(records), "config.toml")
	requireNoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\nidentity_file = %s\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n", tomlBasicString(filepath.Join(operationDir, "id_ed25519")))), 0o666))
	config, err := core.ConfigLoadFrom(configPath)
	requireNoError(t, err)
	session := boxSession(t)
	session.State = core.SessionStateRunning
	identity := filepath.Join(operationDir, "id_ed25519")
	session.TargetRuntime = &core.TargetRuntimeSettings{
		Kind:            core.LocatorKindName(session.Target),
		Connection:      core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &identity}},
		ExecutionPolicy: core.ExecutionPolicyUnconstrained,
	}
	requireNoError(t, store.SaveSession(&session))
	_, err = store.PublishGeneration(session.ID, 1, 0, "test-generation", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(session.ID, session)
	terminated := "terminated"
	executor := awsFake(t, &terminated)
	classified, err := ClassifyTargetLoss(controller, session.ID, executor)
	requireNoError(t, err)
	lost, ok := classified.(TargetLossClassificationLost)
	if !ok {
		t.Fatalf("classification = %#v, want a loss", classified)
	}
	if _, found, err := store.LoadEc2TerminatedOperation(operation); err != nil || found {
		t.Fatalf("classification wrote the EC2 termination (found %v, err %v)", found, err)
	}
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	environment, err = store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	permit, err := store.WorkerTestPermit(context.Background(), session.ID, test)
	requireNoError(t, err)
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	_, err = store.WorkerTestRunBlocking(ctx, session.ID, test, executor, func(ctx context.Context) (struct{}, error) {
		_, _, err := retireOwnedEnvironmentWithLoss(ctx, *environment, &config, executor, BranchDispositionKeep, CheckoutDispositionRemove, cloneRetirementPrerequisiteNone, lost.Value)
		return struct{}{}, err
	})
	// The worker stop may fail on the fake host; the termination is kept regardless.
	t.Logf("retirement: %v", err)
	term, found, err := store.LoadEc2TerminatedOperation(operation)
	requireNoError(t, err)
	if !found || term.InstanceID != "i-test" || term.Region != "us-east-1" || term.Account != "123" {
		t.Fatalf("retirement recorded %+v (found %v)", term, found)
	}
}
