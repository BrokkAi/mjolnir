// Port of final_live_sync_real_worker_bulk_publishes_and_disconnect_releases_staging
// from mj-session-runtime/src/worker_client/tests.rs: a real worker serves
// live syncs that a session actor schedules, finalizes and replays across
// leases.

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// liveSyncRealWorkerGit runs git in cwd; the command must succeed.
func liveSyncRealWorkerGit(t *testing.T, cwd string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = cwd
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

// liveSyncRealWorkerPublished is the session's published generation and its
// manifest.
func liveSyncRealWorkerPublished(t *testing.T) (*store.SessionMirrorRecord, checkpoint.Manifest) {
	t.Helper()
	record, err := store.LoadPublishedGeneration(SessionID)
	if err != nil || record == nil {
		t.Fatalf("published generation: %v, %v", record, err)
	}
	var manifest checkpoint.Manifest
	manifestBytes, _, err := record.ReadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	return record, manifest
}

// liveSyncRealWorkerHasFile is whether a manifest holds the file at path.
func liveSyncRealWorkerHasFile(manifest checkpoint.Manifest, path string) bool {
	for _, file := range manifest.Files {
		if file.Path == path {
			return true
		}
	}
	return false
}

// liveSyncRealWorkerGitFree is whether no file of a manifest sits under git/.
func liveSyncRealWorkerGitFree(manifest checkpoint.Manifest) bool {
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Path, "git/") {
			return false
		}
	}
	return true
}

// liveSyncRealWorkerActor is one session actor of the test.
type liveSyncRealWorkerActor struct {
	commands   async.MpscSender[ActorCommand]
	returns    *async.Unbounded[ReturnedConnection]
	retirement *async.WatchSender[bool]
	views      *async.WatchCellReader[client.ManagedSessionView]
	slot       *core.ProjectMemorySyncSlot
	errors     *lastSyncError
	done       chan struct{}
}

// liveSyncRealWorkerStartActor runs the actor of target on fresh channels
// with the given repository provider installed.
func liveSyncRealWorkerStartActor(t *testing.T, target sessiontypes.RelaySessionTarget, provider SyncRepositoryProvider) *liveSyncRealWorkerActor {
	t.Helper()
	updates, _ := CoalescedUpdateChannel()
	if !updates.SyncRepositories.Set(provider) {
		t.Fatal("the repository provider was already installed")
	}
	actor := &liveSyncRealWorkerActor{
		returns: async.NewUnbounded[ReturnedConnection](),
		slot:    updates.SessionGate.ProjectMemorySyncSlot(SessionID),
		done:    make(chan struct{}),
	}
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	actor.commands = commandsTx
	retirementTx, retirementRx := async.NewWatch(false)
	actor.retirement = retirementTx
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	actor.views = viewRx
	_, recovery := async.NewWatch[*sessiontypes.WorkerRecoveryPlan](nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	queue := NewActorCommandQueue(commandsRx, target.SessionID)
	runtimeActor := newSessionActor(ctx, target, queue, actor.returns, retirementRx, viewTx, updates, recovery)
	actor.errors = runtimeActor.liveLastError
	go func() {
		defer close(actor.done)
		defer queue.Close()
		defer updates.Release()
		runtimeActor.run()
	}()
	return actor
}

// retire asks the actor to stop and waits for it.
func (a *liveSyncRealWorkerActor) retire(t *testing.T) {
	t.Helper()
	if err := a.retirement.Send(true); err != nil {
		t.Fatal(err)
	}
	<-a.done
}

// finalLiveSync queues a final live sync on the actor.
func (a *liveSyncRealWorkerActor) finalLiveSync(t *testing.T, trigger string, historyOnly bool, repositories *[]core.SyncRepository) *async.OneshotReceiver[async.Result[FinalSyncReceipt]] {
	t.Helper()
	reply, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	err := a.commands.Send(context.Background(), ActorCommandFinalLiveSync{
		Trigger: trigger, HistoryOnly: historyOnly, Repositories: repositories, Reply: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// sync asks the actor to sync and returns its answer.
func (a *liveSyncRealWorkerActor) sync(t *testing.T) error {
	t.Helper()
	reply, response := async.NewOneshot[error]()
	if err := a.commands.Send(context.Background(), ActorCommandSync{Reply: reply}); err != nil {
		t.Fatal(err)
	}
	answer, err := response.Recv(context.Background())
	if err != nil {
		t.Fatalf("the actor dropped the sync request: %v", err)
	}
	return answer
}

// lease takes a normal lease on the actor's connection.
func (a *liveSyncRealWorkerActor) lease(t *testing.T) *ManagedSessionLease {
	t.Helper()
	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	err := a.commands.Send(context.Background(), ActorCommandLease{
		Admission: store.RelayAdmission(SessionID),
		Returns:   a.returns,
		Mode:      LeaseModeNormal{},
		Reply:     reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, err := response.Recv(context.Background())
	if err != nil || leased.Err != nil {
		t.Fatalf("the lease: %v, %v", err, leased.Err)
	}
	return leased.Value
}

// receipt waits up to ten seconds for a final sync's receipt.
func liveSyncRealWorkerReceipt(t *testing.T, response *async.OneshotReceiver[async.Result[FinalSyncReceipt]]) FinalSyncReceipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := response.Recv(ctx)
	if err != nil {
		t.Fatalf("the final sync was never answered: %v", err)
	}
	if result.Err != nil {
		t.Fatalf("the final sync failed: %v", result.Err)
	}
	return result.Value
}

// liveSyncRealWorkerWaitForGeneration polls until a generation newer than
// after is published and returns its manifest.
func liveSyncRealWorkerWaitForGeneration(t *testing.T, after int64) checkpoint.Manifest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		// The previous build may disappear as soon as the attach publishes.
		record, err := store.LoadMirrorPublication(SessionID)
		if err != nil || record == nil {
			t.Fatalf("published generation: %v, %v", record, err)
		}
		if record.Generation > after {
			_, manifest := liveSyncRealWorkerPublished(t)
			return manifest
		}
		if time.Now().After(deadline) {
			t.Fatalf("no generation after %d was published", after)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Hard-won: 8dd7f6384: omitting an empty stack let restore seed a cleared notification.
func TestFinalLiveSyncRealWorkerBulkPublishesAndDisconnectReleasesStaging(t *testing.T) {
	const child = "MJ_TEST_LIVE_SYNC_REAL_WORKER"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestFinalLiveSyncRealWorkerBulkPublishesAndDisconnectReleasesStaging", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "live-sync-real-worker",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	temp := writableTempDir(t)
	root := filepath.Join(temp, "worker")
	repo := filepath.Join(temp, "repo")
	origin := filepath.Join(temp, "origin.git")
	for _, directory := range []string{root, repo} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	liveSyncRealWorkerGit(t, temp, "init", "--bare", origin)
	liveSyncRealWorkerGit(t, repo, "init", "-b", "main")
	liveSyncRealWorkerGit(t, repo, "config", "user.email", "test@example.org")
	liveSyncRealWorkerGit(t, repo, "config", "user.name", "Test")
	liveSyncRealWorkerGit(t, repo, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte(strings.Repeat("x", 128*1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	liveSyncRealWorkerGit(t, repo, "add", "file")
	liveSyncRealWorkerGit(t, repo, "commit", "-m", "initial")
	liveSyncRealWorkerGit(t, repo, "push", "origin", "main")
	secondRepo := filepath.Join(temp, "second-repo")
	liveSyncRealWorkerGit(t, temp, "clone", "--branch", "main", origin, secondRepo)
	if err := os.WriteFile(filepath.Join(secondRepo, "file"), []byte("second tracked edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Keep the delta incompressible so this exercises more than one pipe buffer.
	random := uint32(0x1234_5678)
	bytes := make([]byte, 128*1024)
	for index := range bytes {
		random ^= random << 13
		random ^= random >> 17
		random ^= random << 5
		bytes[index] = byte(random)
	}
	if err := os.WriteFile(filepath.Join(repo, "file"), bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	nativeDir := filepath.Join(temp, "sessions/2026/08/10")
	if err := os.MkdirAll(nativeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nativeDir, "rollout-native.jsonl"),
		[]byte("{\"type\":\"session_meta\",\"payload\":{\"session_id\":\"native-session\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	durable, err := worker.DurableRelayOpen(root, SessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session"}); err != nil {
		t.Fatal(err)
	}
	waiting := core.MailboxEvent{
		Key:         "waiting-message",
		Source:      "parent",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyPlainText{Text: "read this with your next prompt"},
	}
	admitted := durable.Handle(core.RelayRequestEnvelope{
		RequestID:       "deliver-waiting-request",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestSubmitPeerMailbox{CommandID: "deliver-waiting", Event: waiting},
	})
	if _, ok := admitted.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("the peer mailbox event was not admitted: %+v", admitted)
	}
	if _, err := durable.RecordObservation(core.RelayObservationClosed{}); err != nil {
		t.Fatal(err)
	}
	// Dropped, so the real worker can open the journal.
	durable.Shutdown()
	launchJSON, err := core.SerdeJSON(map[string]any{
		"session_id": SessionID, "harness": "codex", "harness_home": temp,
		"bridge_command": "/usr/bin/false", "bridge_args": []any{}, "environment": map[string]any{},
		"cwd": repo, "execution_policy": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launch.json"), launchJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(launchJSON, &config); err != nil {
		t.Fatal(err)
	}
	daemonCtx, stopDaemon := context.WithCancel(ctx)
	daemon := make(chan error, 1)
	go func() { daemon <- worker.RunDaemon(daemonCtx, root, config) }()
	daemonExited := false
	defer func() {
		stopDaemon()
		if !daemonExited {
			if err := <-daemon; err != nil {
				t.Errorf("real worker: %v", err)
			}
		}
	}()
	accepting := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "control.sock")); err == nil {
			break
		}
		select {
		case result := <-daemon:
			daemonExited = true
			t.Fatalf("real worker exited before accepting: %v", result)
		default:
		}
		if time.Now().After(accepting) {
			t.Fatal("the real worker never accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := core.NewCommandSpec(executable, []string{"-test.run=^TestLiveSyncProxyHelper$"})
	spec.Env["MJ_TEST_LIVE_SYNC_PROXY"] = filepath.Join(root, "control.sock")
	target := sessiontypes.RelaySessionTarget{SessionID: SessionID, Spec: spec}
	slot := &core.ProjectMemorySyncSlot{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	setPublishHook(&livePublishHook{started: started, release: release})
	repositories := []core.SyncRepository{
		{ID: "primary", Checkout: repo, Primary: true},
		{ID: "second", Checkout: secondRepo},
	}
	lastError := &lastSyncError{}
	scheduled := make(chan *core.JoinHandle[struct{}], 1)
	actorCtx, abortActor := context.WithCancel(ctx)
	actorDone := make(chan struct{})
	go func() {
		defer close(actorDone)
		var task syncTask
		pending := "test"
		pendingPointer := &pending
		protocol := core.RelayLiveSyncProtocol
		scheduleLiveSync(liveSyncWorker{target: &target, protocol: &protocol}, slot, &task, &pendingPointer,
			func(ctx context.Context, target sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string) error {
				defer guard.Release()
				_, err := RunLiveSync(ctx, &target, guard, trigger, SyncInputs{Repositories: repositories})
				lastError.report(target.SessionID, err, true)
				return err
			})
		// Aborting the actor drops its cancellation guard.
		defer task.cancel()
		scheduled <- task.task
		<-actorCtx.Done()
	}()
	task := <-scheduled
	select {
	case <-task.Done():
		// If sync fails before reaching the hook, remove it so the next
		// publish does not wait for a test that is no longer there.
		setPublishHook(nil)
		lastError.mu.Lock()
		defer lastError.mu.Unlock()
		t.Fatalf("live sync ended before publication; sync error: %v", lastError.value)
	case <-started:
	}
	abortActor()
	<-actorDone
	if _, _, ok := slot.StartTurn(); ok {
		t.Fatal("the slot was free while the sync waited to publish")
	}
	type checkpointed struct {
		guard *core.ProjectMemorySyncGuard
		err   error
	}
	waiter := make(chan checkpointed, 1)
	go func() {
		guard, err := slot.Checkpoint(ctx)
		waiter <- checkpointed{guard, err}
	}()
	// Rust yields once to the scheduler; a checkpoint that took the slot
	// would answer within these milliseconds.
	select {
	case <-waiter:
		t.Fatal("the checkpoint took the slot before the sync released it")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if _, err := task.Join(ctx); err != nil {
		t.Fatal(err)
	}
	held := <-waiter
	if held.err != nil {
		t.Fatal(held.err)
	}
	guard := held.guard
	_, manifest := liveSyncRealWorkerPublished(t)
	mirror := core.CurrentDataLayout().SessionMirrorBuildDir(SessionID, "")
	live := false
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Storage, "live") {
			live = true
		}
	}
	if !live {
		t.Fatal("no file of the published generation is live")
	}
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Storage, "live") {
			info, err := os.Stat(filepath.Join(mirror, file.Storage))
			if err != nil {
				t.Fatal(err)
			}
			if uint64(info.Size()) != file.Len {
				t.Fatalf("%s: %d bytes on disk, %d in the manifest", file.Path, info.Size(), file.Len)
			}
		}
	}
	var fieldsFile *checkpoint.ManifestFile
	for index := range manifest.Files {
		if manifest.Files[index].Path == "fields.json" {
			fieldsFile = &manifest.Files[index]
		}
	}
	if fieldsFile == nil {
		t.Fatal("the published generation has no fields.json")
	}
	opened, err := checkpoint.OpenPublishedFile(mirror, fieldsFile)
	if err != nil {
		t.Fatal(err)
	}
	var fields core.SyncWorkerFields
	err = json.NewDecoder(opened).Decode(&fields)
	opened.Close()
	if err != nil {
		t.Fatal(err)
	}
	if fields.NotificationStack == nil {
		t.Fatal("the empty stack must be explicit")
	}
	if len(fields.NotificationStack.Entries) != 0 {
		t.Fatalf("the notification stack has entries: %v", fields.NotificationStack.Entries)
	}
	if !core.ValueEqual(fields.Mailbox.Mailbox.PendingEvents, []core.MailboxEvent{waiting}) {
		t.Fatalf("pending mailbox events %+v, want %+v", fields.Mailbox.Mailbox.PendingEvents, waiting)
	}
	if !core.ValueEqual(manifest.RepositoriesCovered, []string{"primary", "second"}) {
		t.Fatalf("repositories covered %v", manifest.RepositoriesCovered)
	}
	for _, id := range []string{"primary", "second"} {
		for _, name := range []string{"metadata.json", "checkout.json", "pack"} {
			if !liveSyncRealWorkerHasFile(manifest, "git/"+id+"/"+name) {
				t.Fatalf("the manifest has no git/%s/%s", id, name)
			}
		}
	}
	if !liveSyncRealWorkerHasFile(manifest, "git/primary/metadata.json") {
		t.Fatal("the manifest has no git/primary/metadata.json")
	}
	largePack := false
	for _, file := range manifest.Files {
		if file.Path == "git/primary/pack" && file.Len > 64*1024 {
			largePack = true
		}
	}
	if !largePack {
		t.Fatal("the primary pack is not larger than 64 KiB")
	}
	// A final capture has a separate seal. A failed secondary can inherit
	// both Git parts, but must not count as a fresh workspace.
	archive := &core.CheckpointMetadata{ArchivePath: filepath.Join(temp, "old.hel.zip"), Sha256: strings.Repeat("a", 64), CreatedAt: "2000-01-01T00:00:00Z"}
	session.Checkpoint = archive
	if err := store.SaveCheckpointedSession(&session); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"final", "inherited", "history", "complete"} {
		inputs := SyncInputs{
			Repositories: append([]core.SyncRepository{}, repositories...),
			Supersedes:   func(*checkpoint.Manifest) *core.CheckpointMetadata { return archive },
		}
		if mode == "inherited" {
			inputs.Repositories[1].Checkout = filepath.Join(temp, "absent")
		}
		if mode == "history" {
			inputs.Repositories = nil
		}
		pub, err := runLiveSyncInner(ctx, &target, guard, mode, inputs, mode == "history", mode == "final" || mode == "history", nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "inherited" {
			_, inherited := liveSyncRealWorkerPublished(t)
			if !liveSyncRealWorkerHasFile(inherited, "git/second/checkout.json") {
				t.Fatal("expected to inherit the secondary capture")
			}
		}
		saved, err := store.ReadDurableSessionRecord(SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if (saved.Checkpoint == nil) != (mode == "complete") || saved.LatestRecoveryCopyAtMs() == nil || *saved.LatestRecoveryCopyAtMs() != pub.PublishedAtMs {
			t.Errorf("%s publication: unexpected recovery copy, archive=%v", mode, saved.Checkpoint)
		}
	}
	// An unreadable inventory cannot serve as a delta base. A live worker
	// can still send every byte for a new generation, including Git.
	for _, final := range []bool{false, true} {
		prior, _ := liveSyncRealWorkerPublished(t)
		path := filepath.Join(mirror, prior.BuildDir, "manifest.json")
		if final {
			err = os.Remove(path)
		} else {
			err = os.WriteFile(path, []byte("{}"), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runLiveSyncInner(ctx, &target, guard, "rebuild", SyncInputs{Repositories: repositories}, false, final, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		rebuilt, full := liveSyncRealWorkerPublished(t)
		if rebuilt.Generation != prior.Generation+1 || !liveSyncRealWorkerHasFile(full, "git/primary/pack") {
			t.Fatalf("incomplete rebuild after %d", prior.Generation)
		}
		if err := checkpoint.ValidatePublishedFiles(mirror, &full); err != nil {
			t.Fatal(err)
		}
	}
	// Suspend found the checkout missing and chose the published Git. A
	// checkout that is back by now must not replace that capture.
	_, chosen := liveSyncRealWorkerPublished(t)
	if _, err := runLiveSyncInner(ctx, &target, guard, "missing", SyncInputs{Repositories: repositories, prior: &PriorGit{}}, false, true, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, kept := liveSyncRealWorkerPublished(t); !core.ValueEqual(kept.GitCaptureTimes, chosen.GitCaptureTimes) || !liveSyncRealWorkerHasFile(kept, "git/primary/pack") {
		t.Fatalf("captured the returned checkout: %v, want %v", kept.GitCaptureTimes, chosen.GitCaptureTimes)
	}
	// A sync preempted while it copies to S3 has published, but is still owed.
	unpreempted, _ := liveSyncRealWorkerPublished(t)
	turn, preempt := context.WithCancel(ctx)
	defer preempt()
	_, err = runOrdinaryLiveSync(turn, &target, guard, "preempted", SyncInputs{Repositories: repositories}, nil,
		func(ctx context.Context, _ string, _ *RelayClient) error {
			preempt()
			return ctx.Err()
		})
	if after, _ := liveSyncRealWorkerPublished(t); !isSyncCancelled(err) || after.Generation != unpreempted.Generation+1 {
		t.Fatalf("a sync preempted after generation %d published %d and returned %v", unpreempted.Generation, after.Generation, err)
	}
	// An empty repository list publishes only native state.
	if _, err := RunLiveSync(ctx, &target, guard, "unresolved", SyncInputs{Repositories: []core.SyncRepository{}}); err != nil {
		t.Fatal(err)
	}
	_, next := liveSyncRealWorkerPublished(t)
	if len(next.RepositoriesCovered) != 0 {
		t.Fatalf("repositories covered %v", next.RepositoriesCovered)
	}
	if len(next.GitOrdinals) != 0 {
		t.Fatalf("git ordinals %v", next.GitOrdinals)
	}
	if !liveSyncRealWorkerGitFree(next) {
		t.Fatal("an empty repository list published Git files")
	}
	// Half-close a real socket and wait for the worker to close its end. The
	// worker closes it after dropping the prepared sync and releasing its permit.
	stream, err := core.ConnectLocalStream(filepath.Join(root, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	reader := bufio.NewReader(stream)
	prepare, err := core.SerdeJSON(core.RelayRequestEnvelope{
		RequestID:       "prepare-before-disconnect",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestPrepareSync{
			Known:        []core.KnownFile{},
			Repositories: []core.SyncRepository{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(append(prepare, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatal(err)
	}
	prepared, ok := response.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("prepare response: %+v", response.Body)
	}
	syncPrepared, ok := prepared.Payload.(core.RelayResponsePayloadSyncPrepared)
	if !ok {
		t.Fatalf("prepare response: %+v", response.Body)
	}
	disconnecting, err := core.SerdeJSON(core.RelayRequestEnvelope{
		RequestID:       "disconnecting-read",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestReadSyncRange{
			PrepareID: syncPrepared.PrepareID,
			File:      "fields.json",
			Offset:    0,
			Len:       1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(append(disconnecting, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := stream.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
	reconnected, err := ConnectRelayClient(ctx, &spec, SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	again, err := reconnected.Call(ctx, core.RelayRequestPrepareSync{
		Known:        []core.KnownFile{},
		Repositories: []core.SyncRepository{},
	})
	if err != nil {
		t.Fatal(err)
	}
	againPrepared, ok := again.(core.RelayResponsePayloadSyncPrepared)
	if !ok {
		t.Fatalf("prepare after disconnect response: %#v", again)
	}
	released, err := reconnected.Call(ctx, core.RelayRequestReleaseSync{PrepareID: againPrepared.PrepareID})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := released.(core.RelayResponsePayloadSyncReleased); !ok {
		t.Fatalf("release response: %#v", released)
	}
	func() {
		// A failed projection rendezvous must leave the published generation alone.
		beforeRecord, _ := liveSyncRealWorkerPublished(t)
		before := beforeRecord.Generation
		projection := async.NewUnbounded[ProjectionRequest]()
		type ended struct {
			publication SyncPublication
			err         error
		}
		finalRun := make(chan ended, 1)
		go func() {
			publication, err := runFinalLiveSync(ctx, &target, guard, "projection-test",
				SyncInputs{Repositories: []core.SyncRepository{}}, false, projection)
			finalRun <- ended{publication, err}
		}()
		receiveCtx, cancelReceive := context.WithTimeout(ctx, 30*time.Second)
		defer cancelReceive()
		var request ProjectionRequest
		select {
		case result := <-finalRun:
			t.Fatalf("published before projection rendezvous: %+v, %v", result.publication, result.err)
		case <-projection.Ready():
			var received bool
			request, received, _ = projection.TryRecv()
			if !received {
				t.Fatal("the projection request vanished")
			}
		case <-receiveCtx.Done():
			t.Fatal("the final sync never asked for the projection")
		}
		if request.Ordinal == 0 {
			t.Fatal("the projection request carries no ordinal")
		}
		if during, _ := liveSyncRealWorkerPublished(t); during.Generation != before {
			t.Fatalf("generation %d during the rendezvous, want %d", during.Generation, before)
		}
		request.Reply.Send(errors.New("projection cannot reach required ordinal"))
		result := <-finalRun
		if result.err == nil || !strings.Contains(result.err.Error(), "projection cannot reach required ordinal") {
			t.Fatalf("the final sync ended with %v", result.err)
		}
		if after, _ := liveSyncRealWorkerPublished(t); after.Generation != before {
			t.Fatalf("generation %d after the failure, want %d", after.Generation, before)
		}
	}()
	guard.Release()

	// Hold the actor's sync slot until its final request has been processed.
	actor := liveSyncRealWorkerStartActor(t, target, func(_ string, repositories *[]core.SyncRepository) (SyncInputs, error) {
		if repositories == nil {
			return SyncInputsFromRepositories([]core.SyncRepository{}), nil
		}
		return SyncInputsFromRepositories(*repositories), nil
	})
	hold, err := actor.slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	connectedBy := time.Now().Add(10 * time.Second)
	for !actor.views.Borrow().Connected {
		waiting, cancelWait := context.WithDeadline(ctx, connectedBy)
		err := actor.views.Changed(waiting)
		cancelWait()
		if err != nil {
			t.Fatalf("the actor never connected: %v", err)
		}
	}
	started = make(chan struct{}, 1)
	release = make(chan struct{})
	setPublishHook(&livePublishHook{started: started, release: release})
	response1 := actor.finalLiveSync(t, "final-test", false, nil)
	if err := actor.sync(t); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	<-started
	current, _ := liveSyncRealWorkerPublished(t)
	_, digest, err := current.ReadManifest()
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := store.PublishGeneration(SessionID, current.Generation+1, current.CaptureOrdinal,
		current.BuildDir, digest, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, published := outcome.(store.PublishOutcomePublished); !published {
		t.Fatalf("the competing publication was %#v", outcome)
	}
	close(release)
	staleCtx, cancelStale := context.WithTimeout(ctx, 10*time.Second)
	stale, err := response1.Recv(staleCtx)
	cancelStale()
	if err != nil {
		t.Fatal(err)
	}
	if stale.Err == nil || !strings.Contains(stale.Err.Error(), "publication was stale") {
		t.Fatalf("the stale final sync ended with %v", stale.Err)
	}
	actor.retire(t)

	// A request arriving during the initial periodic sync needs a later run.
	started = make(chan struct{}, 1)
	release = make(chan struct{})
	setPublishHook(&livePublishHook{started: started, release: release})
	beforeRecord, _ := liveSyncRealWorkerPublished(t)
	before := beforeRecord.Generation
	actor = liveSyncRealWorkerStartActor(t, target, func(_ string, selected *[]core.SyncRepository) (SyncInputs, error) {
		if selected != nil {
			return SyncInputsFromRepositories(*selected), nil
		}
		return SyncInputsFromRepositories([]core.SyncRepository{{ID: "primary", Checkout: repo, Primary: true}}), nil
	})
	<-started
	response2 := actor.finalLiveSync(t, "after-periodic", false, nil)
	if err := actor.sync(t); err != nil {
		t.Fatal(err)
	}
	close(release)
	receipt := liveSyncRealWorkerReceipt(t, response2)
	if receipt.Generation <= before+1 {
		t.Fatalf("final receipt %d must follow the in-flight publication after %d", receipt.Generation, before)
	}
	currentRecord, currentManifest := liveSyncRealWorkerPublished(t)
	if currentRecord.Generation != receipt.Generation {
		t.Fatalf("published generation %d, receipt %d", currentRecord.Generation, receipt.Generation)
	}
	if currentManifest.Trigger != "after-periodic" {
		t.Fatalf("trigger %q, want after-periodic", currentManifest.Trigger)
	}
	if _, _, ok := actor.slot.StartTurn(); ok {
		t.Fatal("the receipt did not hold the sync slot")
	}
	receipt.SyncExclusion.Release()

	// Return a freshly attached connection after a final request was queued.
	// Its ordinary attach trigger must not displace the final trigger.
	hold, err = actor.slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease := actor.lease(t)
	response3 := actor.finalLiveSync(t, "survives-attach", false, nil)
	if err := actor.sync(t); err == nil {
		t.Fatal("a sync while leased was accepted")
	}
	replacement, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	lease.ReplaceConnection(replacement)
	lease.Release()
	if err := actor.sync(t); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	receipt = liveSyncRealWorkerReceipt(t, response3)
	record, manifest := liveSyncRealWorkerPublished(t)
	if record.Generation != receipt.Generation {
		t.Fatalf("published generation %d, receipt %d", record.Generation, receipt.Generation)
	}
	if manifest.Trigger != "survives-attach" {
		t.Fatalf("trigger %q, want survives-attach", manifest.Trigger)
	}
	generation := receipt.Generation
	workerFieldsOrdinal := receipt.WorkerFieldsOrdinal
	if _, _, ok := actor.slot.StartTurn(); ok {
		t.Fatal("the receipt did not hold the sync slot")
	}
	receipt.SyncExclusion.Release()
	attached := liveSyncRealWorkerWaitForGeneration(t, generation)
	if attached.Trigger != "attach" {
		t.Fatalf("trigger %q, want attach", attached.Trigger)
	}
	if !liveSyncRealWorkerHasFile(attached, "git/primary/pack") {
		t.Fatal("the attach sync carried no Git pack")
	}
	projection, _, err := store.LoadMaterializedActorProjection(SessionID)
	if err != nil || projection == nil {
		t.Fatalf("the actor projection: %v, %v", projection, err)
	}
	if projection.AppliedEventOrdinal < workerFieldsOrdinal {
		t.Fatalf("projection ordinal %d is behind the worker fields at %d", projection.AppliedEventOrdinal, workerFieldsOrdinal)
	}

	// Distinct selections queued before either run must each get a later generation.
	hold, err = actor.slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	firstResponse := actor.finalLiveSync(t, "provider-selection", false, nil)
	empty := []core.SyncRepository{}
	secondResponse := actor.finalLiveSync(t, "empty-selection", false, &empty)
	if err := actor.sync(t); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	first := liveSyncRealWorkerReceipt(t, firstResponse)
	firstGeneration := first.Generation
	if _, _, ok := actor.slot.StartTurn(); ok {
		t.Fatal("the receipt did not hold the sync slot")
	}
	actor.errors.report(SessionID, errors.New("test failure retained across partial sync"), true)
	first.SyncExclusion.Release()
	second := liveSyncRealWorkerReceipt(t, secondResponse)
	if second.Generation <= firstGeneration {
		t.Fatalf("second generation %d, first %d", second.Generation, firstGeneration)
	}
	_, currentManifest = liveSyncRealWorkerPublished(t)
	if currentManifest.Trigger != "empty-selection" {
		t.Fatalf("trigger %q, want empty-selection", currentManifest.Trigger)
	}
	actor.errors.mu.Lock()
	retained := actor.errors.value != nil
	actor.errors.mu.Unlock()
	if !retained {
		t.Fatal("selected-repository sync cleared warning history")
	}
	// A history-only final generation followed by a retained worker reattach
	// must be replaced by the ordinary attach sync with Git included.
	historyResponse := actor.finalLiveSync(t, "history-only", true, &empty)
	if err := actor.sync(t); err != nil {
		t.Fatal(err)
	}
	second.SyncExclusion.Release()
	history := liveSyncRealWorkerReceipt(t, historyResponse)
	_, native := liveSyncRealWorkerPublished(t)
	if !native.HistoryOnly {
		t.Fatal("the history-only generation is not marked history only")
	}
	if !liveSyncRealWorkerGitFree(native) {
		t.Fatal("the history-only generation carries Git files")
	}
	actor.errors.mu.Lock()
	retained = actor.errors.value != nil
	actor.errors.mu.Unlock()
	if !retained {
		t.Fatal("history-only sync cleared warning history")
	}
	historyGeneration := history.Generation
	history.SyncExclusion.Release()
	hold, err = actor.slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease = actor.lease(t)
	replacement, err = ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	lease.ReplaceConnection(replacement)
	lease.Release()
	hold.Release()
	reattached := liveSyncRealWorkerWaitForGeneration(t, historyGeneration)
	if reattached.Trigger != "attach" {
		t.Fatalf("trigger %q, want attach", reattached.Trigger)
	}
	if reattached.HistoryOnly {
		t.Fatal("the attach sync is history only")
	}
	if !liveSyncRealWorkerHasFile(reattached, "git/primary/pack") {
		t.Fatal("the attach sync carried no Git pack")
	}
	actor.retire(t)
}

// TestLiveSyncProxyHelper bridges the client subprocess to the worker's local stream.
func TestLiveSyncProxyHelper(t *testing.T) {
	path := os.Getenv("MJ_TEST_LIVE_SYNC_PROXY")
	if path == "" {
		return
	}
	stream, err := core.ConnectLocalStream(path)
	if err != nil {
		os.Exit(1)
	}
	go func() { _, _ = io.Copy(stream, os.Stdin); _ = stream.(interface{ CloseWrite() error }).CloseWrite() }()
	_, err = io.Copy(os.Stdout, stream)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
