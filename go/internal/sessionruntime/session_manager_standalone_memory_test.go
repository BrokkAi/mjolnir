// Port of the project-memory and standalone-connection tests of
// mj-session-runtime/src/session_manager/tests.rs that exercise standalone.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// replicaWorker is a worker whose replica and baseline are project-memory
// stores on disk.
type replicaWorker struct {
	replica  core.ProjectMemoryStore
	baseline core.ProjectMemoryStore
	replace  bool
}

func (w *replicaWorker) SupportsReplace() bool { return w.replace }

func (w *replicaWorker) ReplaceTree(_ context.Context, expected core.TreeVersion, tree core.ProjectMemorySnapshot) (core.ReplicaReplaceOutcome, error) {
	current, err := w.replica.Snapshot()
	if err != nil {
		return "", err
	}
	if current.Version() != expected {
		return core.ReplicaReplaceOutcomeReplicaChanged, nil
	}
	if _, err := w.replica.ReplaceTree(&tree); err != nil {
		return "", err
	}
	if _, err := w.baseline.ReplaceTree(&tree); err != nil {
		return "", err
	}
	return core.ReplicaReplaceOutcomeReplaced, nil
}

func (w *replicaWorker) InstallAdditive(_ context.Context, tree core.ProjectMemorySnapshot) error {
	if _, err := w.replica.InstallSnapshot(&tree); err != nil {
		return err
	}
	_, err := w.baseline.InstallSnapshot(&tree)
	return err
}

func TestProjectMemoryInstallQueuesOnlyReplicaChanges(t *testing.T) {
	const child = "MJ_TEST_PROJECT_MEMORY_NOTICE_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestProjectMemoryInstallQueuesOnlyReplicaChanges")).
			Env(child, "1").
			IsolatedStore(writableTempDir(t)).
			Run(t)
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()

	root := writableTempDir(t)
	worker := &replicaWorker{
		replica:  core.NewProjectMemoryStore(filepath.Join(root, "replica")),
		baseline: core.NewProjectMemoryStore(filepath.Join(root, "baseline")),
		replace:  true,
	}
	canonicalRoot := filepath.Join(root, "canonical")
	baseline := pmSnapshot("/bar.md", "base\n", "/old.md", "old\n")
	replica := pmSnapshot("/bar.md", "local\n", "/old.md", "old\n")
	canonical := pmSnapshot("/foo.md", "new\n", "/bar.md", "canonical\n")
	empty := core.ProjectMemorySnapshot{}
	if outcome, err := core.SwapCanonical(canonicalRoot, empty.Version(), &canonical); err != nil || outcome != core.SwapOutcomeSwapped {
		t.Fatalf("initial swap: %v, %v", outcome, err)
	}
	merged, err := MergeAndSwapCanonical(ctx, canonicalRoot, &baseline, &replica, staticOutput("local and canonical\n"))
	if err != nil {
		t.Fatal(err)
	}
	sync := pmSwapped(t, merged)

	install := func(worker *replicaWorker, baseline *core.ProjectMemorySnapshot, replica *core.ProjectMemorySnapshot, sync CanonicalSync) {
		t.Helper()
		if err := installProjectMemoryAndNotify(ctx, worker, core.LeasedRelaySession, baseline, replica, sync); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() []store.MailboxOutboxEntry {
		t.Helper()
		entries, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	replaceReplica := func(tree *core.ProjectMemorySnapshot) {
		t.Helper()
		if _, err := worker.replica.ReplaceTree(tree); err != nil {
			t.Fatal(err)
		}
	}
	snapshotOf := func(store *core.ProjectMemoryStore) core.ProjectMemorySnapshot {
		t.Helper()
		snapshot, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}

	replaceReplica(&replica)
	unchanged := sync
	unchanged.Tree = core.ProjectMemorySnapshot{Files: cloneFiles(replica.Files)}
	install(worker, &replica, &replica, unchanged)
	install(worker, &baseline, &replica, unchanged)
	pmEqualTrees(t, snapshotOf(&worker.baseline), replica)
	concurrent := pmSnapshot("/bar.md", "concurrent\n", "/old.md", "old\n")
	replaceReplica(&concurrent)
	install(worker, &baseline, &replica, sync)
	pmEqualTrees(t, snapshotOf(&worker.replica), concurrent)
	if got := pending(); len(got) != 0 {
		t.Fatalf("pending notices %v", got)
	}

	for range 2 {
		replaceReplica(&replica)
		install(worker, &baseline, &replica, sync)
		pmEqualTrees(t, snapshotOf(&worker.replica), sync.Tree)
	}
	replaced := core.ProjectMemorySnapshot{Files: cloneFiles(sync.Tree.Files)}
	worker.replace = false
	replaceReplica(&replica)
	install(worker, &baseline, &replica, sync)
	additive := snapshotOf(&worker.replica)
	if got := additive.Files["/old.md"]; got != "old\n" {
		t.Fatalf("additive /old.md %q", got)
	}

	entries := pending()
	if len(entries) != 3 {
		t.Fatalf("pending notices %d, want 3", len(entries))
	}
	replacedPrefix := fmt.Sprintf("project-memory:%s:%s:%s:", core.LeasedRelaySession, string(replica.Version()), string(replaced.Version()))
	additivePrefix := fmt.Sprintf("project-memory:%s:%s:%s:", core.LeasedRelaySession, string(replica.Version()), string(additive.Version()))
	var replacedEntries, additiveEntries []store.MailboxOutboxEntry
	for _, entry := range entries {
		if strings.HasPrefix(entry.EventKey, replacedPrefix) {
			replacedEntries = append(replacedEntries, entry)
		}
		if strings.HasPrefix(entry.EventKey, additivePrefix) {
			additiveEntries = append(additiveEntries, entry)
		}
	}
	if len(replacedEntries) != 2 {
		t.Fatalf("replaced notices %d, want 2", len(replacedEntries))
	}
	if replacedEntries[0].EventKey == replacedEntries[1].EventKey {
		t.Fatalf("two installations share the key %q", replacedEntries[0].EventKey)
	}
	if len(additiveEntries) != 1 {
		t.Fatalf("additive notices %d, want 1", len(additiveEntries))
	}
	for _, expected := range []struct {
		entry   store.MailboxOutboxEntry
		removed string
	}{
		{replacedEntries[0], " Removed old.md."},
		{replacedEntries[1], " Removed old.md."},
		{additiveEntries[0], ""},
	} {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(expected.entry.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if expected.entry.TargetSessionID != core.LeasedRelaySession {
			t.Fatalf("target %q", expected.entry.TargetSessionID)
		}
		if event.Key != expected.entry.EventKey {
			t.Fatalf("event key %q, entry key %q", event.Key, expected.entry.EventKey)
		}
		if event.Source != "project-memory" {
			t.Fatalf("source %q", event.Source)
		}
		if event.Wake || expected.entry.Unpark {
			t.Fatalf("wake %v unpark %v", event.Wake, expected.entry.Unpark)
		}
		want := core.MailboxEventBodyPlainText{Text: "Project memory changed. Reread MEMORY.md and the affected notes. Added foo.md. Updated bar.md (overlapping edits merged)." + expected.removed}
		if event.Body != core.MailboxEventBody(want) {
			t.Fatalf("body %#v, want %#v", event.Body, want)
		}
	}
}

func cloneFiles(files map[string]string) map[string]string {
	cloned := make(map[string]string, len(files))
	for path, content := range files {
		cloned[path] = content
	}
	return cloned
}

func TestRelayAttachDoesNotProbeOrInstallProjectMemory(t *testing.T) {
	const child = "MJ_TEST_EXPLICIT_MEMORY_SYNC_CHILD"
	protocolText, isChild := os.LookupEnv(child)
	if !isChild {
		for _, protocol := range []int{58, 59} {
			targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestRelayAttachDoesNotProbeOrInstallProjectMemory")).
				Env(child, strconv.Itoa(protocol)).
				IsolatedStore(writableTempDir(t)).
				Run(t)
		}
		return
	}
	ctx := context.Background()
	// Alone in this child process, so it installs the one writer.
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relayRoot := writableTempDir(t)
	protocol, err := strconv.ParseUint(protocolText, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayRoot, "memory-sync-protocol"), []byte(protocolText), 0o600); err != nil {
		t.Fatal(err)
	}
	canonical := writableTempDir(t)
	smRemoveTempDirsAfterRelayProxies(t)
	target := LeasedRelayTarget(relayRoot)
	target.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{CanonicalRoot: canonical, Relay: target.Spec}

	connection, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatalf("relay attach must not depend on its memory endpoint: %v", err)
	}
	defer connection.Close()
	if connection.ProjectMemory == nil {
		t.Fatal("attach must leave memory pending for an explicit checkpoint sync")
	}

	if _, err := connection.Sync(ctx); err != nil {
		t.Fatalf("ordinary polling must not probe memory: %v", err)
	}
	requestLog := func() string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, method := range strings.Split(requestLog(), "\n") {
		if strings.Contains(method, "project_memory") {
			t.Fatalf("ordinary polling probed memory: %s", requestLog())
		}
	}

	config := core.DefaultConfig()
	result := connection.SyncProjectMemory(ctx, &target.Spec, &config)
	if protocol == 58 {
		if result != nil {
			t.Fatalf("an explicit sync may detect a legacy memory endpoint: %v", result)
		}
		if connection.ProjectMemory != nil {
			t.Fatal("legacy absent endpoint was disabled")
		}
		return
	}
	var rejected *RelayRejected
	if !errors.As(result, &rejected) {
		t.Fatalf("new transfer failures must remain visible: %v", result)
	}
	if rejected.Err.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("rejection code %v", rejected.Err.Code)
	}
	if connection.ProjectMemory == nil {
		t.Fatal("new transfer error must not disable memory")
	}
	var memoryMethods []string
	for _, method := range strings.Split(requestLog(), "\n") {
		if strings.Contains(method, "project_memory") {
			memoryMethods = append(memoryMethods, method)
		}
	}
	if len(memoryMethods) != 1 || memoryMethods[0] != "project_memory_transfer" {
		t.Fatalf("memory requests %v, want [project_memory_transfer]", memoryMethods)
	}

	// Hard-won: #1580: closing an abandoned memory connection panicked the checkpoint
	if err := os.WriteFile(filepath.Join(relayRoot, "drop-project-memory"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := connection.SyncProjectMemory(ctx, &target.Spec, &config); err == nil {
		t.Fatal("a memory connection lost mid-transfer is reported")
	}
	if connection.ProjectMemory == nil {
		t.Fatal("a lost memory connection must not disable memory")
	}
}
