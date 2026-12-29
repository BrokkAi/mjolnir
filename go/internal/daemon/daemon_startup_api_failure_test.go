package daemon

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestAPIStartupFailureJoinsDaemonTasks(t *testing.T) {
	// The epilogue arms a process-exit watchdog, so run in a fresh process.
	const child = "MJ_TEST_API_STARTUP_FAILURE"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(t.Name()).IsolatedStore(t.TempDir()).Env(child, "1").
			EnvRemove("MJ_SESSION_ID").EnvRemove("BASH_ENV").
			Env("MJ_DAEMON_LISTEN", "127.0.0.1:0").Env("MJ_DAEMON_API_LISTEN", "127.0.0.1:0").
			EnvRemove("MJ_DAEMON_API_TOKEN").Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	// Bootstrap restores this queue before startAPI tries to write the token.
	session := apiParentRecord("child-1", "helper")
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	enqueueApiPrompt(t, "restore")
	path := server.APITokenPath()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	work, err := core.UpgradeStartupRecovery()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	token := newCancellationToken(ctx)
	defer cancelToken(token)
	var clock epilogueClock
	err = runDaemonRuntime(ctx, &clock, nil, token, nil, core.DefaultConfig(), nil, nil, work)
	// Capture before cancelling either context or stopping the writer.
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	if n == len(buf) {
		t.Fatal("truncated daemon stacks")
	}
	stacks := string(buf[:n])
	if err == nil || !strings.Contains(err.Error(), "persist Mjolnir API token "+path) {
		t.Fatalf("expected API token persistence failure, got %v", err)
	}
	if clock.began.IsZero() {
		t.Error("API start failure skipped the startup-failure epilogue")
	}
	for _, frame := range []string{
		"sessionruntime.(*sessionManager).run",
		"daemon.delegationRun",
		"daemon.storeCleanupRun",
		"daemon.(*RuntimeState).runStartupQueue",
		"daemon.(*RuntimeState).removeLeftoverStaging",
		"controller.SweepLocalCheckpointLeftovers",
		// The mirror sweep and host snapshot cache expiry are anonymous tasks.
		"daemon.runDaemonRuntime.func",
	} {
		if strings.Contains(stacks, frame) {
			t.Errorf("API start failure returned with %s still running", frame)
		}
	}
}
