//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestAutomaticUpgradeRecoversPendingResize(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	path := func(name string) string { return filepath.Join(storage.path(), name) }
	config := path("config/config.toml")
	mustWrite(t, config, []byte(`version = 1
[phone]
enabled = false
[targets.podman]
kind = "local-podman"
image = "target"
memory_hard_limit = true
`), 0600)
	cfg, err := core.ConfigLoadFrom(config)
	if err != nil {
		t.Fatal(err)
	}
	db := currentStore(t, storage)
	session := store.TestSession(core.LatchRelaySession, "bundle")
	name, err := core.ResourceName(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	session.State, session.TargetTemplateID = core.SessionStateParked, "podman"
	session.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}}
	session.AdditionalMounts, session.Checkpoint = nil, nil
	session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 4 << 30}
	targetRuntime := core.TargetRuntimeSettingsFromTemplate(cfg.Targets["podman"])
	targetRuntime.ContainerSettings = &core.ContainerSettings{ResourceAllocation: session.ResourceAllocation}
	session.TargetRuntime = &targetRuntime
	if err := store.SaveSessionTo(db, &session); err != nil {
		t.Fatal(err)
	}
	read := func() *core.SessionRecord {
		state, err := store.LoadStateFrom(db)
		if err != nil {
			t.Fatal(err)
		}
		return state.Sessions.GetShared(session.ID)
	}

	// Separate engine logs show which daemon issued each command. The first
	// update never finishes and the new daemon sees the original limits.
	script, err := os.ReadFile("../../internal/daemon/testdata/container-upgrade.sh")
	if err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(storage.path(), "podman", string(script))
	if runtime.GOOS == "darwin" {
		// Provide enough simulated host capacity for the 3 CPU / 8 GiB fixture
		// on 7 GiB macOS CI runners, just as podman is faked above.
		core.InstallScriptOnlyFake(storage.path(), "sysctl", "#!/bin/sh\ncase \"$*\" in\n\"-n hw.memsize\") echo 34359738368 ;;\n\"-n hw.logicalcpu\") echo 8 ;;\n*) exec /usr/sbin/sysctl \"$@\" ;;\nesac\n")
	}
	start := func(cmd *exec.Cmd, dir, mode string) client.DaemonMetadata {
		t.Helper()
		if err := os.Mkdir(path(dir), 0700); err != nil {
			t.Fatal(err)
		}
		setEnv(cmd, "PATH", storage.path()+":"+os.Getenv("PATH"))
		setEnv(cmd, "MJ_TEST_REMOTE", path(dir))
		setEnv(cmd, "MJ_TEST_NAME", name)
		setEnv(cmd, "MJ_TEST_ID", session.ID)
		setEnv(cmd, "MJ_TEST_MODE", mode)
		if status, log := runClientWithDeadline(t, cmd, path(dir+".log")); !status.Success() {
			t.Fatal(log)
		}
		return readDaemonMetadata(t, path("data/daemon.json"))
	}
	defer func() {
		if t.Failed() {
			t.Log(readOrError(path("old/log")), readOrError(path("new/log")))
		}
	}()
	old := start(olderStartupCommand(t, storage), "old", "parked-resize-drain")
	defer mustWrite(t, path("old/unstall"), nil, 0600)
	endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(path("data")))
	if err != nil || endpoint == nil {
		t.Fatalf("missing API endpoint: %v", err)
	}
	http, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
	if err != nil {
		t.Fatal(err)
	}
	want := core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30}
	done := make(chan error, 1)
	go func() {
		_, err := http.SetSessionContainerSettings(t.Context(), session.ID, want, nil, nil)
		done <- err
	}()
	deadline := time.Now().Add(time.Minute)
	waitUntil(t, deadline, 20*time.Millisecond, func() bool { return exists(path("old/entered")) || len(done) > 0 }, "first update never started")
	if !exists(path("old/entered")) {
		t.Fatalf("resize ended before update: %v", <-done)
	}
	settings := read().TargetRuntime.ContainerSettings
	pending := settings.PendingResize
	if pending == nil || pending.ContainerID != "source-container" || pending.Change.ResourceAllocation != want || settings.UnconfirmedResize == nil || *settings.UnconfirmedResize != want {
		t.Fatalf("pending %+v, charge %+v", pending, settings.UnconfirmedResize)
	}

	next := start(ordinaryStartupCommand(t, storage), "new", "parked-resize-parked")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("durably accepted resize: %v", err)
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("resize request did not finish during handoff")
	}
	if next.Pid == old.Pid {
		t.Fatal("old daemon still serving")
	}
	waitUntil(t, deadline, 20*time.Millisecond, func() bool {
		record := read()
		applied := record.TargetRuntime.ContainerSettings
		return record.ResourceAllocation == want && applied.ResourceAllocation == want && applied.PendingResize == nil
	}, "replacement daemon did not commit the pending resize")
	log := readOrError(path("new/log"))
	before, _, updated := strings.Cut(log, "update --cpus 3 --memory 8589934592 source-container")
	if !updated || !strings.Contains(before, "container inspect source-container") {
		t.Fatalf("expected inspection before retry, got %s", log)
	}
}
