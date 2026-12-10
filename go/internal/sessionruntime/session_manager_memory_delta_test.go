// Port of mj-session-runtime/src/session_manager/memory_delta_tests.rs:
// protocol-111 project-memory turn sync against a real worker. A spying relay
// between the daemon-side client and the worker's control socket records every
// request, can change the world at a chosen request, and can cut the
// connection there.

//go:build unix

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// deltaSeen is one request the daemon sent to the worker.
type deltaSeen struct {
	name string
	// digests asked for by a ReadTurnBlobs.
	digests int
	// bytes is the wire size of the request frame.
	bytes int
}

// deltaSpy records the requests and can act on each before it is forwarded.
type deltaSpy struct {
	mu       sync.Mutex
	requests []deltaSeen
	// hook runs before a request is forwarded; returning true cuts the
	// connection.
	hook func(seen deltaSeen) bool
}

func (s *deltaSpy) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.requests))
	for _, seen := range s.requests {
		names = append(names, seen.name)
	}
	return names
}

func (s *deltaSpy) count(name string) int {
	count := 0
	for _, seen := range s.names() {
		if seen == name {
			count++
		}
	}
	return count
}

func (s *deltaSpy) blobReads() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := []int{}
	for _, seen := range s.requests {
		if seen.name == "ReadTurnBlobs" {
			reads = append(reads, seen.digests)
		}
	}
	return reads
}

func (s *deltaSpy) uploadBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, seen := range s.requests {
		if seen.name == "AppendUpload" {
			total += seen.bytes
		}
	}
	return total
}

func (s *deltaSpy) setHook(hook func(seen deltaSeen) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = hook
}

func deltaObserve(request core.RelayRequestEnvelope, bytes int) deltaSeen {
	transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
	if !ok {
		return deltaSeen{name: core.RelayRequestMethodName(request.Request), bytes: bytes}
	}
	seen := deltaSeen{
		name:  strings.TrimPrefix(fmt.Sprintf("%T", transfer.Action), "core.ProjectMemoryTransferAction"),
		bytes: bytes,
	}
	if read, ok := transfer.Action.(core.ProjectMemoryTransferActionReadTurnBlobs); ok {
		seen.digests = len(read.Digests)
	}
	return seen
}

// deltaSpiedClient is a client connection to the worker whose traffic goes
// through spy.
func deltaSpiedClient(t *testing.T, stream net.Conn, spy *deltaSpy) *RelayClient {
	t.Helper()
	controller, near := bufferedDuplex(t)
	go func() {
		defer stream.Close()
		requests := bufio.NewReader(near)
		for {
			line, err := requests.ReadBytes('\n')
			if err != nil {
				return
			}
			var envelope core.RelayRequestEnvelope
			if err := envelope.UnmarshalJSON(line); err != nil {
				t.Errorf("request: %v", err)
				return
			}
			seen := deltaObserve(envelope, len(line))
			spy.mu.Lock()
			spy.requests = append(spy.requests, seen)
			hook := spy.hook
			spy.mu.Unlock()
			if hook != nil && hook(seen) {
				return
			}
			if _, err := stream.Write(line); err != nil {
				return
			}
		}
	}()
	go func() {
		_, _ = io.Copy(near, stream)
		_ = near.Close()
	}()
	return duplexRelayClient(controller, core.LeasedRelaySession)
}

// deltaWorld is a real worker whose replica and baseline hold a base tree, and
// a canonical tree the worker has not seen.
type deltaWorld struct {
	t         *testing.T
	root      string
	replica   string
	canonical string
	daemon    chan error
	stop      context.CancelFunc
}

func deltaText(files ...[2]string) core.ProjectMemorySnapshot {
	tree := core.ProjectMemorySnapshot{Files: map[string]string{}}
	for _, file := range files {
		tree.Files[file[0]] = file[1]
	}
	return tree
}

func deltaCommit(t *testing.T, canonical, session string, tree core.ProjectMemorySnapshot) {
	t.Helper()
	state, err := core.ReadCanonicalState(canonical)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := core.CommitCanonical(canonical, &state, session, &tree, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != core.SwapOutcomeSwapped {
		t.Fatalf("commit outcome: %v", outcome)
	}
}

func newDeltaWorld(t *testing.T, base, canonical core.ProjectMemorySnapshot) *deltaWorld {
	t.Helper()
	directory := writableTempDir(t)
	root := filepath.Join(directory, "worker")
	replica := filepath.Join(directory, "replica")
	baseline := filepath.Join(directory, "baseline")
	canonicalRoot := filepath.Join(directory, "canonical/memory")
	if err := core.RenderMemoryTree(replica, &base, false); err != nil {
		t.Fatal(err)
	}
	if err := core.RenderMemoryTree(baseline, &base, false); err != nil {
		t.Fatal(err)
	}
	deltaCommit(t, canonicalRoot, "seed", canonical)
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationClosed{}); err != nil {
		t.Fatal(err)
	}
	durable.Shutdown()
	launchJSON, err := core.SerdeJSON(map[string]any{
		"session_id": core.LeasedRelaySession, "harness": "codex",
		"harness_home": directory, "bridge_command": "/usr/bin/false",
		"bridge_args": []any{}, "environment": map[string]any{}, "cwd": directory,
		"execution_policy": true,
		"project_memory": map[string]any{
			"project_key": "project", "root": replica, "baseline_root": baseline,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(launchJSON, &config); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	world := &deltaWorld{
		t: t, root: root, replica: replica, canonical: canonicalRoot,
		daemon: make(chan error, 1), stop: stop,
	}
	go func() { world.daemon <- worker.RunDaemon(ctx, root, config) }()
	t.Cleanup(func() {
		stop()
		if err := <-world.daemon; err != nil {
			t.Errorf("real worker: %v", err)
		}
	})
	return world
}

func (w *deltaWorld) connect(spy *deltaSpy) *RelayClient {
	w.t.Helper()
	socket := filepath.Join(w.root, "control.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		stream, err := net.Dial("unix", socket)
		if err == nil {
			return deltaSpiedClient(w.t, stream, spy)
		}
		select {
		case result := <-w.daemon:
			w.daemon <- result
			w.t.Fatalf("real worker exited before accepting: %v", result)
		default:
		}
		if time.Now().After(deadline) {
			w.t.Fatal("the real worker never accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (w *deltaWorld) editReplica(path, content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.replica, strings.TrimPrefix(path, "/")), []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *deltaWorld) replicaTree() core.ProjectMemorySnapshot {
	w.t.Helper()
	memory := core.NewProjectMemoryStore(w.replica)
	tree, err := memory.Snapshot()
	if err != nil {
		w.t.Fatal(err)
	}
	return tree
}

func (w *deltaWorld) canonicalState() core.CanonicalMemory {
	w.t.Helper()
	state, err := core.ReadCanonicalState(w.canonical)
	if err != nil {
		w.t.Fatal(err)
	}
	return state
}

func (w *deltaWorld) sync(client *RelayClient) (bool, error) {
	target := sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: w.canonical,
		Relay:         core.NewCommandSpec("unused", []string{"unused"}),
	}
	config := core.DefaultConfig()
	return SyncTurnProjectMemory(context.Background(), client, &target, core.LeasedRelaySession, &config)
}

func (w *deltaWorld) mustSync(client *RelayClient) {
	w.t.Helper()
	completed, err := w.sync(client)
	if err != nil || !completed {
		w.t.Fatalf("sync: %v, %v", completed, err)
	}
}

// deltaNotes is count files of about kilobytes KiB each, distinct and
// compressible.
func deltaNotes(count, kilobytes int) map[string]string {
	files := map[string]string{}
	for index := range count {
		files[fmt.Sprintf("/note-%02d.md", index)] = strings.Repeat(
			fmt.Sprintf("note %d line of memory text\n", index), kilobytes*1024/32)
	}
	return files
}

func deltaNames(spy *deltaSpy) []string {
	var names []string
	for _, name := range spy.names() {
		if len(names) == 0 || names[len(names)-1] != name {
			names = append(names, name)
		}
	}
	return names
}

// A pure pull sends no worker content, and the agent hears exactly what
// changed.
func deltaPurePull(t *testing.T, notice bool) {
	base := core.ProjectMemorySnapshot{Files: deltaNotes(60, 4)}
	encoded, err := core.SerdeJSON(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 200*1024 {
		t.Fatal("the tree must dwarf any delta")
	}
	canonical := core.ProjectMemorySnapshot{Files: map[string]string{}}
	for path, content := range base.Files {
		canonical.Files[path] = content
	}
	canonical.Files["/note-07.md"] = strings.Repeat("edited on canonical\n", 40)
	delete(canonical.Files, "/note-08.md")
	canonical.Files["/added.md"] = strings.Repeat("added on canonical\n", 40)
	world := newDeltaWorld(t, base, canonical)
	spy := &deltaSpy{}
	client := world.connect(spy)
	world.mustSync(client)

	requireEqual(t, canonical, world.replicaTree(), "replica")
	requireEqual(t, canonical, world.canonicalState().Tree, "canonical")
	if spy.count("ReadTurnBlobs") != 0 {
		t.Fatalf("blobs were read: %v", deltaNames(spy))
	}
	requireEqual(t, 1, spy.count("BeginTurnManifest"), "manifests")
	requireEqual(t, 0, spy.count("BeginTurnSnapshot"), "snapshots")
	// Two new contents cross; the sixty untouched files do not.
	if spy.uploadBytes() >= 8*1024 {
		t.Fatalf("a delta of two small notes uploaded %d bytes", spy.uploadBytes())
	}
	if notice {
		notices, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, 1, len(notices), "notices")
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(notices[0].EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		requireEqual(t, core.MailboxEventBody(core.MailboxEventBodyPlainText{
			Text: "Project memory changed. Reread MEMORY.md and the affected notes. Added added.md. Updated note-07.md. Removed note-08.md.",
		}), event.Body, "notice")
	}
	// An in-sync worker is a completed sync.
	world.mustSync(client)
	requireEqual(t, 0, spy.count("ReadTurnBlobs"), "blob reads")
}

// The worker edits one file while canonical changed five others: only the
// edit is read from the worker.
func deltaDirtyPushWithUnrelatedCanonicalEdits(t *testing.T) {
	base := core.ProjectMemorySnapshot{Files: deltaNotes(10, 32)}
	canonical := core.ProjectMemorySnapshot{Files: map[string]string{}}
	for path, content := range base.Files {
		canonical.Files[path] = content
	}
	for index := range 5 {
		canonical.Files[fmt.Sprintf("/note-%02d.md", index)] = strings.Repeat(fmt.Sprintf("canonical rewrite %d\n", index), 1500)
	}
	world := newDeltaWorld(t, base, canonical)
	world.editReplica("/note-09.md", "worker rewrite\n")
	spy := &deltaSpy{}
	client := world.connect(spy)
	world.mustSync(client)

	expected := core.ProjectMemorySnapshot{Files: map[string]string{}}
	for path, content := range canonical.Files {
		expected.Files[path] = content
	}
	expected.Files["/note-09.md"] = "worker rewrite\n"
	requireEqual(t, expected, world.canonicalState().Tree, "canonical")
	requireEqual(t, expected, world.replicaTree(), "replica")
	requireEqual(t, []int{1}, spy.blobReads(), fmt.Sprint(deltaNames(spy)))
}

// Canonical changes the same file while the daemon reads the worker's edit:
// the compare-and-swap retries, asks only for the base it now needs, and
// merges all three versions.
func deltaCasRetryFetchesTheNewlyNeededBase(t *testing.T) {
	base := deltaText([2]string{"/shared.md", "one\ntwo\nthree\n"})
	world := newDeltaWorld(t, base, base)
	world.editReplica("/shared.md", "ONE\ntwo\nthree\n")
	spy := &deltaSpy{}
	raced := false
	spy.setHook(func(seen deltaSeen) bool {
		if seen.name == "ReadTurnBlobs" && !raced {
			raced = true
			deltaCommit(t, world.canonical, "other", deltaText([2]string{"/shared.md", "one\ntwo\nTHREE\n"}))
		}
		return false
	})
	client := world.connect(spy)
	world.mustSync(client)

	merged := deltaText([2]string{"/shared.md", "ONE\ntwo\nTHREE\n"})
	requireEqual(t, merged, world.canonicalState().Tree, "canonical")
	requireEqual(t, merged, world.replicaTree(), "replica")
	// First the replica's text, then only the base that the race made needed.
	requireEqual(t, []int{1, 1}, spy.blobReads(), fmt.Sprint(deltaNames(spy)))
}

// An edit lands on the replica while its delivery is in flight: the worker
// reports Dirty and one more round carries that edit.
func deltaDirtyDeliveryRunsOneMoreRound(t *testing.T) {
	base := deltaText([2]string{"/a.md", "a\n"}, [2]string{"/b.md", "b\n"})
	canonical := deltaText([2]string{"/a.md", "a from canonical\n"}, [2]string{"/b.md", "b\n"})
	world := newDeltaWorld(t, base, canonical)
	spy := &deltaSpy{}
	edited := false
	spy.setHook(func(seen deltaSeen) bool {
		if seen.name == "BeginUpload" && !edited {
			edited = true
			if err := os.WriteFile(filepath.Join(world.replica, "b.md"), []byte("b edited mid-delivery\n"), 0o644); err != nil {
				t.Error(err)
			}
		}
		return false
	})
	client := world.connect(spy)
	world.mustSync(client)

	requireEqual(t, 2, spy.count("BeginTurnManifest"), fmt.Sprint(deltaNames(spy)))
	expected := deltaText([2]string{"/a.md", "a from canonical\n"}, [2]string{"/b.md", "b edited mid-delivery\n"})
	requireEqual(t, expected, world.replicaTree(), "replica")
	requireEqual(t, expected, world.canonicalState().Tree, "canonical")
}

// The connection dies after canonical recorded the handout but before the
// worker applied it: the next sync finishes the delivery from the record.
func deltaInterruptedDeliveryIsRecoveredByTheNextSync(t *testing.T) {
	base := deltaText([2]string{"/a.md", "a\n"}, [2]string{"/b.md", "b\n"})
	canonical := deltaText([2]string{"/a.md", "a from canonical\n"}, [2]string{"/b.md", "b\n"})
	world := newDeltaWorld(t, base, canonical)
	world.editReplica("/b.md", "b local\n")
	spy := &deltaSpy{}
	spy.setHook(func(seen deltaSeen) bool { return seen.name == "BeginUpload" })
	client := world.connect(spy)
	if _, err := world.sync(client); err == nil {
		t.Fatal("the cut connection must fail the sync")
	}
	client.Close()
	state := world.canonicalState()
	if _, ok := state.Absorbed[core.LeasedRelaySession]; !ok {
		t.Fatal("canonical recorded the handout")
	}
	merged := deltaText([2]string{"/a.md", "a from canonical\n"}, [2]string{"/b.md", "b local\n"})
	requireEqual(t, merged, state.Tree, "canonical")
	// Not yet applied.
	requireEqual(t, "a\n", world.replicaTree().Files["/a.md"], "replica")

	again := &deltaSpy{}
	client = world.connect(again)
	world.mustSync(client)
	requireEqual(t, merged, world.replicaTree(), "replica")
	requireEqual(t, merged, world.canonicalState().Tree, "canonical")
	requireEqual(t, 0, again.count("ReadTurnBlobs"), fmt.Sprint(deltaNames(again)))
}

func TestDeltaTurnSyncAgainstARealWorker(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_DELTA_TURN_SYNC_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	deltaPurePull(t, true)
	deltaDirtyPushWithUnrelatedCanonicalEdits(t)
	deltaCasRetryFetchesTheNewlyNeededBase(t)
	deltaDirtyDeliveryRunsOneMoreRound(t)
	deltaInterruptedDeliveryIsRecoveredByTheNextSync(t)
}
