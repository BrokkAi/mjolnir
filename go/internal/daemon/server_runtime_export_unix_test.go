//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStoppedPatchExportRefusesADisappearingBase(t *testing.T) {
	dir := t.TempDir()
	origin := controller.CommittedRepository(t)
	checkout := filepath.Join(dir, "checkout")
	store.TestGit(dir, []string{"clone", origin, checkout})
	base := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{{
		ID: "project", Checkout: checkout, Ownership: checkpoint.CheckoutOwnershipManaged(), OriginOverride: &origin, PackPath: filepath.Join(dir, "origin.pack"), Exclusions: checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceOrigin},
	}}, checkpoint.SessionCaptureConsent{Repositories: map[string]checkpoint.CaptureConsent{"project": {}}})
	if err != nil {
		t.Fatal(err)
	}
	snap := captured.Repositories["project"]
	repo := checkpoint.RepositorySnapshot{Metadata: core.RepositoryMetadata{ID: "project", RelativeDestination: "project", Origin: origin, BaseCommit: base, HeadCommit: base, OriginDelta: &snap.Metadata}, OriginDeltaPack: snap.Pack}
	record := store.CheckpointTestSession("stopped-1")
	record.State = core.SessionStateStopped
	archive := controller.WriteCheckpointArchiveInput(dir, record.ID, controller.CheckpointArchiveInput(record.ID, 0, []checkpoint.RepositorySnapshot{repo}, nil))
	record.Checkpoint = &archive

	// Only the diff's final resolution fails. Restore and the availability check use real Git.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	const shim = `#!/bin/sh
case "$*" in
  *"rev-parse --verify --end-of-options "*"^{commit}") exit 128 ;;
esac
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	address := exportTestServer(t, &ApiBackend{exports: stoppedExports{record: record}})

	for _, token := range []string{"direct", "public"} {
		for lang, advice := range map[string]string{"en": "choose one with", "fr": "Choisissez-en une avec"} {
			t.Run(token+"/"+lang, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address.String()+"/api/v1/sessions/"+record.ID+"/export", strings.NewReader(`{"kind":"patch"}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept-Language", lang)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var body struct{ Error string }
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					t.Fatal(resp.Status, err)
				}
				if resp.StatusCode != http.StatusConflict || !strings.Contains(body.Error, advice+" `mj diff --base <commit>`") || strings.Contains(body.Error, "mj-export-") || strings.Contains(body.Error, dir) || strings.Contains(body.Error, origin) {
					t.Errorf("%s: %s", resp.Status, body.Error)
				}
			})
		}
	}
}

func exportTestServer(t *testing.T, backend *ApiBackend) netip.AddrPort {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(listener.Addr().String())
	options := viewerTestOptions(t, address)
	options.SetSubagentBackend(backend)
	options.SetLoopbackToken("direct")
	options.SetAPIToken("public")
	done := make(chan error, 1)
	go func() { done <- server.RunServerOnListener(context.Background(), options, listener) }()
	t.Cleanup(func() {
		options.ShutdownCancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return address
}

func TestCheckpointExportNotices(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("checkpoint exports")
	liveMust(t, err)
	machine, err := core.NewMachineID("removed")
	liveMust(t, err)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(t.TempDir(), "profile"))
	liveMust(t, config.Save())
	const recovery = "This export uses the recovery copy from "
	const history = "The latest checkpoint contains only session history. This export uses an older recovery copy from "
	const newerArchive = "2100-01-01T00:00:00Z"
	idFor := func(digit string) string { return strings.Repeat(digit, 32) }
	for _, tc := range []struct {
		id, name    string
		state       core.SessionState
		target      core.TargetLocator
		archiveTime string
		notice      string
	}{
		{idFor("1"), "lost", core.SessionStateLost, nil, "", recovery},
		{idFor("2"), "target missing", core.SessionStateRunning, core.TargetLocatorLocalBare{WorkerRoot: "/missing/" + idFor("2")}, "", recovery},
		{idFor("3"), "removed machine", core.SessionStateError, core.TargetLocatorSshBare{Host: "removed.test", Workspace: "work/" + idFor("3")}, "", recovery},
		{idFor("8"), "ec2_fenced", core.SessionStateError, nil, "", recovery},
		{idFor("4"), "history before cleanup", core.SessionStateStopped, core.TargetLocatorLocalBare{WorkerRoot: "/retained/" + idFor("4")}, "", history},
		{idFor("5"), "history after cleanup", core.SessionStateStopped, nil, "", history},
		{idFor("6"), "clean suspend", core.SessionStateStopped, nil, "", ""},
		{idFor("7"), "archive newer than history", core.SessionStateStopped, nil, newerArchive, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			session := store.CheckpointTestSession(id)
			session.WorkspaceID = workspace.ID
			session.NoGithubCredentials = true
			session.State = tc.state
			session.Target = tc.target
			if _, remote := tc.target.(core.TargetLocatorSshBare); remote {
				session.MachineID = &machine
			}
			archive := localGitCheckpointArchive(t, id)
			if tc.archiveTime != "" {
				archive.CreatedAt = tc.archiveTime
			}
			session.Checkpoint = &archive
			liveMust(t, store.SaveSession(&session))
			if tc.state == core.SessionStateRunning {
				state, changed, err := store.MarkSessionTargetMissingIfCurrent(id, "managed target is missing", "2026-12-26T00:00:01Z", session.UpdatedAt)
				liveMust(t, err)
				if !changed || state != core.SessionStateError {
					t.Fatalf("mark missing: %v changed %v", state, changed)
				}
			}
			if tc.notice == history || tc.archiveTime == newerArchive {
				manifest, err := core.SerdeJSON(checkpoint.Manifest{
					Files:       controller.MirrorGitParts(id, nil),
					HistoryOnly: true,
					Git:         core.GitCaptureBorrowed{},
				})
				liveMust(t, err)
				_, err = store.PublishTestGeneration(id, 1, 0, "history", string(manifest), true)
				liveMust(t, err)
			}
			backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, delegationExports{testRuntimeStateLoadingTheStore(t)})
			address := exportTestServer(t, &backend)
			for _, kind := range []string{"patch", "bundle"} {
				t.Run(kind, func(t *testing.T) {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address.String()+"/api/v1/sessions/"+id+"/export", strings.NewReader(`{"kind":"`+kind+`"}`))
					liveMust(t, err)
					req.Header.Set("Authorization", "Bearer direct")
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept-Language", "en")
					resp, err := http.DefaultClient.Do(req)
					liveMust(t, err)
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					liveMust(t, err)
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("%s: %.200q", resp.Status, body)
					}
					if kind == "patch" && !bytes.Contains(body, []byte("+edited after the commit")) {
						t.Fatalf("missing checkpoint edit: %.200q", body)
					}
					if kind == "bundle" && !bytes.HasPrefix(body, []byte("# v2 git bundle")) {
						t.Fatalf("%s: %.200q", resp.Status, body)
					}
					want := tc.notice
					if want != "" {
						want += archive.CreatedAt + ". Later work may be missing."
					}
					if got := resp.Header.Get(server.ExportNoticeHeader); got != want {
						t.Errorf("notice = %q, want %q", got, want)
					}
				})
			}
		})
	}
}

func TestExportDuringTurnSync(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "export_during_turn_sync") {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"patch", "bundle"} {
		for j, phase := range []string{"resume", "live"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				id := strings.Repeat(string("1234"[2*i+j]), 32)
				session := controller.ManagedCloneSession(controller.CommittedRepository(t), id)
				archive := localGitCheckpointArchive(t, id)
				session.Checkpoint = &archive
				root := filepath.Join(t.TempDir(), id)
				liveMust(t, os.MkdirAll(root, 0755))
				core.InstallScriptOnlyFake(root, "hel", "printf live-"+kind)
				saveLive := func() {
					session.State = core.SessionStateRunning
					session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
					liveMust(t, store.SaveSession(&session))
				}
				if phase == "resume" {
					session.State = core.SessionStateStopped
					session.Target = nil
					liveMust(t, store.SaveSession(&session))
				} else {
					saveLive()
				}
				state := testRuntimeStateLoadingTheStore(t)
				committed, err := store.SubscribeCommittedState()
				liveMust(t, err)
				state.committed = committed
				api := NewApiBackend(client.SessionControl{}, nil, delegationExports{state})
				guard, turn, started := state.sessionGate().ProjectMemorySyncSlot(id).StartTurn()
				if !started {
					t.Fatal("turn sync slot busy")
				}
				defer guard.Release()
				ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
				defer cancel()
				type result struct {
					body   []byte
					notice bool
					err    error
				}
				done := make(chan result, 1)
				go func() {
					if kind == "patch" {
						p, err := api.exportPatch(ctx, id)
						done <- result{p.Bytes, p.Notice != nil || !p.RecoveryNotice.IsZero(), err}
					} else {
						b, err := api.bundle(ctx, id)
						done <- result{b.Bytes, !b.RecoveryNotice.IsZero(), err}
					}
				}()
				cancelled := turn.Done()
				if phase == "resume" {
					// Checkpoint has cancelled the turn but cannot read the copy until release.
					select {
					case <-cancelled:
						cancelled = nil
						saveLive()
						guard.Release()
					case got := <-done:
						t.Fatalf("export finished before waiting for sync: %v", got.err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				select {
				case got := <-done:
					liveMust(t, got.err)
					if string(got.body) != "live-"+kind || got.notice {
						t.Errorf("want live %s without notice, got %.80q, notice=%v", kind, got.body, got.notice)
					}
				case <-cancelled:
					t.Fatal("live export cancelled turn sync")
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			})
		}
	}
}

// A cancelled export must stop during preflight or staging and release the sync slot.
func TestCancelCheckpointForExportDuringStaging(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name      string
		id        string
		feedCount int
	}{
		{name: "preflight", id: "11111111111111111111111111111111", feedCount: 1},
		{name: "staging", id: "22222222222222222222222222222222", feedCount: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			session := stoppedArchiveClone(id, core.DefaultWorkspaceID, controller.CommittedRepository(t))
			resumeSaveSession(t, &session)
			primary, ordinal := "project", uint64(0)
			manifest := checkpoint.Manifest{
				Files:               controller.MirrorGitParts(id, []string{primary}),
				RepositoriesCovered: []string{primary},
				PrimaryRepository:   &primary,
				Trigger:             "suspend",
				Git:                 core.GitCaptureCaptured{},
				GitOrdinal:          &ordinal,
			}
			layout := core.CurrentDataLayout()
			part := &manifest.Files[0]
			path := filepath.Join(layout.SessionMirrorBuildDir(id, ""), part.Storage)
			data, err := os.ReadFile(path)
			resumeMust(t, err)
			data = append(data, bytes.Repeat([]byte(" "), 128<<10)...)
			digest := sha256.Sum256(data)
			hash := core.LowerHex(digest[:])
			part.Len, part.Sha256 = uint64(len(data)), &hash
			_, err = store.PublishTestGeneration(id, 1, 0, "build", string(mustJSON(t, manifest)), true)
			resumeMust(t, err)
			state := testRuntimeStateLoadingTheStore(t)
			replace := func() {
				resumeMust(t, os.Remove(path))
				resumeMust(t, syscall.Mkfifo(path, 0600))
			}
			replace()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				source, err := state.CheckpointForExport(ctx, id)
				if stored, ok := source.(controller.ExportSourceStoredCopy); ok && stored.Checkpoint.Archive != nil {
					err = errors.Join(err, stored.Checkpoint.Archive.Close())
				}
				done <- err
			}()
			timeout := time.After(resumeTestTimeout)
			writer := func() *os.File {
				for {
					f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
					if !errors.Is(err, syscall.ENXIO) {
						resumeMust(t, err)
						// Darwin FIFOs do not support file deadlines. Once the reader
						// is present, let writes block until it drains or closes.
						resumeMust(t, syscall.SetNonblock(int(f.Fd()), false))
						return f
					}
					select {
					case err := <-done:
						t.Fatalf("export finished before opening mirror: %v", err)
					case <-timeout:
						t.Fatal("waiting for mirror reader")
					case <-time.After(time.Millisecond):
					}
				}
			}
			// Mirror verification, Git preflight, and archive staging each open
			// the file on its own descriptor.
			for range tc.feedCount {
				w := writer()
				replace()
				_, err := w.Write(data)
				resumeMust(t, err)
				resumeMust(t, w.Close())
			}
			blocked := writer()
			cancel()
			_, err = blocked.Write(data[:1])
			if err != nil && !errors.Is(err, syscall.EPIPE) {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("export returned %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				guard, free := state.sessionGate().ProjectMemorySyncSlot(id).TryExclusive()
				if free {
					guard.Release()
				}
				t.Errorf("export still blocked after cancellation, sync slot held = %t", !free)
				resumeMust(t, blocked.Close())
				select {
				case err := <-done:
					t.Logf("after closing blocked writer: %v", err)
				case <-timeout:
					t.Fatal("export did not stop after EOF")
				}
				return
			}
			resumeMust(t, blocked.Close())
			guard, free := state.sessionGate().ProjectMemorySyncSlot(id).TryExclusive()
			if !free {
				t.Fatal("export retained sync slot")
			}
			guard.Release()
			entries, err := os.ReadDir(layout.MirrorArchiveTempDir())
			if !errors.Is(err, os.ErrNotExist) {
				resumeMust(t, err)
				if len(entries) != 0 {
					t.Fatalf("export left temporary files: %v", entries)
				}
			}
		})
	}
}
