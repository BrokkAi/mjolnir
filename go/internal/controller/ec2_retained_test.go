package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestRecordedEc2TombstoneRetainedMoveOnReusedIP(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_RETAINED_EC2_TOMBSTONE") {
		return
	}
	installIsolatedWriter(t)
	records := core.Ec2RecordsDir()
	oldDir := filepath.Join(records, "old-operation")
	requireNoError(t, os.MkdirAll(oldDir, 0o777))
	oldKey := filepath.Join(oldDir, "id_ed25519")
	newKey := filepath.Join(records, "new-operation", "id_ed25519")
	requireNoError(t, os.WriteFile(filepath.Join(oldDir, "resources.json"), []byte(`{"operation":"old-operation","region":"us-east-1","instance_id":"i-old","instance_terminated":true,"state":"cleaned_up"}`), 0o666))
	path := filepath.Join(filepath.Dir(records), "config.toml")
	requireNoError(t, os.WriteFile(path, []byte(fmt.Sprintf("version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\nidentity_file = %s\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n", tomlBasicString(newKey))), 0o666))
	config, err := core.ConfigLoadFrom(path)
	requireNoError(t, err)
	source := boxSession(t)
	source.State = core.SessionStateStopped
	source.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{IdentityFile: &oldKey}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	requireNoError(t, store.SaveSession(&source))
	environment, err := store.SessionEnvironment(source.ID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("missing environment")
	}
	body, err := json.Marshal(source)
	requireNoError(t, err)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at,environment_id) VALUES ('move-one',?1,?2,'[]','now',?3)", source.ID, string(body), environment.ID)
	requireNoError(t, err)
	current := source
	current.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{IdentityFile: &newKey}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(current.ID, current)
	executor := newControlledExecutor(nil, false)
	permit, err := store.WorkerTestPermit(context.Background(), source.ID, "retained ec2 tombstone")
	requireNoError(t, err)
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	for _, runtime := range []*core.TargetRuntimeSettings{nil, source.TargetRuntime} {
		controller.State.Sessions.GetMut(current.ID).TargetRuntime = runtime
		_, err = store.WorkerTestRunBlocking(ctx, source.ID, "retained ec2 reference", executor, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, controller.CleanupRetainedMoveSource(ctx, source.ID, "move-one", executor)
		})
		if err == nil {
			t.Fatal("accepted a reference without a distinct SSH identity")
		}
	}
	controller.State.Sessions.GetMut(current.ID).TargetRuntime = current.TargetRuntime
	_, err = store.WorkerTestRunBlocking(ctx, source.ID, "retained ec2 tombstone", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.CleanupRetainedMoveSource(ctx, source.ID, "move-one", executor)
	})
	requireNoError(t, err)
	sources, err := store.RetainedMoveSources(source.ID)
	requireNoError(t, err)
	if len(sources) != 0 {
		t.Fatal("retained source remains")
	}
	if calls := executor.recorded(); len(calls) != 0 {
		t.Fatalf("unexpected subprocesses: %v", calls)
	}
}
