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
	sender := NewSender(world.plan(), first.sender, first.writer())
	_, err := sender.Phase1(ctx)
	requireNoError(t, err)
	requireNoError(t, first.sender.Close())
	requireNoError(t, <-receiver)
	firstBytes := first.bytes.Load()
	if firstBytes <= 4*1024*1024 {
		t.Fatalf("first run sent %d bytes", firstBytes)
	}
	stage := core.DataLayoutAt(world.bData).MigrateStage()

	// The source moves on: new records, a changed file, a removed file and a
	// new one.
	transferAddNotices(t, aDb, 300, 20)
	transferWrite(t, filepath.Join(world.aData, "tool-details/a/keep.txt"), []byte("keep, changed"))
	requireNoError(t, os.Remove(filepath.Join(world.aData, "tool-details/a/b.bin")))
	transferWrite(t, filepath.Join(world.aData, "tool-details/new.txt"), []byte("new"))

	second := newTransferPipe()
	receiver = spawnTransferReceiver(world.receiver(nil), second.receiver)
	hooks := newTransferHooks(t, world, world.fence("t1"))
	sender = NewSender(world.plan(), second.sender, second.writer())
	phase1, err := sender.Phase1(ctx)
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
	transferRequireEntries(t, hooks.log, []string{"stop", "recheck", "fence", "build", "copy", "activated"})

	// B: the activated store, rewritten, unfenced and writable.
	bDb := core.DataLayoutAt(world.bData).Database()
	transferRequireFence(t, bDb, nil)
	one := transferSession()
	one.ID = "two"
	requireNoError(t, store.SaveSessionTo(bDb, &one))
	b, err := store.OpenConnectionReadOnly(bDb)
	requireNoError(t, err)
	var kind string
	requireNoError(t, b.QueryRow("SELECT kind FROM session_targets WHERE session_id='one'").Scan(&kind))
	if kind != "ssh-host-bare" {
		t.Fatalf("kind = %q, want ssh-host-bare", kind)
	}
	requireNoError(t, b.Close())
	transferRequireNotices(t, bDb, 320)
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
		SchemaVersion:   store.StoreSchemaVersion(),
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

	// A corrupted file.
	corrupt := transferPut(t, TransferScopeData, "bad.bin", data)
	corrupt[len(corrupt)-1].request = RequestPutFileEnd{SHA256: SHA256Hex([]byte("other"))}
	cases := [][]transferRequest{
		append([]transferRequest{transferHello()}, corrupt...),
	}
	// Paths that leave their directory, locks, and what names a store.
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
		{TransferScopeData, "store.json"},
		{TransferScopeData, "postgres/17/PG_VERSION"},
		{TransferScopeStore, "other"},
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
	plan := world.plan()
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
	pipe := newTransferPipe()
	receiver := spawnTransferReceiver(world.receiver(hook), pipe.receiver)
	hooks := newTransferHooks(t, world, world.fence(fence))
	outcome, err := RunMigrationSender(context.Background(), world.plan(), pipe.sender, pipe.writer(), hooks)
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
	rollbackLog := []string{"stop", "recheck", "fence", "build", "copy", "clear", "rollback"}

	// Before the store is loaded.
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStoreLoad))
	transferRequireContains(t, result.requireFailure(t), "injected failure")
	transferRequireEntries(t, result.log, rollbackLog)
	// The source is unfenced.
	transferRequireFence(t, aDb, nil)
	if transferStoreExists(t, world.bData) {
		t.Fatal("the destination store exists")
	}

	// The store is loaded, and nothing it names is there yet.
	result = transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeDependencies))
	result.requireFailure(t)
	want := world.fence("t1")
	transferRequireFence(t, bDb, &want)
	if transferExists(filepath.Join(world.bHome, ".codex-personal")) {
		t.Fatal("the dependencies were published")
	}

	// Everything is published, and the store is still fenced.
	result = transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeActivation))
	result.requireFailure(t)
	transferRequireFence(t, bDb, &want)
	if !transferExists(filepath.Join(world.bHome, ".codex-personal/auth.json")) {
		t.Fatal("the dependencies were not published")
	}
	if !transferExists(filepath.Join(world.bData, "unknown-user-file")) {
		t.Fatal("unknown-user-file was not published")
	}
	// A file removed on the source after the rolled-back attempt must not
	// survive the next attempt.
	requireNoError(t, os.Remove(filepath.Join(world.aData, "unknown-user-file")))

	// So must a record that the rolled-back attempt loaded, and not one that
	// the source wrote since.
	transferAddNotices(t, aDb, 300, 5)

	// A new source fence replaces the rolled-back attempt, which was stale.
	result = transferAttempt(t, world, "t2", transferFailingAt(PublicationStepBeforeActivation))
	result.requireFailure(t)
	want = world.fence("t2")
	transferRequireFence(t, bDb, &want)
	session := transferSession()
	refused := store.SaveSessionTo(bDb, &session)
	if refused == nil {
		t.Fatal("a normal open accepted the fenced store")
	}
	if !strings.Contains(strings.ToLower(refused.Error()), "fence") {
		t.Fatalf("a normal open must refuse the fenced store: %v", refused)
	}

	// Retry under the same fence resumes and activates.
	result = transferAttempt(t, world, "t2", nil)
	result.requireOK(t)
	if result.log[len(result.log)-1] != "activated" {
		t.Fatalf("log = %q", result.log)
	}
	transferRequireFence(t, bDb, nil)
	two := transferSession()
	two.ID = "two"
	requireNoError(t, store.SaveSessionTo(bDb, &two))
	if transferExists(core.DataLayoutAt(world.bData).MigrateStage()) {
		t.Fatal("staging is not removed")
	}
	transferRequireNotices(t, bDb, 305)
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
	return transferRequest{request: RequestStageManifest{Files: true, HashFiles: false}}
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
	if empty.StagedBytesData != 0 || empty.StagedBytesConfig != 0 {
		t.Fatalf("staged bytes = %d %d, want 0 0", empty.StagedBytesData, empty.StagedBytesConfig)
	}
	if transferExists(stage) {
		t.Fatal("hello created staging")
	}
	var oldAck HelloAck
	transferWithoutMember(t, empty, &oldAck, "staged_bytes_data", "staged_bytes_config")
	if oldAck.StagedBytesData != 0 || oldAck.StagedBytesConfig != 0 {
		t.Fatalf("legacy staged bytes = %d %d, want 0 0", oldAck.StagedBytesData, oldAck.StagedBytesConfig)
	}

	data := transferBig(7, 1024*1024+17)
	home := bytes.Repeat([]byte{1}, 123)
	config := bytes.Repeat([]byte{2}, 211)
	copied := bytes.Repeat([]byte{3}, 333)
	requests := []transferRequest{transferHello()}
	requests = append(requests, transferPut(t, TransferScopeData, "nested/data", data)...)
	requests = append(requests, transferPut(t, TransferScopeHome, "profile/token", home)...)
	requests = append(requests, transferPut(t, TransferScopeConfig, "keys/key", config)...)
	requests = append(requests, transferPut(t, TransferScopeStore, storeCopyName, copied)...)
	requests = append(requests, transferDone())
	_, outcome = transferExchange(t, world.receiver(nil), requests)
	requireNoError(t, outcome)
	transferWrite(t, filepath.Join(stage, "rewritten/store"), bytes.Repeat([]byte{4}, 77))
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
	if want := uint64(len(data) + len(home) + len(copied) + 77); ack.StagedBytesData != want {
		t.Fatalf("staged data bytes = %d, want %d", ack.StagedBytesData, want)
	}
	if want := uint64(len(config)); ack.StagedBytesConfig != want {
		t.Fatalf("staged config bytes = %d, want %d", ack.StagedBytesConfig, want)
	}
}

func TestDestinationEntriesThatAlreadyExistAreRefusedAndNeverTouched(t *testing.T) {
	world := newTransferWorld(t)
	// Neither a store nor a config.toml, so only the entry check can refuse.
	transferWrite(t, filepath.Join(world.bData, "sessions/unrelated"), []byte("mine"))
	for _, attempt := range []struct {
		fence string
		hook  PublicationHook
	}{
		{"t1", nil},
		{"t2", transferFailingAt(PublicationStepBeforeStoreLoad)},
	} {
		result := transferAttempt(t, world, attempt.fence, attempt.hook)
		transferRequireContains(t, result.requireFailure(t), "already exists")
		if result.log[len(result.log)-1] != "rollback" {
			t.Fatalf("log = %q", result.log)
		}
		transferRequireBytes(t, filepath.Join(world.bData, "sessions/unrelated"), []byte("mine"))
		if transferStoreExists(t, world.bData) {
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
	sender := NewSender(world.plan(), pipe.sender, pipe.writer())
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
		if step == PublicationStepBeforeStoreLoad && !created.Swap(true) {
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
	want := world.fence("t2")
	transferRequireFence(t, bDb, &want)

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

func TestAnEntryReplacedBySomeoneElseIsNeverDeletedByARetry(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	configToml := filepath.Join(world.bConfig, "config.toml")
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeActivation))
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
	want := world.fence("t1")
	transferRequireFence(t, bDb, &want)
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
		if step == PublicationStepBeforeStoreLoad {
			if err := os.RemoveAll(staged); err != nil {
				return err
			}
			return os.Symlink(outside, staged)
		}
		return nil
	}
	result := transferAttempt(t, world, "t1", swap)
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

func TestAnUnfencedStoreCountsAsActivatedOnlyIfThisPublicationLoadedIt(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	stage := core.DataLayoutAt(world.bData).MigrateStage()

	// Failed before the store was loaded; a client then makes a store of its own.
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeStoreLoad))
	result.requireFailure(t)
	if transferStoreExists(t, world.bData) {
		t.Fatal("the destination store exists")
	}
	theirs := transferSession()
	theirs.ID = "theirs"
	requireNoError(t, store.SaveSessionTo(bDb, &theirs))
	result = transferAttempt(t, world, "t1", nil)
	transferRequireContains(t, result.requireFailure(t), "already has sessions of its own")
	if !transferExists(stage) {
		t.Fatal("staging is not kept")
	}
	connection, err := store.OpenConnectionReadOnly(bDb)
	requireNoError(t, err)
	var ids string
	requireNoError(t, connection.QueryRow("SELECT string_agg(session_id, ',') FROM sessions").Scan(&ids))
	requireNoError(t, connection.Close())
	if ids != "theirs" {
		t.Fatalf("their store has the sessions %q", ids)
	}
}

func TestAnActivationWhoseReplyWasLostIsRecognized(t *testing.T) {
	world := newTransferWorld(t)
	bDb := core.DataLayoutAt(world.bData).Database()
	stage := core.DataLayoutAt(world.bData).MigrateStage()
	result := transferAttempt(t, world, "t1", transferFailingAt(PublicationStepBeforeActivation))
	result.requireFailure(t)
	want := world.fence("t1")
	transferRequireFence(t, bDb, &want)
	requireNoError(t, store.ClearStoreFenceFile(bDb, &want))
	result = transferAttempt(t, world, "t1", nil)
	outcome := result.requireOK(t)
	if result.log[len(result.log)-1] != "activated" {
		t.Fatalf("log = %q", result.log)
	}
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
