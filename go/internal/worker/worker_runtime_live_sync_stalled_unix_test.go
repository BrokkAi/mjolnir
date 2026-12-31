//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1868: a disconnected stalled capture kept the live-sync slot.
func TestStalledLiveSyncCaptureIsStoppedWhenTheConnectionEnds(t *testing.T) {
	skipOnWindows(t, windowsLacksCheckpointAndMove)
	temp := t.TempDir()
	root, repo, origin := filepath.Join(temp, "worker"), filepath.Join(temp, "repo"), filepath.Join(temp, "origin.git")
	for _, dir := range []string{root, repo} {
		if err := os.MkdirAll(dir, 0777); err != nil {
			t.Fatal(err)
		}
	}
	testSupportGit(temp, "init", "--bare", origin)
	testSupportGit(repo, "init", "-b", "main")
	testSupportGit(repo, "config", "user.email", "test@example.org")
	testSupportGit(repo, "config", "user.name", "Test")
	testSupportGit(repo, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("initial"), 0666); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "add", "file")
	testSupportGit(repo, "commit", "-m", "initial")
	testSupportGit(repo, "push", "origin", "main")
	launch, err := json.Marshal(map[string]any{"session_id": "session-a", "harness": "antigravity", "harness_home": filepath.Join(temp, "home"), "bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{}, "cwd": repo, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launch.json"), launch, 0666); err != nil {
		t.Fatal(err)
	}
	durable, err := DurableRelayOpen(root, "session-a", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	wake, fatal := newDispatchWakeChannel(), make(chan error, 1)
	connect := func() (*testStreamConn, *bufio.Reader, *core.JoinHandle[error]) {
		server, client := runtimeUnixStreamPair(t)
		task := core.Spawn(func() error {
			return serveClientWithMemory(context.Background(), server, relay, wake, credentialEndpointResult{err: errors.New("no credentials")}, defaultConnectionRuntime(), fatal)
		})
		t.Cleanup(func() { client.Close() })
		return client, bufio.NewReader(client), task
	}
	join := func(task *core.JoinHandle[error]) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err, joinErr := task.Join(ctx)
		if err != nil || joinErr != nil {
			t.Fatalf("server: %v, join: %v", err, joinErr)
		}
	}
	request := func(c *testStreamConn, r *bufio.Reader, body core.RelayRequest) core.RelayResponseEnvelope {
		t.Helper()
		runtimeUnixSend(t, c, "test", body)
		for {
			response := runtimeUnixReceive(t, r, c)
			if body, ok := response.Body.(core.RelayResponseBodyOk); ok {
				if _, progress := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); progress {
					continue
				}
			}
			return response
		}
	}
	repository := core.SyncRepository{ID: "primary", Checkout: repo, Primary: true}
	prepare := func(c *testStreamConn, r *bufio.Reader) core.RelayResponsePayloadSyncPrepared {
		t.Helper()
		payload := runtimeUnixPayload(t, request(c, r, core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{repository}}))
		prepared, ok := payload.(core.RelayResponsePayloadSyncPrepared)
		if !ok {
			t.Fatalf("prepare: %#v", payload)
		}
		return prepared
	}
	release := func(c *testStreamConn, r *bufio.Reader, id string) {
		t.Helper()
		payload := runtimeUnixPayload(t, request(c, r, core.RelayRequestReleaseSync{PrepareID: id}))
		if _, ok := payload.(core.RelayResponsePayloadSyncReleased); !ok {
			t.Fatalf("release: %#v", payload)
		}
	}
	empty := func() {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(root, "sync-staging"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("staging: %v, %v", entries, err)
		}
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(temp, "bin")
	if err := os.Mkdir(bin, 0777); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	stall, fail, ready := filepath.Join(temp, "stall"), filepath.Join(temp, "fail"), filepath.Join(temp, "ready")
	pidFile, childFile := filepath.Join(temp, "pid"), filepath.Join(temp, "child-pid")
	indexFilePathFile := filepath.Join(temp, "index-file")
	originalPath := os.Getenv("PATH")
	// The resolved Git may itself be a wrapper that looks up Git on PATH.
	// The stall is inside `git update-index`, holding the lock Git takes on
	// the capture's private index, as a real Git does while writing it.
	script := fmt.Sprintf("#!/bin/sh\nif [ -e %s ]; then\n case \" $* \" in *\" update-index \"*)\n  echo \"$GIT_INDEX_FILE\" > %s\n  : > \"$GIT_INDEX_FILE.lock\"\n  : > \"$GIT_INDEX_FILE.stash.12345\"\n  : > \"$GIT_INDEX_FILE.stash.12345.lock\"\n  echo $$ > %s\n  sleep 600 &\n  echo $! > %s\n  : > %s\n  wait;;\n esac\nfi\nif [ -e %s ]; then exit 1; fi\nPATH=%s; export PATH\nexec %s \"$@\"\n", quote(stall), quote(indexFilePathFile), quote(pidFile), quote(childFile), quote(ready), quote(fail), quote(originalPath), quote(realGit))
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+originalPath)
	touch := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0666); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(what string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !condition() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("edited"), 0666); err != nil {
		t.Fatal(err)
	}
	touch(stall)
	a, _, taskA := connect()
	runtimeUnixSend(t, a, "stall", core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{repository}})
	wait("git ready", func() bool { _, err := os.Stat(ready); return err == nil })
	indexFileData, err := os.ReadFile(indexFilePathFile)
	if err != nil {
		t.Fatal(err)
	}
	indexFile := strings.TrimSpace(string(indexFileData))
	if indexFile == "" {
		t.Fatal("the Git stub did not record GIT_INDEX_FILE")
	}
	pids := []int{}
	for _, file := range []string{pidFile, childFile} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			if pid != 0 {
				_ = testKillProcess(pid)
			}
		}
	})
	a.Close()
	join(taskA)
	for i, pid := range pids {
		// The killed fixture's sleep is reparented; a zombie left for a PID 1
		// that does not reap counts as gone.
		wait(fmt.Sprintf("pid %d to exit", pid), func() bool { return !client.ProcessIsAlive(uint32(pid)) })
		pids[i] = 0
	}
	empty()
	if _, err := os.Stat(indexFile); !os.IsNotExist(err) {
		t.Fatalf("the cancelled capture left private index %s (%v)", indexFile, err)
	}
	if sidecars, err := filepath.Glob(indexFile + ".*"); err != nil || len(sidecars) != 0 {
		t.Fatalf("the cancelled capture left private index sidecars %v (%v)", sidecars, err)
	}
	if locks, err := filepath.Glob(filepath.Join(repo, ".git", ".tmp*")); err != nil || len(locks) != 0 {
		t.Fatalf("the cancelled capture left %v in the Git directory (%v)", locks, err)
	}
	if !relay.liveSync.TryLock() {
		t.Fatal("sync lock still held")
	}
	relay.liveSync.Unlock()
	remove(stall)
	touch(fail)
	b, reader, taskB := connect()
	failed := prepare(b, reader)
	if len(failed.Git) != 1 {
		t.Fatalf("git: %#v", failed.Git)
	}
	if _, ok := failed.Git[0].Capture.(core.GitCaptureFailed); !ok {
		t.Fatalf("capture: %#v", failed.Git)
	}
	release(b, reader, failed.PrepareID)
	invalid := repository
	invalid.ID = "../x"
	answer := request(b, reader, core.RelayRequestPrepareSync{Known: []core.KnownFile{}, Repositories: []core.SyncRepository{invalid}})
	if _, ok := answer.Body.(core.RelayResponseBodyError); !ok {
		t.Fatalf("invalid repository: %#v", answer)
	}
	remove(fail)
	captured := prepare(b, reader)
	if len(captured.Git) != 1 {
		t.Fatalf("git: %#v", captured.Git)
	}
	if _, ok := captured.Git[0].Capture.(core.GitCaptureCaptured); !ok {
		t.Fatalf("capture: %#v", captured.Git)
	}
	payload := runtimeUnixPayload(t, request(b, reader, core.RelayRequestReadSyncRange{PrepareID: captured.PrepareID, File: "fields.json", Len: 1}))
	if _, ok := payload.(core.RelayResponsePayloadSyncRange); !ok {
		t.Fatalf("read: %#v", payload)
	}
	release(b, reader, captured.PrepareID)
	_ = prepare(b, reader)
	b.Close()
	join(taskB)
	empty()
	c, readerC, taskC := connect()
	last := prepare(c, readerC)
	release(c, readerC, last.PrepareID)
	c.Close()
	join(taskC)
	empty()
}
