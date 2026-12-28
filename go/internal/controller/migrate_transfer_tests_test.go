// Port of mj-controller/src/migrate/transfer/tests.rs.

//go:build unix

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// transferExists is `Path::exists`: the path resolves.
func transferExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func transferMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	requireNoError(t, err)
	return info.Mode().Perm()
}

func transferRead(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	requireNoError(t, err)
	return contents
}

func transferRequireBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	if got := transferRead(t, path); !bytes.Equal(got, want) {
		t.Fatalf("%s holds %d bytes that differ from the expected %d bytes (%q)", path, len(got), len(want), truncateForMessage(got))
	}
}

func truncateForMessage(contents []byte) []byte {
	if len(contents) > 64 {
		return contents[:64]
	}
	return contents
}

func transferRequireFence(t *testing.T, path string, want *store.StoreFenceRecord) {
	t.Helper()
	got, err := store.ReadStoreFenceFile(path)
	requireNoError(t, err)
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil || *got != *want:
		t.Fatalf("fence of %s = %+v, want %+v", path, got, want)
	}
}

func transferRequireEntries(t *testing.T, got []string, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func transferRequireContains(t *testing.T, text string, fragment string) {
	t.Helper()
	if !strings.Contains(text, fragment) {
		t.Fatalf("%q does not contain %q", text, fragment)
	}
}

func TestMigrationResumesOverSmallPipesAndPublishesOneActivation(t *testing.T) {
	ctx := context.Background()
	world := newTransferWorld(t)
	aDb := core.DataLayoutAt(world.aData).Database()
	// Phase 1 only, then the sender goes away: an interrupted pre-sync.
	first := newTransferPipe()
	receiver := spawnTransferReceiver(world.receiver(nil), first.receiver)
	sender := NewSender(world.plan(t), first.sender, first.writer())
	phase1, err := sender.Phase1(ctx)
	requireNoError(t, err)
	dropPins(phase1.pins)
	requireNoError(t, first.sender.Close())
	requireNoError(t, <-receiver)
	firstBytes := first.bytes.Load()
	if firstBytes <= 15*1024*1024 {
		t.Fatalf("first run sent %d bytes", firstBytes)
	}
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	// An idle source copies to an identical base.
	transferRequireBytes(t, filepath.Join(stage, "raw/data/mj.sqlite3"), transferRead(t, aDb))

	// The source moves on: a little database change, a changed file, a removed
	// file and a new one.
	scratch, err := store.OpenConnection(aDb)
	requireNoError(t, err)
	transferInsertRows(t, scratch, 3000, 20)
	transferDropDatabase(t, scratch)
	transferWrite(t, filepath.Join(world.aData, "tool-details/a/keep.txt"), []byte("keep, changed"))
	requireNoError(t, os.Remove(filepath.Join(world.aData, "tool-details/a/b.bin")))
	transferWrite(t, filepath.Join(world.aData, "tool-details/new.txt"), []byte("new"))

	second := newTransferPipe()
	receiver = spawnTransferReceiver(world.receiver(nil), second.receiver)
	hooks := newTransferHooks(t, world, world.fence("t1"))
	sender = NewSender(world.plan(t), second.sender, second.writer())
	phase1, err = sender.Phase1(ctx)
	requireNoError(t, err)
	resumed := second.bytes.Load()
	if resumed*2 >= firstBytes {
		t.Fatalf("resuming sent %d bytes against %d for the first run", resumed, firstBytes)
	}
	outcome, err := sender.Phase2(ctx, phase1, hooks)
	requireNoError(t, err)
	requireNoError(t, second.sender.Close())
	requireNoError(t, <-receiver)
	if outcome.DaemonStarted {
		t.Fatal("the destination daemon was started")
	}
	transferRequireEntries(t, hooks.log, []string{"stop", "recheck", "fence", "build", "activated"})

	// B: the activated store, rewritten, unfenced and writable.
	bDb := core.DataLayoutAt(world.bData).Database()
	transferRequireFence(t, bDb, nil)
	one := transferSession()
	one.ID = "two"
	requireNoError(t, store.SaveSessionTo(bDb, &one))
	b, err := store.OpenConnection(bDb)
	requireNoError(t, err)
	var kind string
	requireNoError(t, b.QueryRow("SELECT kind FROM session_targets WHERE session_id='one'").Scan(&kind))
	if kind != "ssh-host-bare" {
		t.Fatalf("kind = %q, want ssh-host-bare", kind)
	}
	transferDropDatabase(t, b)
	if rows := transferCountRows(t, bDb); rows != 3020 {
		t.Fatalf("the WAL-only rows did not arrive: %d rows, want 3020", rows)
	}
	want := world.fence("t1")
	// The source stays fenced.
	transferRequireFence(t, aDb, &want)
	if transferExists(stage) {
		t.Fatal("staging is not removed after activation")
	}
	data := func(name string) string { return filepath.Join(world.bData, name) }
	transferRequireBytes(t, data("instance-identity"), []byte("identity-a\n"))
	transferRequireBytes(t, data("sessions/one/attachments/big.bin"), transferBig(1, 3*1024*1024+123))
	if info, err := os.Stat(data("sessions/empty-dir")); err != nil || !info.IsDir() {
		t.Fatalf("sessions/empty-dir is not a directory: %v", err)
	}
	if !transferExists(data("sessions/one/attachments.deleted")) {
		t.Fatal("attachments.deleted was not transferred")
	}
	if transferExists(data("sessions/one/attachments.lock")) {
		t.Fatal("attachments.lock was transferred")
	}
	if transferExists(data("workers")) || transferExists(data("daemon.log")) {
		t.Fatal("workers or daemon.log was transferred")
	}
	transferRequireBytes(t, data("unknown-user-file"), []byte("mine"))
	transferRequireBytes(t, data("tool-details/a/keep.txt"), []byte("keep, changed"))
	if transferExists(data("tool-details/a/b.bin")) {
		t.Fatal("a file removed on A is not removed")
	}
	transferRequireBytes(t, data("tool-details/new.txt"), []byte("new"))

	// Config: rewritten, with the credential link sent as a private regular file.
	if _, err := core.ConfigLoadFrom(filepath.Join(world.bConfig, "config.toml")); err != nil {
		t.Fatal(err)
	}
	transferRequireBytes(t, filepath.Join(world.bConfig, "ec2/x/key"), []byte("ec2 key"))
	if transferExists(filepath.Join(world.bConfig, "ec2", core.Ec2OwnerFile)) || transferExists(filepath.Join(world.bConfig, "ec2", core.Ec2OwnerLockFile)) {
		t.Fatal("EC2 owner metadata was transferred")
	}
	t.Setenv("MJ_DATA_DIR", world.bData)
	requireNoError(t, CheckEc2RecordsOwner(filepath.Join(world.bConfig, "ec2")))
	linked := filepath.Join(world.bConfig, "keys/linked")
	linkedInfo, err := os.Lstat(linked)
	requireNoError(t, err)
	if !linkedInfo.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file", linked)
	}
	if mode := transferMode(t, linked); mode != 0o600 {
		t.Fatalf("%s has mode %o, want 600", linked, mode)
	}
	transferRequireBytes(t, linked, []byte("credential"))

	// Home: links stay links, a private link becomes a regular 0600 file, and
	// the live SQLite database arrives as a whole snapshot without WAL files.
	profile := filepath.Join(world.bHome, ".codex-personal")
	transferRequireBytes(t, filepath.Join(profile, "auth.json"), []byte(`{"a":1}`))
	target, err := os.Readlink(filepath.Join(profile, "dangling"))
	requireNoError(t, err)
	if target != "/nonexistent/absolute" {
		t.Fatalf("dangling points at %q", target)
	}
	// A private credential inside a copied profile home is 0600 there.
	sshKey := filepath.Join(profile, "ssh_key")
	transferRequireBytes(t, sshKey, []byte("ssh key"))
	if mode := transferMode(t, sshKey); mode != 0o600 {
		t.Fatalf("%s has mode %o, want 600", sshKey, mode)
	}
	// A profile home that is a link arrives as a real directory.
	linkedProfile := filepath.Join(world.bHome, ".codex-linked")
	linkedProfileInfo, err := os.Lstat(linkedProfile)
	requireNoError(t, err)
	if !linkedProfileInfo.IsDir() {
		t.Fatalf("%s is not a real directory", linkedProfile)
	}
	transferRequireBytes(t, filepath.Join(linkedProfile, "auth.json"), []byte(`{"linked":1}`))
	transferRequireBytes(t, filepath.Join(linkedProfile, "history.jsonl"), []byte("history"))
	token := filepath.Join(world.bHome, ".secrets/token")
	tokenInfo, err := os.Lstat(token)
	requireNoError(t, err)
	if !tokenInfo.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file", token)
	}
	if mode := transferMode(t, token); mode != 0o600 {
		t.Fatalf("%s has mode %o, want 600", token, mode)
	}
	transferRequireBytes(t, token, []byte("private token"))
	if rows := transferCountRows(t, filepath.Join(profile, "opencode.db")); rows != 300 {
		t.Fatalf("opencode.db has %d rows, want 300", rows)
	}
	if transferExists(filepath.Join(profile, "opencode.db-wal")) || transferExists(filepath.Join(profile, "opencode.db-shm")) {
		t.Fatal("opencode.db arrived with WAL files")
	}

	// SessionWiki: one file, WAL folded in.
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the session history index has %d rows, want 600", rows)
	}
	if transferExists(world.bWiki + "-wal") {
		t.Fatal("index.db-wal arrived")
	}
	if transferExists(world.bWiki + "-shm") {
		t.Fatal("index.db-shm arrived")
	}
}

// transferRequest is a request and its payload, as `exchange` sends them.
type transferRequest struct {
	request Request
	payload []byte
}

// transferExchange sends the requests to a receiver and returns every
// response it sent and how it ended.
func transferExchange(t *testing.T, config ReceiverConfig, requests []transferRequest) ([]Response, error) {
	t.Helper()
	ctx := context.Background()
	client, server := newDuplex(64 * 1024)
	receiver := spawnTransferReceiver(config, server)
	reader := make(chan []Response, 1)
	go func() {
		responses := []Response{}
		for {
			response, _, found, err := ReadFrame[Response](ctx, client)
			if err != nil || !found {
				break
			}
			responses = append(responses, response)
		}
		reader <- responses
	}()
	for _, request := range requests {
		if err := WriteFrame(ctx, client, request.request, request.payload); err != nil {
			break
		}
	}
	outcome := <-receiver
	_ = client.Close()
	return <-reader, outcome
}

func transferHello() transferRequest {
	return transferRequest{request: RequestHello{Value: Hello{
		MjVersion:       "test",
		SchemaVersion:   store.StoreSchemaVersion,
		ProtocolVersion: ProtocolVersion,
		OSFamily:        "unix",
	}}}
}

func transferDone() transferRequest {
	return transferRequest{request: RequestDone{}}
}

func transferPut(t *testing.T, scope TransferScope, rel string, data []byte) []transferRequest {
	t.Helper()
	requests := []transferRequest{{request: RequestPutFileStart{
		Scope:   scope,
		RelPath: rel,
		Kind: FileKindRegular{
			Size:    uint64(len(data)),
			Mode:    0o640,
			MtimeNs: 1_700_000_000_000_000_000,
		},
	}}}
	for chunk := range slices.Chunk(data, BlockBytes) {
		payload, err := Compress(chunk)
		requireNoError(t, err)
		requests = append(requests, transferRequest{request: RequestPutFileChunk{RawLen: uint32(len(chunk))}, payload: payload})
	}
	return append(requests, transferRequest{request: RequestPutFileEnd{SHA256: SHA256Hex(data)}})
}

func transferIsError(responses []Response) bool {
	if len(responses) == 0 {
		return false
	}
	_, isError := responses[len(responses)-1].(ResponseError)
	return isError
}

func TestReceiverRejectsCorruptionEscapesAndFollowsNoStagedSymlink(t *testing.T) {
	world := newTransferWorld(t)
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	outside := filepath.Join(world.root, "outside")
	requireNoError(t, os.MkdirAll(outside, 0o777))

	// More than 1 MiB through 64 KiB pipes, intact: staged byte for byte, mode and mtime kept.
	data := transferBig(5, 3*1024*1024+1)
	requests := []transferRequest{transferHello()}
	requests = append(requests, transferPut(t, TransferScopeData, "sessions/s/big.bin", data)...)
	requests = append(requests, transferDone())
	responses, outcome := transferExchange(t, world.receiver(nil), requests)
	requireNoError(t, outcome)
	if _, done := responses[len(responses)-1].(ResponseDoneAck); !done {
		t.Fatalf("%+v", responses)
	}
	staged := filepath.Join(stage, "raw/data/sessions/s/big.bin")
	transferRequireBytes(t, staged, data)
	info, err := os.Stat(staged)
	requireNoError(t, err)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("staged mode = %o, want 640", info.Mode().Perm())
	}
	if info.ModTime().Unix() != 1_700_000_000 {
		t.Fatalf("staged mtime = %d, want 1700000000", info.ModTime().Unix())
	}

	// A corrupted file, a corrupted block, and a block past the announced size.
	corrupt := transferPut(t, TransferScopeData, "bad.bin", data)
	corrupt[len(corrupt)-1].request = RequestPutFileEnd{SHA256: SHA256Hex([]byte("other"))}
	block := transferBig(6, BlockBytes)
	patch := func(sha string, index uint64) []transferRequest {
		compressed, err := Compress(block)
		requireNoError(t, err)
		return []transferRequest{
			transferHello(),
			{request: RequestPatchBlocksBegin{Target: DbTargetMain, TotalSize: uint64(BlockBytes) + 10}},
			{request: RequestPatchBlock{Index: index, RawLen: uint32(len(block)), SHA256: sha}, payload: compressed},
			{request: RequestPatchBlocksEnd{}},
		}
	}
	cases := [][]transferRequest{
		append([]transferRequest{transferHello()}, corrupt...),
		patch(SHA256Hex([]byte("other")), 0),
		patch(SHA256Hex(block), 1),
	}
	// Paths that leave their directory, locks, and database files.
	for _, escape := range []struct {
		scope TransferScope
		rel   string
	}{
		{TransferScopeData, "../escape"},
		{TransferScopeData, "a/../../escape"},
		{TransferScopeData, "/absolute"},
		{TransferScopeHome, ".."},
		{TransferScopeConfig, "./a/../b"},
		{TransferScopeData, "controller.lock"},
		{TransferScopeData, "daemon-start.lock"},
		{TransferScopeData, "mj.sqlite3"},
		{TransferScopeSessionWiki, "other.db"},
	} {
		cases = append(cases, append([]transferRequest{transferHello()}, transferPut(t, escape.scope, escape.rel, []byte("x"))...))
	}
	cases = append(cases, []transferRequest{
		transferHello(),
		{request: RequestRemoveFile{Scope: TransferScopeData, RelPath: "../outside"}},
	})
	cases = append(cases, transferPut(t, TransferScopeData, "before-hello", []byte("x")))
	for index, requestsOfCase := range cases {
		responses, outcome := transferExchange(t, world.receiver(nil), requestsOfCase)
		if !transferIsError(responses) || outcome == nil {
			t.Fatalf("case %d: %+v (outcome %v)", index, responses, outcome)
		}
	}
	if transferExists(filepath.Join(world.bData, "escape")) {
		t.Fatal("a path escaped the data directory")
	}
	if transferExists(filepath.Join(stage, "raw/data/bad.bin")) {
		t.Fatal("a corrupted file was staged")
	}

	// A staged symlink never redirects a later file: the link is replaced by a
	// directory inside the stage.
	requests = []transferRequest{
		transferHello(),
		{request: RequestPutFileStart{
			Scope:   TransferScopeHome,
			RelPath: "link",
			Kind:    FileKindSymlink{Target: outside},
		}},
	}
	requests = append(requests, transferPut(t, TransferScopeHome, "link/evil", []byte("evil"))...)
	requests = append(requests, transferDone())
	_, outcome = transferExchange(t, world.receiver(nil), requests)
	requireNoError(t, outcome)
	if transferExists(filepath.Join(outside, "evil")) {
		t.Fatal("a staged symlink redirected a later file")
	}
	linkInfo, err := os.Stat(filepath.Join(stage, "raw/home/link"))
	requireNoError(t, err)
	if !linkInfo.IsDir() {
		t.Fatal("the link was not replaced by a directory")
	}
	transferRequireBytes(t, filepath.Join(stage, "raw/home/link/evil"), []byte("evil"))

	// A destination that already has a store refuses every write.
	transferWrite(t, filepath.Join(world.bConfig, "config.toml"), []byte{})
	requests = []transferRequest{transferHello()}
	requests = append(requests, transferPut(t, TransferScopeData, "late", []byte("x"))...)
	responses, outcome = transferExchange(t, world.receiver(nil), requests)
	if len(responses) == 0 {
		t.Fatal("no response")
	}
	helloAck, ok := responses[0].(ResponseHelloAck)
	if !ok {
		t.Fatalf("%+v", responses)
	}
	if status, ok := helloAck.Value.DestinationStatus.(DestinationStatusExistingStore); !ok || !status.HasConfig {
		t.Fatalf("destination status = %+v", helloAck.Value.DestinationStatus)
	}
	if !transferIsError(responses) || outcome == nil {
		t.Fatalf("%+v (outcome %v)", responses, outcome)
	}
	if transferExists(filepath.Join(stage, "raw/data/late")) {
		t.Fatal("a refused file was staged")
	}
}

func TestAHomeTargetWithAParentComponentIsRejected(t *testing.T) {
	ctx := context.Background()
	world := newTransferWorld(t)
	plan := world.plan(t)
	plan.HomeCopies[0].Destination = core.PathPush(world.bHome, "../escape")
	pipe := newTransferPipe()
	receiver := spawnTransferReceiver(world.receiver(nil), pipe.receiver)
	sender := NewSender(plan, pipe.sender, pipe.writer())
	_, err := sender.Phase1(ctx)
	if err == nil {
		t.Fatal("must fail")
	}
	transferRequireContains(t, err.Error(), "escapes")
	requireNoError(t, pipe.sender.Close())
	requireNoError(t, <-receiver)
	if transferExists(core.PathPush(world.bData, "../escape")) {
		t.Fatal("a path escaped the destination")
	}
}

func transferFailingAt(step PublicationStep) PublicationHook {
	return func(reached PublicationStep) error {
		if reached == step {
			return fmt.Errorf("injected failure at %v", reached)
		}
		return nil
	}
}

// transferAttemptResult is what a whole migration returned, and what the
// source's cutover hooks saw.
type transferAttemptResult struct {
	outcome SenderOutcome
	err     error
	log     []string
}

func transferAttempt(t *testing.T, world *transferWorld, fence string, hook PublicationHook) transferAttemptResult {
	t.Helper()
	return transferAttemptWith(t, world, fence, hook, false)
}

func transferAttemptWith(t *testing.T, world *transferWorld, fence string, hook PublicationHook, overwriteSessionwiki bool) transferAttemptResult {
	t.Helper()
	pipe := newTransferPipe()
	receiver := spawnTransferReceiver(world.receiver(hook), pipe.receiver)
	hooks := newTransferHooks(t, world, world.fence(fence))
	hooks.overwriteSessionwiki = overwriteSessionwiki
	outcome, err := RunMigrationSender(context.Background(), world.plan(t), pipe.sender, pipe.writer(), hooks)
	// The sender consumes its end of the stream.
	_ = pipe.sender.Close()
	requireNoError(t, <-receiver)
	return transferAttemptResult{outcome: outcome, err: err, log: hooks.log}
}

func (r transferAttemptResult) requireOK(t *testing.T) SenderOutcome {
	t.Helper()
	requireNoError(t, r.err)
	return r.outcome
}

func (r transferAttemptResult) requireFailure(t *testing.T) string {
	t.Helper()
	if r.err == nil {
		t.Fatal("the migration succeeded")
	}
	return r.err.Error()
}

func TestPublicationFailuresLeaveTheDestinationFencedAndARetryCompletes(t *testing.T) {
	world := newTransferWorld(t)
	aDb := core.DataLayoutAt(world.aData).Database()
	bDb := core.DataLayoutAt(world.bData).Database()
	rollbackLog := []string{"stop", "recheck", "fence", "build", "clear", "rollback"}

	// Before the rewritten store is set aside.
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStoreRename))
	transferRequireContains(t, result.requireFailure(t), "injected failure")
	transferRequireEntries(t, result.log, rollbackLog)
	// The source is unfenced.
	transferRequireFence(t, aDb, nil)
	if transferExists(bDb) {
		t.Fatal("the destination store exists")
	}

	// Dependencies are published, the store is not yet in place.
	result = transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStorePlacement))
	result.requireFailure(t)
	if transferExists(bDb) {
		t.Fatal("the destination store exists")
	}
	if !transferExists(filepath.Join(world.bHome, ".codex-personal/auth.json")) {
		t.Fatal("the dependencies were not published")
	}

	if !transferExists(filepath.Join(world.bData, "unknown-user-file")) {
		t.Fatal("unknown-user-file was not published")
	}
	// A file removed on the source after the rolled-back attempt must not
	// survive the next attempt.
	requireNoError(t, os.Remove(filepath.Join(world.aData, "unknown-user-file")))

	// The store is in place and still fenced; a new source fence replaces the
	// rolled-back attempt, which was stale.
	result = transferAttempt(t, world, "t2", transferFailingAt(PublicationStepBeforeUnfence))
	result.requireFailure(t)
	want := world.fence("t2")
	transferRequireFence(t, bDb, &want)
	session := transferSession()
	refused := store.SaveSessionTo(bDb, &session)
	if refused == nil {
		t.Fatal("a normal open accepted the fenced store")
	}
	if !strings.Contains(strings.ToLower(refused.Error()), "fence") {
		t.Fatalf("a normal open must refuse the fenced store: %v", refused)
	}
	if transferExists(world.bWiki) {
		t.Fatal("the migrated session history index appears only at activation")
	}

	// Retry under the same fence resumes and activates.
	result = transferAttempt(t, world, "t2", nil)
	outcome := result.requireOK(t)
	if result.log[len(result.log)-1] != "activated" {
		t.Fatalf("log = %q", result.log)
	}
	if !outcome.Summary.Sessionwiki {
		t.Fatal("the summary does not report the session history index")
	}
	transferRequireFence(t, bDb, nil)
	two := transferSession()
	two.ID = "two"
	requireNoError(t, store.SaveSessionTo(bDb, &two))
	if transferExists(core.DataLayoutAt(world.bData).MigrateStage()) {
		t.Fatal("staging is not removed")
	}
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the session history index has %d rows, want 600", rows)
	}
	if rows := transferCountRows(t, bDb); rows != 3000 {
		t.Fatalf("the store has %d rows, want 3000", rows)
	}
	if transferExists(world.bWiki + ".mj-migrate-pending") {
		t.Fatal("the pending index is left")
	}
	if transferExists(filepath.Join(world.bData, "unknown-user-file")) {
		t.Fatal("a file removed on the source survived")
	}
}

// transferLive is a receiver kept open across several requests, to hold its
// staging lock.
type transferLive struct {
	client    *duplexEnd
	responses chan Response
	task      <-chan error
}

func openTransferLive(config ReceiverConfig) *transferLive {
	client, server := newDuplex(64 * 1024)
	task := spawnTransferReceiver(config, server)
	responses := make(chan Response, 1024)
	go func() {
		defer close(responses)
		for {
			response, _, found, err := ReadFrame[Response](context.Background(), client)
			if err != nil || !found {
				return
			}
			responses <- response
		}
	}()
	return &transferLive{client: client, responses: responses, task: task}
}

func (l *transferLive) send(t *testing.T, request Request) Response {
	t.Helper()
	requireNoError(t, WriteFrame(context.Background(), l.client, request, nil))
	response, ok := <-l.responses
	if !ok {
		t.Fatal("the receiver closed the stream")
	}
	return response
}

func transferManifestRequest() transferRequest {
	return transferRequest{request: RequestStageManifest{Files: true, HashFiles: false, Blocks: []DbTarget{}}}
}

// transferWithoutMember is `serde_json::to_value`, `remove` of members, and
// `from_value`: the JSON of a value as an older peer would have written it.
func transferWithoutMember(t *testing.T, value any, target any, members ...string) {
	t.Helper()
	encoded, err := core.SerdeJSON(value)
	requireNoError(t, err)
	object := map[string]json.RawMessage{}
	requireNoError(t, json.Unmarshal(encoded, &object))
	for _, member := range members {
		delete(object, member)
	}
	legacy, err := json.Marshal(object)
	requireNoError(t, err)
	requireNoError(t, json.Unmarshal(legacy, target))
}

func TestOneReceiverOwnsADestinationsStagingAndHelloAloneCreatesNone(t *testing.T) {
	world := newTransferWorld(t)
	stage := core.DataLayoutAt(world.bData).MigrateStage()

	// A dry run's requests leave nothing on the destination.
	responses, outcome := transferExchange(t, world.receiver(nil), []transferRequest{
		transferHello(),
		{request: RequestProbePaths{Paths: []string{world.bHome}}},
		transferDone(),
	})
	requireNoError(t, outcome)
	helloReply, ok := responses[0].(ResponseHelloAck)
	if !ok {
		t.Fatal("missing hello acknowledgement")
	}
	if helloReply.Value.StageID != nil {
		t.Fatalf("stage id = %q", *helloReply.Value.StageID)
	}
	var legacyHello HelloAck
	transferWithoutMember(t, helloReply.Value, &legacyHello, "stage_id")
	if legacyHello.StageID != nil {
		t.Fatal("a legacy acknowledgement has a stage id")
	}
	if _, done := responses[len(responses)-1].(ResponseDoneAck); !done {
		t.Fatalf("%+v", responses)
	}
	if transferExists(stage) || transferExists(world.bData) {
		t.Fatal("a dry run left staging behind")
	}

	// The first receiver to stage holds the lock until it ends.
	first := openTransferLive(world.receiver(nil))
	if _, ok := first.send(t, transferHello().request).(ResponseHelloAck); !ok {
		t.Fatal("missing hello acknowledgement")
	}
	manifest, ok := first.send(t, transferManifestRequest().request).(ResponseStageManifestAck)
	if !ok {
		t.Fatal("missing staging manifest")
	}
	page := manifest.Value
	if page.StageID == nil {
		t.Fatal("the last manifest page has no stage id")
	}
	id := *page.StageID
	isHex := len(id) == 32
	for _, character := range []byte(id) {
		isHex = isHex && (character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F')
	}
	if !page.Last || !isHex {
		t.Fatalf("last = %v, stage id = %q", page.Last, id)
	}
	if got := string(transferRead(t, filepath.Join(stage, "stage-id"))); got != id {
		t.Fatalf("stage-id file = %q, want %q", got, id)
	}
	var legacyPage ManifestPage
	transferWithoutMember(t, page, &legacyPage, "stage_id")
	if legacyPage.StageID != nil {
		t.Fatal("a legacy manifest page has a stage id")
	}
	if !transferExists(filepath.Join(stage, "receiver.lock")) {
		t.Fatal("the staging lock file is missing")
	}
	responses, outcome = transferExchange(t, world.receiver(nil), []transferRequest{transferHello(), transferManifestRequest()})
	secondHello, ok := responses[0].(ResponseHelloAck)
	if !ok {
		t.Fatal("missing hello acknowledgement")
	}
	if secondHello.Value.StageID == nil || *secondHello.Value.StageID != id {
		t.Fatalf("stage id = %v, want %q", secondHello.Value.StageID, id)
	}
	refusal, ok := responses[len(responses)-1].(ResponseError)
	if !ok {
		t.Fatalf("%+v", responses)
	}
	transferRequireContains(t, refusal.Message, "already in progress")
	if outcome == nil {
		t.Fatal("the refused receiver did not fail")
	}
	// The refused receiver did not disturb the first one's staging.
	if _, ok := first.send(t, transferManifestRequest().request).(ResponseStageManifestAck); !ok {
		t.Fatal("the first receiver lost its staging")
	}
	if _, ok := first.send(t, RequestDone{}).(ResponseDoneAck); !ok {
		t.Fatal("no done acknowledgement")
	}
	requireNoError(t, <-first.task)

	// Released: the next receiver stages normally.
	_, outcome = transferExchange(t, world.receiver(nil), []transferRequest{transferHello(), transferManifestRequest(), transferDone()})
	requireNoError(t, outcome)
}

func TestHelloReportsStagedBytesWithoutFollowingSymlinks(t *testing.T) {
	world := newTransferWorld(t)
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	responses, outcome := transferExchange(t, world.receiver(nil), []transferRequest{transferHello(), transferDone()})
	requireNoError(t, outcome)
	emptyReply, ok := responses[0].(ResponseHelloAck)
	if !ok {
		t.Fatalf("%+v", responses)
	}
	empty := emptyReply.Value
	if empty.StagedBytesData != 0 || empty.StagedBytesConfig != 0 || empty.StagedBytesSessionwiki != 0 {
		t.Fatalf("staged bytes = %d %d %d, want 0 0 0", empty.StagedBytesData, empty.StagedBytesConfig, empty.StagedBytesSessionwiki)
	}
	if transferExists(stage) {
		t.Fatal("hello created staging")
	}
	var oldAck HelloAck
	transferWithoutMember(t, empty, &oldAck, "staged_bytes_data", "staged_bytes_config", "staged_bytes_sessionwiki")
	if oldAck.StagedBytesData != 0 || oldAck.StagedBytesConfig != 0 || oldAck.StagedBytesSessionwiki != 0 {
		t.Fatalf("legacy staged bytes = %d %d %d, want 0 0 0", oldAck.StagedBytesData, oldAck.StagedBytesConfig, oldAck.StagedBytesSessionwiki)
	}

	data := transferBig(7, 1024*1024+17)
	home := bytes.Repeat([]byte{1}, 123)
	config := bytes.Repeat([]byte{2}, 211)
	wiki := bytes.Repeat([]byte{3}, 333)
	requests := []transferRequest{transferHello()}
	requests = append(requests, transferPut(t, TransferScopeData, "nested/data", data)...)
	requests = append(requests, transferPut(t, TransferScopeHome, "profile/token", home)...)
	requests = append(requests, transferPut(t, TransferScopeConfig, "keys/key", config)...)
	requests = append(requests, transferPut(t, TransferScopeSessionWiki, "index.db", wiki)...)
	requests = append(requests, transferDone())
	_, outcome = transferExchange(t, world.receiver(nil), requests)
	requireNoError(t, outcome)
	transferWrite(t, filepath.Join(stage, "rewritten/store"), bytes.Repeat([]byte{4}, 77))
	transferWrite(t, world.bWiki+".mj-migrate-pending", bytes.Repeat([]byte{5}, 444))
	outside := filepath.Join(world.root, "outside")
	transferWrite(t, filepath.Join(outside, "large"), bytes.Repeat([]byte{9}, 2048))
	requireNoError(t, os.Symlink(filepath.Join(outside, "large"), filepath.Join(stage, "raw/data/link-to-file")))
	requireNoError(t, os.Symlink(outside, filepath.Join(stage, "raw/config/link-to-directory")))

	responses, outcome = transferExchange(t, world.receiver(nil), []transferRequest{transferHello(), transferDone()})
	requireNoError(t, outcome)
	reply, ok := responses[0].(ResponseHelloAck)
	if !ok {
		t.Fatalf("%+v", responses)
	}
	ack := reply.Value
	if want := uint64(len(data) + len(home) + 77); ack.StagedBytesData != want {
		t.Fatalf("staged data bytes = %d, want %d", ack.StagedBytesData, want)
	}
	if want := uint64(len(config)); ack.StagedBytesConfig != want {
		t.Fatalf("staged config bytes = %d, want %d", ack.StagedBytesConfig, want)
	}
	if want := uint64(len(wiki) + 444); ack.StagedBytesSessionwiki != want {
		t.Fatalf("staged session history bytes = %d, want %d", ack.StagedBytesSessionwiki, want)
	}
}

func TestDestinationEntriesThatAlreadyExistAreRefusedAndNeverTouched(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	// Neither an mj.sqlite3 nor a config.toml, so only the entry check can refuse.
	transferWrite(t, filepath.Join(world.bData, "sessions/unrelated"), []byte("mine"))
	for _, attempt := range []struct {
		fence string
		hook  PublicationHook
	}{
		{"t1", nil},
		{"t2", transferFailingAt(PublicationStepBeforeStoreRename)},
	} {
		result := transferAttempt(t, world, attempt.fence, attempt.hook)
		transferRequireContains(t, result.requireFailure(t), "already exists")
		if result.log[len(result.log)-1] != "rollback" {
			t.Fatalf("log = %q", result.log)
		}
		transferRequireBytes(t, filepath.Join(world.bData, "sessions/unrelated"), []byte("mine"))
		if transferExists(bDb) {
			t.Fatal("the destination store exists")
		}
	}
}

func TestAnEntryCreatedDuringPublicationIsNeitherReplacedNorDeletedOnRetry(t *testing.T) {
	ctx := context.Background()
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	profile := filepath.Join(world.bHome, ".codex-personal")
	token := filepath.Join(world.bHome, ".secrets/token")

	// Created between Hello and CommitPublication.
	pipe := newTransferPipe()
	receiver := spawnTransferReceiver(world.receiver(nil), pipe.receiver)
	hooks := newTransferHooks(t, world, world.fence("t1"))
	sender := NewSender(world.plan(t), pipe.sender, pipe.writer())
	phase1, err := sender.Phase1(ctx)
	requireNoError(t, err)
	transferWrite(t, filepath.Join(profile, "user.txt"), []byte("user data"))
	_, err = sender.Phase2(ctx, phase1, hooks)
	if err == nil {
		t.Fatal("the migration succeeded")
	}
	transferRequireContains(t, err.Error(), "already exists")
	requireNoError(t, pipe.sender.Close())
	requireNoError(t, <-receiver)
	transferRequireBytes(t, filepath.Join(profile, "user.txt"), []byte("user data"))
	if transferExists(filepath.Join(profile, "auth.json")) {
		t.Fatal("something was merged into the user's directory")
	}

	// Created after the existence checks passed: the atomic install refuses it.
	requireNoError(t, os.RemoveAll(profile))
	var created atomic.Bool
	racing := func(step PublicationStep) error {
		if step == PublicationStepBeforeStoreRename && !created.Swap(true) {
			if err := os.MkdirAll(filepath.Dir(token), 0o777); err != nil {
				return err
			}
			return os.WriteFile(token, []byte("user token"), 0o666)
		}
		return nil
	}
	result := transferAttempt(t, world, "t2", racing)
	transferRequireContains(t, result.requireFailure(t), "already exists")
	transferRequireBytes(t, token, []byte("user token"))
	if transferExists(bDb) {
		t.Fatal("the destination store exists")
	}

	// A retry with a new fence removes what the failed attempt created, and
	// still refuses to touch the user's file.
	result = transferAttempt(t, world, "t3", nil)
	result.requireFailure(t)
	transferRequireBytes(t, token, []byte("user token"))
	if transferExists(profile) {
		t.Fatal("the failed attempt's own entries are not removed")
	}

	// Once the user's file is gone the migration completes.
	requireNoError(t, os.Remove(token))
	result = transferAttempt(t, world, "t4", nil)
	result.requireOK(t)
	transferRequireFence(t, bDb, nil)
}

func TestAnExistingSessionwikiSurvivesFailuresBeforeItIsReplaced(t *testing.T) {
	world := newTransferWorld(t)
	transferDropDatabase(t, transferWalDatabase(t, world.bWiki, 5))
	for _, fence := range []string{"t1", "t2"} {
		result := transferAttemptWith(t, world, fence, transferFailingAt(PublicationStepBeforeStoreRename), true)
		result.requireFailure(t)
		if rows := transferCountRows(t, world.bWiki); rows != 5 {
			t.Fatalf("%s: the existing index has %d rows, want 5", fence, rows)
		}
	}
	result := transferAttemptWith(t, world, "t3", nil, true)
	result.requireOK(t)
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the replaced index has %d rows, want 600", rows)
	}
}

func TestAnEntryReplacedBySomeoneElseIsNeverDeletedByARetry(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	configToml := filepath.Join(world.bConfig, "config.toml")
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStorePlacement))
	result.requireFailure(t)
	if !transferExists(configToml) {
		t.Fatal("config.toml was not published")
	}

	// Someone removes the half-published config and puts their own at its
	// path. The old inode stays allocated, so the new file cannot reuse it.
	kept := filepath.Join(world.root, "old-config.toml")
	requireNoError(t, os.Link(configToml, kept))
	requireNoError(t, os.Remove(configToml))
	transferWrite(t, configToml, []byte("mine"))

	result = transferAttempt(t, world, "t2", nil)
	transferRequireContains(t, result.requireFailure(t), "replaced externally")
	transferRequireBytes(t, configToml, []byte("mine"))
	// A refused cleanup removes nothing.
	if !transferExists(filepath.Join(world.bData, "sessions")) {
		t.Fatal("a refused cleanup removed the published data")
	}
	if transferExists(bDb) {
		t.Fatal("the destination store exists")
	}
}

func TestASessionwikiIndexInUseIsNotReplaced(t *testing.T) {
	world := newTransferWorld(t)
	// Another connection holds a read transaction on the destination's index.
	held := transferWalDatabase(t, world.bWiki, 5)
	_, err := held.Exec("BEGIN; SELECT count(*) FROM scratch")
	requireNoError(t, err)
	result := transferAttemptWith(t, world, "t1", nil, true)
	transferRequireContains(t, result.requireFailure(t), "currently in use")
	if rows := transferCountRows(t, world.bWiki); rows != 5 {
		t.Fatalf("the destination's index has %d rows, want 5", rows)
	}

	_, err = held.Exec("COMMIT")
	requireNoError(t, err)
	transferDropDatabase(t, held)
	result = transferAttemptWith(t, world, "t2", nil, true)
	result.requireOK(t)
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the replaced index has %d rows, want 600", rows)
	}
}

// transferRestoreWritable restores owner access to read-only test directories
// so cleanup can run.
func transferRestoreWritable(t *testing.T, paths ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, path := range paths {
			_ = os.Chmod(path, 0o755)
		}
	})
}

func TestAReadOnlyDirectoryInACopiedProfileHomeArrivesWithItsFiles(t *testing.T) {
	world := newTransferWorld(t)
	source := filepath.Join(world.aHome, ".codex-personal/readonly-dir")
	transferWrite(t, filepath.Join(source, "file.txt"), []byte("inside"))
	requireNoError(t, os.Chmod(source, 0o555))
	transferRestoreWritable(t, source, filepath.Join(world.bHome, ".codex-personal/readonly-dir"))
	result := transferAttempt(t, world, "t1", nil)
	result.requireOK(t)
	copied := filepath.Join(world.bHome, ".codex-personal/readonly-dir")
	transferRequireBytes(t, filepath.Join(copied, "file.txt"), []byte("inside"))
	// The source's mode is restored once the directory is filled.
	if mode := transferMode(t, copied); mode != 0o555 {
		t.Fatalf("%s has mode %o, want 555", copied, mode)
	}
}

func TestAFreshSessionwikiIndexAppearsOnlyAtActivationAndStaleFilesAreRefused(t *testing.T) {
	world := newTransferWorld(t)
	pending := world.bWiki + ".mj-migrate-pending"
	wal := world.bWiki + "-wal"
	// The destination's own index, held open: overwriting it fails before
	// anything is placed, so a retry's cleanup must leave it alone.
	held := transferWalDatabase(t, world.bWiki, 5)
	_, err := held.Exec("BEGIN; SELECT count(*) FROM scratch")
	requireNoError(t, err)
	for _, fence := range []string{"t1", "t2"} {
		result := transferAttemptWith(t, world, fence, nil, true)
		result.requireFailure(t)
		if rows := transferCountRows(t, world.bWiki); rows != 5 {
			t.Fatalf("%s: the destination's index has %d rows, want 5", fence, rows)
		}
	}
	_, err = held.Exec("COMMIT")
	requireNoError(t, err)
	transferDropDatabase(t, held)
	if transferExists(pending) {
		t.Fatal("a pending index is left")
	}

	// A fresh destination stays without an index until activation, so no other
	// process can open it and write what a rollback would then lose.
	requireNoError(t, os.Remove(world.bWiki))
	result := transferAttemptWith(t, world, "t3", transferFailingAt(PublicationStepBeforeStorePlacement), false)
	result.requireFailure(t)
	if transferExists(world.bWiki) {
		t.Fatal("the index appeared before activation")
	}
	if !transferExists(pending) {
		t.Fatal("the pending index is missing")
	}
	// Someone creates an index of their own before the retry: it is refused
	// and kept, and the failed attempt's pending file is cleaned up.
	transferDropDatabase(t, transferWalDatabase(t, world.bWiki, 7))
	result = transferAttemptWith(t, world, "t4", nil, false)
	transferRequireContains(t, result.requireFailure(t), "already has session history index files")
	if rows := transferCountRows(t, world.bWiki); rows != 7 {
		t.Fatalf("their index has %d rows, want 7", rows)
	}
	if transferExists(pending) {
		t.Fatal("the failed attempt's pending file is not cleaned up")
	}

	// A stale journal file without an index is refused as well, and kept.
	requireNoError(t, os.Remove(world.bWiki))
	transferWrite(t, wal, []byte("stale"))
	result = transferAttemptWith(t, world, "t5", nil, false)
	transferRequireContains(t, result.requireFailure(t), "already has session history index files")
	transferRequireBytes(t, wal, []byte("stale"))

	// Once the destination is clean the migration completes.
	requireNoError(t, os.Remove(wal))
	result = transferAttemptWith(t, world, "t6", nil, false)
	result.requireOK(t)
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the migrated index has %d rows, want 600", rows)
	}
	if transferExists(pending) {
		t.Fatal("a pending index is left")
	}
}

func TestAPrivateDirectoryIsNeverVisibleWithWiderAccessWhileItIsFilled(t *testing.T) {
	root := t.TempDir()
	for _, mode := range []struct {
		mode           os.FileMode
		expectedDuring os.FileMode
	}{{0o700, 0o700}, {0o755, 0o700}} {
		src := filepath.Join(root, fmt.Sprintf("src-%o", mode.mode))
		transferWrite(t, filepath.Join(src, "secret.txt"), []byte("secret"))
		requireNoError(t, os.Chmod(src, mode.mode))
		// Copy first: a move consumes the source.
		for _, publish := range []publishMode{publishModeCopy, publishModeMove} {
			dst := filepath.Join(root, fmt.Sprintf("dst-%o-%d", mode.mode, int(publish)))
			var seen os.FileMode
			sawIt := false
			err := publishEntryNoReplace(src, dst, publish, func() error {
				info, err := os.Stat(dst)
				if err != nil {
					return err
				}
				seen = info.Mode().Perm()
				sawIt = true
				return nil
			})
			requireNoError(t, err)
			if !sawIt || seen != mode.expectedDuring {
				t.Fatalf("%o: seen %o (%v), want %o", mode.mode, seen, sawIt, mode.expectedDuring)
			}
			// The real mode is restored once filled.
			if got := transferMode(t, dst); got != mode.mode {
				t.Fatalf("%s has mode %o, want %o", dst, got, mode.mode)
			}
			transferRequireBytes(t, filepath.Join(dst, "secret.txt"), []byte("secret"))
		}
	}
}

func TestAnOverwrittenSessionwikiIndexIsReplacedOnlyAfterTheActivationCommit(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	pending := world.bWiki + ".mj-migrate-pending"
	transferDropDatabase(t, transferWalDatabase(t, world.bWiki, 5))

	// Failing before the commit, even with the migrated index installed beside
	// it, leaves the destination's own index as it was.
	for _, attempt := range []struct {
		fence string
		step  PublicationStep
	}{
		{"t1", PublicationStepBeforeStorePlacement},
		{"t1", PublicationStepBeforeUnfence},
		{"t2", PublicationStepBeforeUnfence},
	} {
		result := transferAttemptWith(t, world, attempt.fence, transferFailingAt(attempt.step), true)
		result.requireFailure(t)
		if rows := transferCountRows(t, world.bWiki); rows != 5 {
			t.Fatalf("%s %v: the destination's index has %d rows, want 5", attempt.fence, attempt.step, rows)
		}
		if !transferExists(pending) {
			t.Fatalf("%s %v: the pending index is missing", attempt.fence, attempt.step)
		}
	}

	// The commit happened and the process died before the rename: a retry under
	// the same fence finishes the replacement.
	result := transferAttemptWith(t, world, "t3", transferFailingAt(PublicationStepBeforeUnfence), true)
	result.requireFailure(t)
	if rows := transferCountRows(t, world.bWiki); rows != 5 {
		t.Fatalf("the destination's index has %d rows, want 5", rows)
	}
	want := world.fence("t3")
	requireNoError(t, store.ClearStoreFenceFile(bDb, &want))
	result = transferAttemptWith(t, world, "t3", nil, true)
	result.requireOK(t)
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the replaced index has %d rows, want 600", rows)
	}
	if transferExists(pending) {
		t.Fatal("a pending index is left")
	}
}

func TestAStaleDirectoryModeIsNotAppliedThroughALinkThatReplacedTheDirectory(t *testing.T) {
	world := newTransferWorld(t)
	source := filepath.Join(world.aHome, ".codex-personal/readonly-dir")
	transferWrite(t, filepath.Join(source, "file.txt"), []byte("inside"))
	requireNoError(t, os.Chmod(source, 0o555))
	outside := filepath.Join(world.root, "outside-directory")
	requireNoError(t, os.MkdirAll(outside, 0o777))
	requireNoError(t, os.Chmod(outside, 0o755))
	transferRestoreWritable(t, source, outside, filepath.Join(world.bHome, ".codex-personal/readonly-dir"))
	// Between staging and publication the staged directory, whose real mode
	// is recorded as 0555, is replaced by a link to a directory elsewhere.
	staged := filepath.Join(core.DataLayoutAt(world.bData).MigrateStage(), "raw/home/.codex-personal/readonly-dir")
	swap := func(step PublicationStep) error {
		if step == PublicationStepBeforeStoreRename {
			if err := os.RemoveAll(staged); err != nil {
				return err
			}
			return os.Symlink(outside, staged)
		}
		return nil
	}
	result := transferAttemptWith(t, world, "t1", swap, false)
	result.requireOK(t)
	published := filepath.Join(world.bHome, ".codex-personal/readonly-dir")
	info, err := os.Lstat(published)
	requireNoError(t, err)
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink", published)
	}
	// The directory outside the migration was not chmod-ed.
	if mode := transferMode(t, outside); mode != 0o755 {
		t.Fatalf("%s has mode %o, want 755", outside, mode)
	}
}

func TestAnUnfencedStoreCountsAsActivatedOnlyIfThisPublicationPlacedIt(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	stage := core.DataLayoutAt(world.bData).MigrateStage()

	// Failed before the store was placed; a client then makes a store of its own.
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStorePlacement))
	result.requireFailure(t)
	if transferExists(bDb) {
		t.Fatal("the destination store exists")
	}
	theirs := transferSession()
	theirs.ID = "theirs"
	requireNoError(t, store.SaveSessionTo(bDb, &theirs))
	result = transferAttempt(t, world, "t1", nil)
	transferRequireContains(t, result.requireFailure(t), "unrelated active mj.sqlite3")
	if !transferExists(stage) {
		t.Fatal("staging is not kept")
	}
	connection, err := store.OpenConnection(bDb)
	requireNoError(t, err)
	var count int64
	requireNoError(t, connection.QueryRow("SELECT count(*) FROM sessions WHERE session_id='theirs'").Scan(&count))
	requireNoError(t, connection.Close())
	if count != 1 {
		t.Fatalf("their session count = %d, want 1", count)
	}
	requireNoError(t, os.Remove(bDb))
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(bDb + suffix)
	}

	// Placed and then unfenced, with the reply lost: the retry recognizes it.
	result = transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeUnfence))
	result.requireFailure(t)
	want := world.fence("t1")
	transferRequireFence(t, bDb, &want)
	requireNoError(t, store.ClearStoreFenceFile(bDb, &want))
	result = transferAttempt(t, world, "t1", nil)
	outcome := result.requireOK(t)
	if !slices.ContainsFunc(outcome.Summary.Warnings, func(warning string) bool { return strings.Contains(warning, "already activated") }) {
		t.Fatalf("warnings = %q", outcome.Summary.Warnings)
	}
	if transferExists(stage) {
		t.Fatal("staging is not removed")
	}
	two := transferSession()
	two.ID = "two"
	requireNoError(t, store.SaveSessionTo(bDb, &two))
}

func TestAFailedSessionwikiInstallAfterActivationKeepsStagingForARetry(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	pending := world.bWiki + ".mj-migrate-pending"
	// Just before the commit, an index of someone else's appears at the path.
	racing := func(step PublicationStep) error {
		if step == PublicationStepBeforeUnfence && !transferExists(world.bWiki) {
			connection, err := transferWalDatabaseErr(world.bWiki, 7)
			if err != nil {
				return err
			}
			return connection.Close()
		}
		return nil
	}
	result := transferAttempt(t, world, "t1", racing)
	outcome := result.requireOK(t)
	if !slices.ContainsFunc(outcome.Summary.Warnings, func(warning string) bool { return strings.Contains(warning, "waiting at") }) {
		t.Fatalf("warnings = %q", outcome.Summary.Warnings)
	}
	transferRequireFence(t, bDb, nil)
	// Their index is untouched.
	if rows := transferCountRows(t, world.bWiki); rows != 7 {
		t.Fatalf("their index has %d rows, want 7", rows)
	}
	if !transferExists(pending) || !transferExists(stage) {
		t.Fatal("the pending index or the staging is not kept")
	}

	// Once the way is clear, a retry finishes the install from the kept staging.
	for _, path := range []string{world.bWiki, world.bWiki + "-wal", world.bWiki + "-shm"} {
		_ = os.Remove(path)
	}
	result = transferAttempt(t, world, "t1", nil)
	result.requireOK(t)
	if rows := transferCountRows(t, world.bWiki); rows != 600 {
		t.Fatalf("the migrated index has %d rows, want 600", rows)
	}
	if transferExists(pending) || transferExists(stage) {
		t.Fatal("the pending index or the staging is left")
	}
}

func TestRecoveryAfterTheCommitNeverFailsThePublication(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	pending := world.bWiki + ".mj-migrate-pending"
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeUnfence))
	result.requireFailure(t)
	if !transferExists(pending) {
		t.Fatal("the pending index is missing")
	}
	// The commit happened and the reply was lost; the pending index was then
	// replaced by someone else.
	want := world.fence("t1")
	requireNoError(t, store.ClearStoreFenceFile(bDb, &want))
	kept := filepath.Join(world.root, "old-pending")
	requireNoError(t, os.Link(pending, kept))
	requireNoError(t, os.Remove(pending))
	transferWrite(t, pending, []byte("theirs"))

	result = transferAttempt(t, world, "t1", nil)
	// An activated destination must not report a failure.
	outcome := result.requireOK(t)
	if result.log[len(result.log)-1] != "activated" {
		t.Fatalf("log = %q", result.log)
	}
	if !slices.ContainsFunc(outcome.Summary.Warnings, func(warning string) bool { return strings.Contains(warning, "already activated") }) {
		t.Fatalf("warnings = %q", outcome.Summary.Warnings)
	}
	transferRequireBytes(t, pending, []byte("theirs"))
	if transferExists(world.bWiki) {
		t.Fatal("the index was put in place")
	}
	if !transferExists(stage) {
		t.Fatal("staging is not kept for inspection")
	}
}

func TestAnOverwriteNeverReplacesAnIndexItDoesNotHold(t *testing.T) {
	world := newTransferWorld(t)
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	pending := world.bWiki + ".mj-migrate-pending"
	// Overwrite was asked for, but there was no index to lock; a rival index
	// appears just before the commit.
	rival := func(step PublicationStep) error {
		if step == PublicationStepBeforeUnfence && !transferExists(world.bWiki) {
			connection, err := transferWalDatabaseErr(world.bWiki, 7)
			if err != nil {
				return err
			}
			return connection.Close()
		}
		return nil
	}
	result := transferAttemptWith(t, world, "t1", rival, true)
	outcome := result.requireOK(t)
	if !slices.ContainsFunc(outcome.Summary.Warnings, func(warning string) bool { return strings.Contains(warning, "waiting at") }) {
		t.Fatalf("warnings = %q", outcome.Summary.Warnings)
	}
	if rows := transferCountRows(t, world.bWiki); rows != 7 {
		t.Fatalf("the rival index has %d rows, want 7", rows)
	}
	if !transferExists(pending) || !transferExists(stage) {
		t.Fatal("the pending index or the staging is not kept")
	}
}

func TestOrphanedPutTemporariesArePurgedAndUserLockFilesArePublished(t *testing.T) {
	world := newTransferWorld(t)
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	transferWrite(t, filepath.Join(world.aConfig, "key.lock"), []byte("user credential"))
	// A receiver killed mid-transfer left temporaries in the staging area.
	transferWrite(t, filepath.Join(stage, "raw/data/.mj-put-stale"), []byte("half a file"))
	transferWrite(t, filepath.Join(stage, "raw/data/sessions/s/.mj-put-nested"), []byte("half"))
	result := transferAttempt(t, world, "t1", nil)
	result.requireOK(t)
	if transferExists(filepath.Join(world.bData, ".mj-put-stale")) {
		t.Fatal("an orphaned temporary was published")
	}
	if transferExists(filepath.Join(world.bData, "sessions/s/.mj-put-nested")) {
		t.Fatal("a nested orphaned temporary was published")
	}
	transferRequireBytes(t, filepath.Join(world.bConfig, "key.lock"), []byte("user credential"))
}

func TestMetadataOnlyEC2DirectoryIsOmittedFromMigration(t *testing.T) {
	world := newTransferWorld(t)
	// Remove the sample EC2 record so source `ec2/` holds only ownership metadata.
	requireNoError(t, os.RemoveAll(filepath.Join(world.aConfig, "ec2", "x")))
	// Pre-create destination `ec2/` to confirm publication does not collide when
	// the source has no EC2 records to transfer.
	existing := filepath.Join(world.bConfig, "ec2", "keep")
	transferWrite(t, existing, []byte("destination"))
	result := transferAttempt(t, world, "t1", nil)
	result.requireOK(t)
	transferRequireBytes(t, existing, []byte("destination"))
	if transferExists(filepath.Join(world.bConfig, "ec2", core.Ec2OwnerFile)) || transferExists(filepath.Join(world.bConfig, "ec2", core.Ec2OwnerLockFile)) {
		t.Fatal("EC2 owner metadata was transferred")
	}
}

func TestMigrationCoincidentRoots(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		sourceShared, destShared              bool
		credential                            string
		refuse                                bool
		parentAlias, dataSpelling, linkedTOML bool
		linkedKeysTarget                      string
	}{
		{name: "shared-to-shared", sourceShared: true, destShared: true, credential: "projects/token"},
		{name: "alias-to-separate", sourceShared: true, credential: "keys/linked"},
		{name: "separate-to-shared", destShared: true, credential: "projects/token"},
		{name: "separate-to-separate", credential: "keys/linked"},
		{name: "separate-to-separate-projects", credential: "projects/token"},
		{name: "shared-to-separate-projects", sourceShared: true, credential: "projects/token", refuse: true},
		{name: "shared-to-shared-workers", sourceShared: true, destShared: true, credential: "workers/token", refuse: true},
		{name: "missing-leaf", sourceShared: true, destShared: true, credential: "projects/token", parentAlias: true},
		{name: "data-spelling", sourceShared: true, credential: "keys/linked", dataSpelling: true},
		{name: "linked-keys-projects-split", sourceShared: true, credential: "keys/token", linkedKeysTarget: "projects/keys"},
		{name: "linked-keys-other-split", sourceShared: true, credential: "keys/token", linkedKeysTarget: "other-keys"},
		{name: "linked-keys-other-shared", sourceShared: true, destShared: true, credential: "keys/token", linkedKeysTarget: "other-keys"},
		{name: "linked-keys-absolute-refused", sourceShared: true, credential: "keys/token", linkedKeysTarget: "absolute", refuse: true},
		{name: "linked-keys-skipped-refused", sourceShared: true, credential: "keys/attachments.lock", linkedKeysTarget: "sessions/sub", refuse: true},
		{name: "linked-keys-root-cross-scope-refused", sourceShared: true, credential: "keys/projects/token", linkedKeysTarget: ".", refuse: true},
		{name: "linked-toml", sourceShared: true, credential: "keys/linked", linkedTOML: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTransferWorld(t)
			skipped := []string{"config.toml.lock", "go.json.lock", "ec2/" + core.Ec2OwnerFile, "ec2/" + core.Ec2OwnerLockFile}
			shadows := append([]string{"config.toml", "ec2/x/key", "client-hints.json"}, skipped...)
			if tc.sourceShared {
				transferWrite(t, filepath.Join(w.aData, "sessionwiki/legacy"), []byte("local"))
				custom := filepath.Join(w.aData, "custom-index.db")
				requireNoError(t, os.Rename(w.aWiki, custom))
				w.aWiki = custom
				entries, err := os.ReadDir(w.aConfig)
				requireNoError(t, err)
				for _, entry := range entries {
					requireNoError(t, os.Rename(filepath.Join(w.aConfig, entry.Name()), filepath.Join(w.aData, entry.Name())))
				}
				requireNoError(t, os.Remove(w.aConfig))
				requireNoError(t, os.Symlink(w.aData, w.aConfig))
			} else if tc.destShared {
				requireNoError(t, os.RemoveAll(filepath.Join(w.aData, "projects")))
			} else {
				for _, name := range shadows {
					transferWrite(t, filepath.Join(w.aData, name), []byte("shadow"))
				}
			}
			if tc.destShared {
				if tc.parentAlias {
					requireNoError(t, os.MkdirAll(w.bHome, 0o700))
					requireNoError(t, os.Symlink(filepath.Dir(w.bData), filepath.Dir(w.bConfig)))
					w.bData = filepath.Join(w.bData, "mjolnir")
					w.bConfig = filepath.Join(filepath.Dir(w.bConfig), "data/mjolnir")
				} else if tc.sourceShared {
					w.bConfig = w.bData
				} else {
					requireNoError(t, os.MkdirAll(w.bData, 0o700))
					requireNoError(t, os.MkdirAll(filepath.Dir(w.bConfig), 0o700))
					requireNoError(t, os.Symlink(w.bData, w.bConfig))
				}
			}
			config := core.DefaultConfig()
			key := filepath.Join(w.aConfig, tc.credential)
			if tc.dataSpelling {
				key = filepath.Join(w.aData, tc.credential)
			}
			if target := tc.linkedKeysTarget; target != "" {
				keys := filepath.Join(w.aConfig, "keys")
				requireNoError(t, os.RemoveAll(keys))
				if target == "absolute" {
					target = filepath.Join(w.aData, "other-keys")
				}
				requireNoError(t, os.MkdirAll(core.PathPush(w.aConfig, target), 0o700))
				requireNoError(t, os.Symlink(target, keys))
			}
			if tc.credential != "keys/linked" { // newTransferWorld already created keys/linked.
				requireNoError(t, os.MkdirAll(filepath.Dir(key), 0o700))
				requireNoError(t, os.Symlink(filepath.Join(w.aHome, "secrets/actual"), key))
			}
			config.Github.SessionTokenPath = &key
			config.Spinner = core.SpinnerStyleWave
			path := filepath.Join(w.aConfig, "config.toml")
			requireNoError(t, config.SaveTo(path))
			secret := []byte("KEY = \"retained-secret\"\n")
			if tc.linkedTOML {
				requireNoError(t, os.Rename(path, filepath.Join(w.aConfig, "projects/actual.toml")))
				requireNoError(t, os.Symlink("projects/actual.toml", path))
				transferWrite(t, filepath.Join(w.aConfig, "projects/private.toml"), secret)
				requireNoError(t, os.Symlink("projects/private.toml", filepath.Join(w.aConfig, "secrets.toml")))
			}
			for _, lock := range []string{"config.toml.lock", "go.json.lock"} {
				transferWrite(t, filepath.Join(w.aConfig, lock), nil)
			}
			transferWrite(t, filepath.Join(w.aConfig, "config-extra"), []byte("extra"))
			pipe := newTransferPipe()
			receiver := spawnTransferReceiver(w.receiver(nil), pipe.receiver)
			defer func() {
				requireNoError(t, pipe.sender.Close())
				requireNoError(t, <-receiver)
			}()
			sender := NewSender(w.plan(t), pipe.sender, pipe.writer())
			ctx := context.Background()
			destination, err := sender.Hello(ctx)
			requireNoError(t, err)
			db, err := store.OpenConnection(core.DataLayoutAt(w.aData).Database())
			requireNoError(t, err)
			pre, err := InspectPreflight(db, &config, w.aData, w.aConfig, w.aHome, destination.HomeDir, destination, "192.0.2.1", false, func(string) (bool, error) { return false, nil })
			transferDropDatabase(t, db)
			if tc.refuse {
				if err == nil || !strings.Contains(err.Error(), tc.credential) {
					t.Fatalf("expected preflight refusal naming %s, got %v", tc.credential, err)
				}
				return
			}
			requireNoError(t, err)
			check := func(stage string, has func(string, string) bool) {
				t.Helper()
				for _, name := range []string{"config.toml", "config.toml.lock", "go.json.lock", "ec2", "keys/linked"} {
					if has("data", name) {
						t.Errorf("%s: data includes %s", stage, name)
					}
				}
				for _, name := range []string{"mj.sqlite3", "sessions", "workers", "daemon.log"} {
					if has("config", name) {
						t.Errorf("%s: config includes %s", stage, name)
					}
				}
				if has("data", "unknown-user-file") == has("config", "unknown-user-file") {
					t.Errorf("%s: expected unknown-user-file exactly once", stage)
				}
			}
			if tc.sourceShared {
				check("inventory", func(lane, name string) bool {
					entries := pre.DataEntries
					if lane == "config" {
						entries = pre.ConfigEntries
					}
					return slices.ContainsFunc(entries, func(e ClassifiedEntry) bool { return e.Path == name || strings.HasPrefix(e.Path, name+"/") })
				})
			}
			if slices.ContainsFunc(pre.HomeCopies, func(c HomeCopy) bool { return c.Source == key }) {
				t.Errorf("credential planned as HOME copy: %s", key)
			}
			sender.plan.RequiredFiles = pre.RequiredFiles
			phase, err := sender.Phase1WithHello(ctx, destination)
			requireNoError(t, err)
			raw := filepath.Join(core.DataLayoutAt(w.bData).MigrateStage(), "raw")
			checkSkipped := func(root string) {
				t.Helper()
				for _, name := range skipped {
					if transferExists(filepath.Join(root, name)) {
						t.Errorf("%s includes %s", root, name)
					}
				}
			}
			checkSkipped(filepath.Join(raw, "config"))
			if tc.sourceShared {
				for _, lane := range []string{"data", "config"} {
					for _, name := range []string{"sessionwiki", "custom-index.db", "custom-index.db-wal", "custom-index.db-shm"} {
						if transferExists(filepath.Join(raw, lane, name)) {
							t.Errorf("raw/%s includes %s", lane, name)
						}
					}
				}
				check("stage", func(lane, name string) bool {
					_, err := os.Lstat(filepath.Join(raw, lane, name))
					return !os.IsNotExist(err)
				})
			}
			_, err = sender.Phase2(ctx, phase, newTransferHooks(t, w, w.fence("t1")))
			requireNoError(t, err)
			got, err := core.ConfigLoadFrom(filepath.Join(w.bConfig, "config.toml"))
			requireNoError(t, err)
			if got.Spinner != config.Spinner {
				t.Errorf("spinner = %v, want %v", got.Spinner, config.Spinner)
			}
			if tc.linkedTOML {
				transferRequireBytes(t, filepath.Join(w.bConfig, "secrets.toml"), secret)
			}
			linked := filepath.Join(w.bConfig, tc.credential)
			if got.Github.SessionTokenPath == nil || *got.Github.SessionTokenPath != linked {
				t.Errorf("expected rewritten credential path %s", linked)
			}
			info, err := os.Lstat(linked)
			requireNoError(t, err)
			if !info.Mode().IsRegular() {
				t.Error("credential was not dereferenced")
			}
			transferRequireBytes(t, linked, []byte("credential"))
			if tc.linkedKeysTarget != "" && info.Mode().Perm() != 0o600 {
				t.Errorf("dereferenced credential mode = %04o, want 0600", info.Mode().Perm())
			}
			transferRequireBytes(t, filepath.Join(w.bConfig, "ec2/x/key"), []byte("ec2 key"))
			for name, want := range map[string]string{"unknown-user-file": "mine", "config-extra": "extra"} {
				path := filepath.Join(w.bData, name)
				if !transferExists(path) {
					path = filepath.Join(w.bConfig, name)
				}
				transferRequireBytes(t, path, []byte(want))
			}
			if tc.destShared {
				checkSkipped(w.bConfig)
				if transferExists(filepath.Join(w.bConfig, "client-hints.json")) {
					t.Error("published shadow client hints")
				}
			} else if !tc.sourceShared {
				for _, name := range shadows {
					transferRequireBytes(t, filepath.Join(w.bData, name), []byte("shadow"))
				}
			}
		})
	}
}

func TestScanSourceRequiredFileSpellingAndDeletion(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	path := filepath.Join(config, "projects/token")
	transferWrite(t, path, []byte("credential"))
	layout, err := newMigrationSourceLayout(filepath.Join(root, "data"), config, filepath.Join(root, "wiki/index.db"), false)
	requireNoError(t, err)
	scan := func(name string) error {
		layout.RequiredFiles = map[scanKey]struct{}{{TransferScopeConfig, name}: {}}
		_, err := scanSource(context.Background(), &SenderPlan{migrationSourceLayout: layout}, nil)
		return err
	}
	requireNoError(t, scan("projects/token"))
	requireErrorContains(t, scan("Projects/Token"), "Projects/Token")
	requireNoError(t, os.Remove(path))
	requireErrorContains(t, scan("projects/token"), "required migration file missing or not regular")
}

func TestScanSourceRequiresRegularManifestEntry(t *testing.T) {
	root := t.TempDir()
	layout, err := newMigrationSourceLayout(root, root, filepath.Join(root, "sessionwiki/index.db"), false)
	requireNoError(t, err)
	transferWrite(t, filepath.Join(root, "workers/one/token"), []byte("worker"))
	target := filepath.Join(t.TempDir(), "secret")
	transferWrite(t, target, []byte("credential"))
	requireNoError(t, os.Symlink(target, filepath.Join(root, "linked")))

	// The config scan cannot claim worker files. A different spelling of a
	// symlink also leaves it undereferenced, even when Stat reaches the file.
	for _, name := range []string{"workers/one/token", "./linked"} {
		t.Run(name, func(t *testing.T) {
			path := core.PathPush(root, name)
			info, err := os.Stat(path)
			requireNoError(t, err)
			if !info.Mode().IsRegular() {
				t.Fatalf("expected regular source file at %s", path)
			}
			layout.RequiredFiles = map[scanKey]struct{}{{TransferScopeConfig, name}: {}}
			_, err = scanSource(context.Background(), &SenderPlan{migrationSourceLayout: layout}, nil)
			requireErrorContains(t, err, path)
		})
	}
}

func TestMigrationCoincidentRootsRefuseAmbiguousUserFiles(t *testing.T) {
	for _, name := range []string{"ec2", "unknown-user-file", "config.toml", "mj.sqlite3"} {
		t.Run(name, func(t *testing.T) {
			w := newTransferWorld(t)
			w.bConfig = w.bData
			switch name {
			case "ec2":
				transferWrite(t, filepath.Join(w.aData, "ec2/other"), []byte("other"))
			case "config.toml":
				transferWrite(t, filepath.Join(w.aData, name), []byte("other"))
			default:
				transferWrite(t, filepath.Join(w.aConfig, name), []byte("other"))
			}
			result := transferAttempt(t, w, "t1", nil)
			transferRequireContains(t, result.requireFailure(t), name)
			for _, entry := range []string{"api-token", "sessions", "projects", "unknown-user-file", "keys", "ec2", "config.toml", "mj.sqlite3"} {
				if _, err := os.Lstat(filepath.Join(w.bData, entry)); !os.IsNotExist(err) {
					t.Errorf("expected no installed %s, got %v", entry, err)
				}
			}
		})
	}
}

func TestMigrationSharedProfiles(t *testing.T) {
	w := newTransferWorld(t)
	w.aConfig = w.aData
	t.Setenv(core.SessionIndexEnv, filepath.Dir(w.aWiki))
	data := core.DataLayoutAt(w.aData)
	local := func(id string) core.SessionRecord {
		s := transferSession()
		s.ID = id
		s.Target = core.TargetLocatorLocalBare{WorkerRoot: data.WorkerRoot(id)}
		project := filepath.Join(w.aHome, "project")
		s.ProjectDirectory = &project
		return s
	}
	db, err := store.OpenConnection(data.Database())
	requireNoError(t, err)
	one := local("one")
	placement, err := json.Marshal(store.EnvironmentPlacementFromSession(&one))
	requireNoError(t, err)
	_, err = db.Exec("INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('old-env','one','reclaimed',?1)", string(placement))
	requireNoError(t, err)
	_, err = db.Exec("INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id) VALUES ('old-lease','old-env','retained','local-bare',?1,'localhost')", []byte(data.WorkerRoot("retained")))
	requireNoError(t, err)

	config := core.DefaultConfig()
	managed := func(id string) core.HarnessProfile {
		return core.NewHarnessProfile(core.HarnessKindCodex, core.HarnessKindCodex.ManagedProfileHomeIn(w.aConfig, id))
	}
	config.Profiles = map[string]core.HarnessProfile{"login": managed("login")}
	requireNoError(t, config.SaveTo(filepath.Join(w.aConfig, "config.toml")))
	login := filepath.Join("profiles", "login", core.HarnessKindCodex.ProductLeaf(), "auth.json")
	transferWrite(t, filepath.Join(w.aConfig, login), []byte(`{"login":true}`))
	for _, id := range []string{"one", "retained", "late", "unknown"} {
		transferWrite(t, filepath.Join(data.ProfileRoot(id), "marker"), []byte(id))
	}

	pipe := newTransferPipe()
	receiver := spawnTransferReceiver(w.receiver(nil), pipe.receiver)
	defer func() {
		requireNoError(t, pipe.sender.Close())
		requireNoError(t, <-receiver)
	}()
	ctx := context.Background()
	sender := NewSender(w.plan(t), pipe.sender, pipe.writer())
	destination, err := sender.Hello(ctx)
	requireNoError(t, err)
	inspect := func() (MigrationPreflight, error) {
		return InspectPreflight(db, &config, w.aData, w.aConfig, w.aHome, destination.HomeDir, destination, "192.0.2.1", false, func(string) (bool, error) { return false, nil })
	}
	config.Profiles["one"] = managed("one")
	if _, err := inspect(); err == nil || !strings.Contains(err.Error(), filepath.Join("profiles", "one")) {
		t.Errorf("expected refusal naming profiles/one for managed login overlapping worker, got %v", err)
	}
	delete(config.Profiles, "one")
	pre, err := inspect()
	transferDropDatabase(t, db)
	requireNoError(t, err)
	for _, id := range []string{"one", "retained"} {
		path := filepath.Join("profiles", id)
		entries := slices.Concat(pre.DataEntries, pre.ConfigEntries)
		if !slices.ContainsFunc(entries, func(e ClassifiedEntry) bool {
			return e.Path == path && e.Classification.Action == core.MigrateActionKeepWithLocalWorkers && e.SizeBytes == 0
		}) {
			t.Errorf("expected %s kept with local workers at zero bytes, got %+v", path, entries)
		}
	}
	sender.plan.migrationSourceLayout = pre.migrationSourceLayout
	phase, err := sender.Phase1WithHello(ctx, destination)
	requireNoError(t, err)
	raw := filepath.Join(core.DataLayoutAt(w.bData).MigrateStage(), "raw")
	checkAbsent := func(root string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if path := filepath.Join(root, "profiles", id); transferExists(path) {
				t.Errorf("unexpected worker profile %s", path)
			}
		}
	}
	for _, lane := range []string{"config", "data"} {
		checkAbsent(filepath.Join(raw, lane), "one", "retained")
	}
	// This sibling becomes a worker home after its marker was staged.
	if !transferExists(filepath.Join(raw, "config/profiles/late/marker")) {
		t.Error("late marker missing before cutover")
	}
	late := local("late")
	requireNoError(t, store.SaveSessionTo(data.Database(), &late))
	_, err = sender.Phase2(ctx, phase, newTransferHooks(t, w, w.fence("profiles")))
	requireNoError(t, err)
	for _, root := range []string{w.bConfig, w.bData} {
		checkAbsent(root, "one", "retained", "late")
	}
	for _, id := range []string{"one", "retained", "late"} {
		transferRequireBytes(t, filepath.Join(data.ProfileRoot(id), "marker"), []byte(id))
	}
	transferRequireBytes(t, filepath.Join(w.bConfig, login), []byte(`{"login":true}`))
	transferRequireBytes(t, filepath.Join(w.bConfig, "profiles/unknown/marker"), []byte("unknown"))
}
