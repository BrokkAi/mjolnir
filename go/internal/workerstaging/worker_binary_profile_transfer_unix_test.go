// Port of the tests of mj-worker-staging/src/worker_binary/profile_transfer.rs
// (`#[cfg(all(test, unix))] mod tests`).

//go:build unix

package workerstaging

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// profileHold pauses a receiver's input once its offer is complete, until
// release (Rust's Hold).
type profileHold struct {
	reached chan<- struct{}
	release <-chan struct{}
}

// profileTestReceiver is Rust's LocalReceiver: it runs the receiver an SSH
// command names as a local process with HOME at home, and records each
// batch it was sent.
type profileTestReceiver struct {
	core.CommandExecutorDefaults
	home    string
	mu      sync.Mutex
	batches [][]byte
	hold    *profileHold
	// pid is where the receiver records its process id; empty for none.
	pid string
	// nofile is the receiver's soft descriptor limit; 0 for the inherited
	// one.
	nofile uint32
	// env is set in the receiver's environment.
	env map[string]string
}

func newProfileTestReceiver(home string) *profileTestReceiver {
	return &profileTestReceiver{home: home}
}

func (r *profileTestReceiver) recordedBatches() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.batches)
}

// claimedObjects is the objects each batch carried, by key.
func (r *profileTestReceiver) claimedObjects(t *testing.T) []map[string]struct{} {
	t.Helper()
	var claimed []map[string]struct{}
	for _, batch := range r.recordedBatches() {
		// A support probe sends no input.
		if len(batch) == 0 {
			continue
		}
		objects := map[string]struct{}{}
		data := bytes.Index(batch, []byte("\n\n")) + 2
		if data == len(batch) {
			claimed = append(claimed, objects)
			continue
		}
		decompressed, err := gzip.NewReader(bytes.NewReader(batch[data:]))
		storeMust(t, err)
		archive := tar.NewReader(decompressed)
		for {
			header, err := archive.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			storeMust(t, err)
			if key, ok := pathStripPrefix(header.Name, "objects"); ok {
				objects[key] = struct{}{}
			}
		}
		claimed = append(claimed, objects)
	}
	return claimed
}

func (r *profileTestReceiver) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (r *profileTestReceiver) CancellationRequestedWithoutDeadline() bool { return false }

func (r *profileTestReceiver) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, bytes.NewReader(nil))
}

func (r *profileTestReceiver) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

func (r *profileTestReceiver) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

func (r *profileTestReceiver) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

func (r *profileTestReceiver) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, input)
}

// profileRecord records what a receiver read, holding it once the offer is
// complete.
type profileRecord struct {
	input io.Reader
	bytes []byte
	hold  *profileHold
}

func (r *profileRecord) Read(buffer []byte) (int, error) {
	count, err := r.input.Read(buffer)
	if bytes.HasSuffix(r.bytes, []byte("\n\n")) && count > 0 && r.hold != nil {
		hold := r.hold
		r.hold = nil
		hold.reached <- struct{}{}
		select {
		case <-hold.release:
		case <-time.After(15 * time.Second):
			panic("the held receiver was never released")
		}
	}
	r.bytes = append(r.bytes, buffer[:count]...)
	return count, err
}

func (r *profileTestReceiver) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	local := *command
	script := command.Args[len(command.Args)-1]
	var args []string
	if r.pid != "" {
		script = fmt.Sprintf("printf '%%s\\n' \"$$\" > \"$1\"; exec %s", script)
		args = append(args, "test-receiver", r.pid)
	}
	if r.nofile != 0 {
		script = fmt.Sprintf("ulimit -Sn %d || exit; %s", r.nofile, script)
	}
	local.Args = append([]string{"-c", script}, args...)
	local.Program = "sh"
	local.SSHSession = nil
	local.SSHDestination = nil
	cwd := r.home
	local.Cwd = &cwd
	local.Env = maps.Clone(command.Env)
	if local.Env == nil {
		local.Env = map[string]string{}
	}
	local.Env["HOME"] = r.home
	for name, value := range r.env {
		local.Env[name] = value
	}
	var hold *profileHold
	// A support probe is not the transfer a test holds.
	if command.Purpose != "check negotiated profile receiver support" {
		r.mu.Lock()
		hold = r.hold
		r.hold = nil
		r.mu.Unlock()
	}
	record := &profileRecord{input: input, hold: hold}
	output, err := core.ProcessExecutor{}.ExecuteWithStdin(&local, record)
	r.mu.Lock()
	r.batches = append(r.batches, record.bytes)
	r.mu.Unlock()
	return output, err
}

func profileTestUpload(executor *profileTestReceiver, ssh *core.SshTarget, source, destination string, sharedPaths []string) error {
	manifest, err := ProfileContentManifestFromStaged(source, sharedPaths)
	if err != nil {
		return err
	}
	return transfer(executor, ssh, manifest, &destination)
}

func profileTestSSH() *core.SshTarget {
	return &core.SshTarget{Destination: "unused", SSHArgs: []string{}}
}

func profileTestDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return core.LowerHex(sum[:])
}

// profileTestSet is a set of object keys.
func profileTestSet(keys ...string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

func profileTestSetsEqual(left, right []map[string]struct{}) bool {
	return slices.EqualFunc(left, right, func(a, b map[string]struct{}) bool { return maps.Equal(a, b) })
}

// profileTestFlatten is every key of every batch, batch by batch in key
// order.
func profileTestFlatten(sets []map[string]struct{}) []string {
	var keys []string
	for _, set := range sets {
		keys = append(keys, slices.Sorted(maps.Keys(set))...)
	}
	return keys
}

func profileTestWaitFor(condition func() bool) bool {
	start := time.Now()
	for !condition() && time.Since(start) < 10*time.Second {
		time.Sleep(10 * time.Millisecond)
	}
	return condition()
}

func TestOverlappingProfileOffersShareClaimsAndRecoverADeadSender(t *testing.T) {
	home := t.TempDir()
	first := filepath.Join(home, "first")
	second := filepath.Join(home, "second")
	storeMust(t, os.Mkdir(first, 0o777))
	storeMust(t, os.Mkdir(second, 0o777))
	for _, profile := range []struct{ path, unique string }{{first, "only first"}, {second, "only second"}} {
		storeMust(t, os.WriteFile(filepath.Join(profile.path, "common"), []byte("both profiles"), 0o666))
		storeMust(t, os.WriteFile(filepath.Join(profile.path, "unique"), []byte(profile.unique), 0o666))
	}
	roots := []string{"common", "unique", "recover"}
	var firstDone, secondDone atomic.Bool
	owner := newProfileTestReceiver(home)
	contender := newProfileTestReceiver(home)
	reached := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	owner.hold = &profileHold{reached: reached, release: release}
	var group sync.WaitGroup
	group.Go(func() {
		if err := profileTestUpload(owner, profileTestSSH(), first, "first-out", roots); err != nil {
			t.Error(err)
		}
		firstDone.Store(true)
	})
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the owner never sent its batch")
	}
	group.Go(func() {
		if err := profileTestUpload(contender, profileTestSSH(), second, "second-out", roots); err != nil {
			t.Error(err)
		}
		secondDone.Store(true)
	})
	disjoint := filepath.Join(home, profileContentStore, profileTestDigest([]byte("only second")))
	if !profileTestWaitFor(func() bool { return storeExists(disjoint) }) {
		t.Error("the contender did not publish its own object")
	}
	if firstDone.Load() {
		t.Error("the held owner finished")
	}
	if secondDone.Load() {
		t.Error("the contender finished before the shared object was published")
	}
	release <- struct{}{}
	group.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if got := storeRead(t, filepath.Join(home, "second-out/common")); string(got) != "both profiles" {
		t.Fatalf("second-out/common = %q", got)
	}
	if got := owner.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{
		profileTestSet(profileTestDigest([]byte("both profiles")), profileTestDigest([]byte("only first"))),
	}) {
		t.Fatalf("owner claimed %v", got)
	}
	if got := profileTestFlatten(contender.claimedObjects(t)); !slices.Equal(got, []string{profileTestDigest([]byte("only second"))}) {
		t.Fatalf("contender claimed %v", got)
	}

	storeMust(t, os.WriteFile(filepath.Join(first, "recover"), []byte("dead owner bytes"), 0o666))
	pid := filepath.Join(home, "receiver.pid")
	failed := newProfileTestReceiver(home)
	failed.pid = pid
	reached = make(chan struct{}, 1)
	release = make(chan struct{}, 1)
	failed.hold = &profileHold{reached: reached, release: release}
	original := make(chan error, 1)
	go func() { original <- profileTestUpload(failed, profileTestSSH(), first, "dead-out", roots) }()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the doomed sender never sent its batch")
	}
	recorded := strings.TrimSpace(string(storeRead(t, pid)))
	_, err := targets.ExecuteChecked(core.ProcessExecutor{}, core.NewCommandSpec("kill", []string{"-KILL", recorded}))
	storeMust(t, err)
	release <- struct{}{}
	if err := <-original; err == nil {
		t.Fatal("the killed receiver's transfer succeeded")
	}
	manifest, err := ProfileContentManifestFromStaged(first, roots)
	storeMust(t, err)
	recoverKey := profileTestDigest([]byte("dead owner bytes"))
	storePath := filepath.Join(home, profileContentStore)
	abandonedClaim := filepath.Join(storePath, ".stage-negotiated/claims", recoverKey)
	abandoned := storeInode(t, abandonedClaim)

	// Start two receivers against the same dead claim and hold whichever
	// receives it before any bytes are published. The other receiver must
	// observe the fresh link as busy while the winner still owns it.
	contenders := []*profileTestReceiver{newProfileTestReceiver(home), newProfileTestReceiver(home)}
	reached = make(chan struct{}, len(contenders))
	var releases []chan struct{}
	for _, receiver := range contenders {
		release := make(chan struct{}, 1)
		receiver.hold = &profileHold{reached: reached, release: release}
		releases = append(releases, release)
	}
	for _, receiver := range contenders {
		group.Go(func() {
			if err := transfer(receiver, profileTestSSH(), manifest, nil); err != nil {
				t.Error(err)
			}
		})
	}
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("no contender received the dead claim")
	}
	anyBatch := func() bool {
		return slices.ContainsFunc(contenders, func(receiver *profileTestReceiver) bool {
			return len(receiver.recordedBatches()) != 0
		})
	}
	if !profileTestWaitFor(anyBatch) {
		t.Error("the busy contender never finished a negotiation")
	}
	if storeExists(filepath.Join(storePath, recoverKey)) {
		t.Error("the object was published while its owner was held")
	}
	if storeInode(t, abandonedClaim) == abandoned {
		t.Error("the dead claim was not taken over")
	}
	for _, release := range releases {
		// The receiver that got only a busy reply dropped its hold.
		release <- struct{}{}
	}
	group.Wait()
	if t.Failed() {
		t.FailNow()
	}
	var recovered []string
	for _, receiver := range contenders {
		recovered = append(recovered, profileTestFlatten(receiver.claimedObjects(t))...)
	}
	if !slices.Equal(recovered, []string{recoverKey}) {
		t.Fatalf("recovered %v", recovered)
	}
	if got := storeRead(t, filepath.Join(storePath, recoverKey)); string(got) != "dead owner bytes" {
		t.Fatalf("recovered object = %q", got)
	}
	if storeExists(abandonedClaim) {
		t.Fatal("the dead claim survived its recovery")
	}
}

// Hard-won: c4831a676: cold EC2 receivers exhausted 1,024 file descriptors holding one lock per object.
func TestColdProfileClaimsMoreObjectsThanTheReceiverDescriptorLimit(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "source")
	objects := filepath.Join(source, "rules")
	storeMust(t, os.MkdirAll(objects, 0o777))
	const limit = uint32(1024)
	expected := map[string]struct{}{}
	for index := range limit + 128 {
		body := binary.LittleEndian.AppendUint32(nil, index)
		storeMust(t, os.WriteFile(filepath.Join(objects, strconv.FormatUint(uint64(index), 10)), body, 0o666))
		expected[profileTestDigest(body)] = struct{}{}
	}
	receiver := newProfileTestReceiver(home)
	receiver.nofile = limit
	roots := SharedProfilePaths(core.HarnessKindCodex)
	manifest, err := ProfileContentManifestFromStaged(source, roots)
	storeMust(t, err)

	storeMust(t, transfer(receiver, profileTestSSH(), manifest, nil))
	storeMust(t, transfer(receiver, profileTestSSH(), manifest, nil))

	storePath := filepath.Join(home, profileContentStore)
	if got := receiver.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{expected, {}}) {
		t.Fatalf("claimed %d batches, want every object once", len(got))
	}
	claims, err := os.ReadDir(filepath.Join(storePath, ".stage-negotiated/claims"))
	storeMust(t, err)
	if len(claims) != 0 {
		t.Fatalf("%d claims remain", len(claims))
	}
}

func TestNegotiatedProfileStreamSendsLargeReplicaOnceAndKeepsTokensPrivate(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "source")
	storeMust(t, os.MkdirAll(filepath.Join(source, "replica"), 0o777))
	storeMust(t, os.MkdirAll(filepath.Join(source, "baseline"), 0o777))
	body := make([]byte, 96*1024+17)
	_, err := rand.Read(body)
	storeMust(t, err)
	storeMust(t, os.WriteFile(filepath.Join(source, "replica/topic"), body, 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "baseline/topic"), body, 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "auth.json"), []byte("a private login"), 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "settings.json"), []byte(`{"enabled":true}`), 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "config.toml"),
		[]byte("experimental_bearer_token = 'a literal secret'"), 0o666))
	receiver := newProfileTestReceiver(home)
	roots := []string{"replica", "baseline"}
	manifest, err := ProfileContentManifestFromStaged(source, roots)
	storeMust(t, err)
	storeMust(t, transfer(receiver, profileTestSSH(), manifest, nil))
	if storeExists(filepath.Join(home, "warm")) {
		t.Fatal("a prewarm materialized the profile")
	}
	storeMust(t, profileTestUpload(receiver, profileTestSSH(), source, "warm", roots))
	if got := receiver.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{
		profileTestSet(profileTestDigest(body)), {},
	}) {
		t.Fatalf("claimed %v", got)
	}
	if size := len(receiver.recordedBatches()[0]); size <= 64*1024 {
		t.Fatalf("the first batch carried only %d bytes", size)
	}
	for _, file := range []string{"baseline/topic", "replica/topic", "auth.json", "config.toml", "settings.json"} {
		if !bytes.Equal(storeRead(t, filepath.Join(home, "warm", file)), storeRead(t, filepath.Join(source, file))) {
			t.Fatalf("warm/%s differs from the stage", file)
		}
	}
	storePath := filepath.Join(home, profileContentStore)
	if storeExists(filepath.Join(storePath, profileTestDigest([]byte("a private login")))) {
		t.Fatal("the login entered the shared store")
	}
	if storeExists(filepath.Join(storePath, profileTestDigest([]byte("experimental_bearer_token = 'a literal secret'")))) {
		t.Fatal("the configuration entered the shared store")
	}
}

// Hard-won: 75f2a04dd: opaque configuration arguments could enter the shared store.
func TestUnclassifiedProfileEntriesStayPrivate(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "source")
	storeMust(t, os.MkdirAll(filepath.Join(source, "plugins"), 0o777))
	plugin := []byte("declared plugin asset")
	storeMust(t, os.WriteFile(filepath.Join(source, "plugins/asset"), plugin, 0o666))
	entries := []struct {
		name string
		body []byte
	}{
		{"future-harness-entry", []byte("unknown staged entry")},
		{"mcp.json", []byte(`{"mcpServers":{"example":{"command":"example","args":["--token","synthetic-argument-secret"]}}}`)},
	}
	for _, entry := range entries {
		storeMust(t, os.WriteFile(filepath.Join(source, entry.name), entry.body, 0o666))
	}
	receiver := newProfileTestReceiver(home)
	roots := SharedProfilePaths(core.HarnessKindKimi)
	storeMust(t, profileTestUpload(receiver, profileTestSSH(), source, "installed", roots))
	if got := receiver.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{profileTestSet(profileTestDigest(plugin))}) {
		t.Fatalf("claimed %v", got)
	}
	for _, entry := range entries {
		if !bytes.Equal(storeRead(t, filepath.Join(home, "installed", entry.name)), entry.body) {
			t.Fatalf("installed/%s differs", entry.name)
		}
		if storeExists(filepath.Join(home, profileContentStore, profileTestDigest(entry.body))) {
			t.Fatalf("%s entered the shared store", entry.name)
		}
	}
}

// profileTreeEntry is one entry of profileTreeSnapshot: its mode and, for a
// file, its bytes.
type profileTreeEntry struct {
	mode  uint32
	bytes []byte
}

func profileTreeSnapshot(t *testing.T, root string) map[string]profileTreeEntry {
	t.Helper()
	out := map[string]profileTreeEntry{}
	var visit func(path string)
	visit = func(path string) {
		info, err := os.Lstat(path)
		storeMust(t, err)
		name, ok := pathStripPrefix(path, root)
		if !ok {
			t.Fatalf("%s is not under %s", path, root)
		}
		mode := uint32(info.Sys().(*syscall.Stat_t).Mode) & 0o7777
		if info.IsDir() {
			out[name] = profileTreeEntry{mode: mode, bytes: []byte{}}
			entries, err := os.ReadDir(path)
			storeMust(t, err)
			for _, entry := range entries {
				visit(filepath.Join(path, entry.Name()))
			}
			return
		}
		out[name] = profileTreeEntry{mode: mode, bytes: storeRead(t, path)}
	}
	visit(root)
	return out
}

// profileMakeWritable lets tests remove trees that contain read-only
// directories.
func profileMakeWritable(t *testing.T, root string) {
	t.Helper()
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return
	}
	storeMust(t, os.Chmod(root, 0o700))
	entries, err := os.ReadDir(root)
	storeMust(t, err)
	for _, entry := range entries {
		profileMakeWritable(t, filepath.Join(root, entry.Name()))
	}
}

// profileBatchEntry is one entry of a batch: its name and bytes.
type profileBatchEntry struct {
	name  string
	bytes []byte
}

func profileBatchEntries(t *testing.T, batch []byte) []profileBatchEntry {
	t.Helper()
	data := bytes.Index(batch, []byte("\n\n"))
	if data < 0 {
		t.Fatal("a batch without an offer")
	}
	decompressed, err := gzip.NewReader(bytes.NewReader(batch[data+2:]))
	storeMust(t, err)
	archive := tar.NewReader(decompressed)
	var entries []profileBatchEntry
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		storeMust(t, err)
		body, err := io.ReadAll(archive)
		storeMust(t, err)
		entries = append(entries, profileBatchEntry{name: header.Name, bytes: body})
	}
}

func profileRandom(t *testing.T, size int) []byte {
	t.Helper()
	body := make([]byte, size)
	_, err := rand.Read(body)
	storeMust(t, err)
	return body
}

// The private bundle is compressed once, by the batch's own gzip stream,
// and the receiver publishes the tree by rename into a parent directory it
// creates. The published files are copies: changing one leaves the shared
// object in the store as it was.
func TestPrivateBundleIsCompressedOnceAndThePublishedProfileIsNotTheStore(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "source")
	storeMust(t, os.MkdirAll(filepath.Join(source, "replica"), 0o777))
	storeMust(t, os.MkdirAll(filepath.Join(source, "notes"), 0o777))
	shared := profileRandom(t, 96*1024+5)
	storeMust(t, os.WriteFile(filepath.Join(source, "replica/topic"), shared, 0o666))
	// Compressible and over 64 KiB: a second gzip layer would show.
	private := bytes.Repeat([]byte("private profile line\n"), 8*1024)
	storeMust(t, os.WriteFile(filepath.Join(source, "notes/private.txt"), private, 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "auth.json"), []byte("a private login"), 0o666))
	receiver := newProfileTestReceiver(home)
	roots := []string{"replica"}
	storeMust(t, profileTestUpload(receiver, profileTestSSH(), source, "missing/parent/out", roots))

	batches := receiver.recordedBatches()
	entries := profileBatchEntries(t, batches[0])
	var names []string
	var bundle []byte
	for _, entry := range entries {
		names = append(names, entry.name)
		if entry.name == "private.tar" {
			bundle = entry.bytes
		}
	}
	if !slices.Contains(names, "private.tar") || slices.Contains(names, "private.tar.gz") {
		t.Fatalf("%q", names)
	}
	if bytes.HasPrefix(bundle, []byte{0x1f, 0x8b}) {
		t.Fatal("private.tar is gzip")
	}
	if len(bundle) <= len(private) {
		t.Fatalf("bundle of %d bytes", len(bundle))
	}
	var bundled []string
	archive := tar.NewReader(bytes.NewReader(bundle))
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		storeMust(t, err)
		bundled = append(bundled, header.Name)
	}
	if !slices.Contains(bundled, "notes/private.txt") {
		t.Fatalf("%q", bundled)
	}

	published := filepath.Join(home, "missing/parent/out")
	if !bytes.Equal(storeRead(t, filepath.Join(published, "notes/private.txt")), private) {
		t.Fatal("the private file was not published")
	}
	if got := storeRead(t, filepath.Join(published, "auth.json")); string(got) != "a private login" {
		t.Fatalf("auth.json = %q", got)
	}
	for _, parent := range []string{"missing", "missing/parent"} {
		info, err := os.Stat(filepath.Join(home, parent))
		storeMust(t, err)
		if mode := uint32(info.Sys().(*syscall.Stat_t).Mode) & 0o7777; mode != 0o700 {
			t.Fatalf("%s mode %o", parent, mode)
		}
	}
	object := filepath.Join(home, profileContentStore, profileTestDigest(shared))
	if !bytes.Equal(storeRead(t, object), shared) {
		t.Fatal("the store object is not the shared content")
	}
	topic := filepath.Join(published, "replica/topic")
	if !bytes.Equal(storeRead(t, topic), shared) {
		t.Fatal("the published topic is not the shared content")
	}
	storeMust(t, os.Chmod(topic, 0o600))
	storeMust(t, os.WriteFile(topic, []byte("changed in the published profile"), 0o600))
	if !bytes.Equal(storeRead(t, object), shared) {
		t.Fatal("changing the published profile changed the store")
	}
	siblings, err := os.ReadDir(filepath.Join(home, "missing/parent"))
	storeMust(t, err)
	for _, entry := range siblings {
		if entry.Name() != "out" {
			t.Fatalf("%s beside the published profile", entry.Name())
		}
	}
}

// A destination on another filesystem makes rename fail with EXDEV. The
// receiver then copies in pure Perl, without `cp`, and still publishes
// atomically. The failure is forced by a module the test preloads into the
// receiver, so production code carries no test switch.
func TestRenameAcrossFilesystemsFallsBackToAPurePerlCopyWithTheSameResult(t *testing.T) {
	home := t.TempDir()
	hook := filepath.Join(home, "hook")
	storeMust(t, os.Mkdir(hook, 0o777))
	storeMust(t, os.WriteFile(filepath.Join(hook, "ForceExdev.pm"), []byte(`package ForceExdev;
use Errno qw(EXDEV);
BEGIN {
    *CORE::GLOBAL::rename = sub {
        my ($from, $to) = @_;
        if ($to eq $ENV{MJ_TEST_EXDEV} && $from =~ m{/profile\z}) {
            open(my $log, '>>', $ENV{MJ_TEST_EXDEV_LOG}) or die "log: $!";
            print $log "exdev\n";
            close($log);
            $! = EXDEV;
            return 0;
        }
        return CORE::rename($from, $to);
    };
}
1;
`), 0o666))
	shim := filepath.Join(home, "shim")
	storeMust(t, os.Mkdir(shim, 0o777))
	storeMust(t, os.WriteFile(filepath.Join(shim, "cp"), []byte("#!/bin/sh\necho cp >> \"$HOME/cp-called\"\nexit 1\n"), 0o755))

	source := filepath.Join(home, "source")
	storeMust(t, os.MkdirAll(filepath.Join(source, "replica/nested/deeper"), 0o777))
	storeMust(t, os.MkdirAll(filepath.Join(source, "replica/locked"), 0o777))
	storeMust(t, os.MkdirAll(filepath.Join(source, "notes/0"), 0o777))
	shared := profileRandom(t, 96*1024+9)
	storeMust(t, os.WriteFile(filepath.Join(source, "replica/topic"), shared, 0o666))
	storeMust(t, os.Chmod(filepath.Join(source, "replica/topic"), 0o755))
	storeMust(t, os.WriteFile(filepath.Join(source, "replica/nested/deeper/leaf"), []byte("leaf"), 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "replica/locked/rule"), []byte("read only rule"), 0o666))
	storeMust(t, os.Chmod(filepath.Join(source, "replica/locked/rule"), 0o400))
	storeMust(t, os.Chmod(filepath.Join(source, "replica/locked"), 0o500))
	// A file named "0" is false in Perl but is still an entry.
	storeMust(t, os.WriteFile(filepath.Join(source, "notes/0/0"), []byte("zero"), 0o666))
	storeMust(t, os.WriteFile(filepath.Join(source, "auth.json"), []byte("a private login"), 0o666))
	storeMust(t, os.Chmod(filepath.Join(source, "auth.json"), 0o600))
	defer profileMakeWritable(t, source)
	roots := []string{"replica"}

	// A hard-killed earlier attempt left its staging beside the destination.
	stale := filepath.Join(home, "elsewhere/exdev-out.staging")
	storeMust(t, os.MkdirAll(filepath.Join(stale, "half-copied"), 0o777))
	storeMust(t, os.WriteFile(filepath.Join(stale, "half-copied/file"), []byte("stale"), 0o666))
	log := filepath.Join(home, "exdev.log")
	path := shim + ":" + os.Getenv("PATH")
	forced := newProfileTestReceiver(home)
	forced.env = map[string]string{
		"PERL5OPT":          "-I" + hook + " -MForceExdev",
		"MJ_TEST_EXDEV":     "elsewhere/exdev-out",
		"MJ_TEST_EXDEV_LOG": log,
		"PATH":              path,
	}
	storeMust(t, profileTestUpload(forced, profileTestSSH(), source, "elsewhere/exdev-out/", roots))
	if got := storeRead(t, log); string(got) != "exdev\n" {
		t.Fatalf("exdev log %q", got)
	}
	renamed := newProfileTestReceiver(home)
	renamed.env = map[string]string{"PATH": path}
	storeMust(t, profileTestUpload(renamed, profileTestSSH(), source, "elsewhere/renamed-out", roots))
	if storeExists(filepath.Join(home, "cp-called")) {
		t.Fatal("the receiver ran cp")
	}

	copied := profileTreeSnapshot(t, filepath.Join(home, "elsewhere/exdev-out"))
	if !maps.EqualFunc(copied, profileTreeSnapshot(t, filepath.Join(home, "elsewhere/renamed-out")),
		func(a, b profileTreeEntry) bool { return a.mode == b.mode && bytes.Equal(a.bytes, b.bytes) }) {
		t.Fatal("the copied profile differs from the renamed one")
	}
	for name, mode := range map[string]uint32{"replica/locked": 0o500, "replica/locked/rule": 0o400, "replica/topic": 0o755} {
		if copied[name].mode != mode {
			t.Fatalf("%s mode %o", name, copied[name].mode)
		}
	}
	if string(copied["notes/0/0"].bytes) != "zero" {
		t.Fatalf("notes/0/0 = %q", copied["notes/0/0"].bytes)
	}
	if string(copied["auth.json"].bytes) != "a private login" {
		t.Fatalf("auth.json = %q", copied["auth.json"].bytes)
	}
	if !bytes.Equal(copied["replica/topic"].bytes, shared) {
		t.Fatal("replica/topic is not the shared content")
	}
	// No staging directory is left beside the published profile.
	siblings, err := os.ReadDir(filepath.Join(home, "elsewhere"))
	storeMust(t, err)
	var names []string
	for _, entry := range siblings {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"exdev-out", "renamed-out"}) {
		t.Fatalf("%q", names)
	}
	for name := range copied {
		if strings.Contains(name, "half-copied") {
			t.Fatalf("the stale staging leaked into the profile: %s", name)
		}
	}
	// The copy is its own: the store object is untouched by changing it.
	object := filepath.Join(home, profileContentStore, profileTestDigest(shared))
	profileMakeWritable(t, filepath.Join(home, "elsewhere"))
	storeMust(t, os.WriteFile(filepath.Join(home, "elsewhere/exdev-out/replica/topic"), []byte("changed"), 0o666))
	if !bytes.Equal(storeRead(t, object), shared) {
		t.Fatal("changing the copy changed the store")
	}
}

// Transfers of one content set to a host are serialized in this daemon, so
// they never meet the receiver's `busy` reply, while a transfer of other
// content to the same host does not wait behind them; an empty prewarm does
// not touch the host; and the host's upload generation advances only when a
// launch had to send objects.
func TestHostTransfersSerializeAndOnlyALaunchThatSendsObjectsAdvancesTheGeneration(t *testing.T) {
	home := t.TempDir()
	ssh := &core.SshTarget{Destination: "serialized-transfer-test-host", SSHArgs: []string{"-p", "2222"}}
	roots := []string{"replica"}
	shared := profileRandom(t, 96*1024+3)
	var profiles []*ProfileContentManifest
	for _, name := range []string{"first", "second"} {
		profile := filepath.Join(home, name)
		storeMust(t, os.MkdirAll(filepath.Join(profile, "replica"), 0o777))
		storeMust(t, os.WriteFile(filepath.Join(profile, "replica/topic"), shared, 0o666))
		storeMust(t, os.WriteFile(filepath.Join(profile, "auth.json"), []byte("login of "+name), 0o666))
		manifest, err := ProfileContentManifestFromStaged(profile, roots)
		storeMust(t, err)
		profiles = append(profiles, manifest)
	}
	generation := func() uint64 { return ProfileUploadGeneration(ssh) }
	initial := generation()

	// Nothing shareable: no support probe, no receiver, no generation.
	empty := filepath.Join(home, "empty")
	storeMust(t, os.Mkdir(empty, 0o777))
	storeMust(t, os.WriteFile(filepath.Join(empty, "auth.json"), []byte("only private"), 0o666))
	untouched := newProfileTestReceiver(home)
	nothing, err := ProfileContentManifestFromStaged(empty, roots)
	storeMust(t, err)
	if ok, err := nothing.TryTransfer(untouched, ssh, nil); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if len(untouched.recordedBatches()) != 0 {
		t.Fatal("an empty prewarm reached the host")
	}

	other := filepath.Join(home, "other")
	storeMust(t, os.MkdirAll(filepath.Join(other, "replica"), 0o777))
	storeMust(t, os.WriteFile(filepath.Join(other, "replica/other"), []byte("other shared content"), 0o666))
	otherManifest, err := ProfileContentManifestFromStaged(other, roots)
	storeMust(t, err)
	first := newProfileTestReceiver(home)
	second := newProfileTestReceiver(home)
	third := newProfileTestReceiver(home)
	reached := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	first.hold = &profileHold{reached: reached, release: release}
	type result struct {
		ok  bool
		err error
	}
	one, two := "one-out", "two-out"
	started := make(chan result, 1)
	go func() {
		ok, err := profiles[0].TryTransfer(first, ssh, &one)
		started <- result{ok, err}
	}()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the first transfer never sent its batch")
	}
	host := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	gate := StoreGateFor(&host, profileContentStore+"/"+profileTestDigest([]byte(profileTestDigest(shared))))
	if guard := gate.TryLock("probe", "probe"); guard != nil {
		guard.Release()
		t.Fatal("gate not held")
	}
	queued := make(chan result, 1)
	go func() {
		ok, err := profiles[1].TryTransfer(second, ssh, &two)
		queued <- result{ok, err}
	}()
	// The second transfer passes its support probe, then waits at the gate:
	// it must not reach the receiver while the first holds it.
	profileTestWaitFor(func() bool { return len(second.recordedBatches()) != 0 })
	// Other content to the same host goes through while the first transfer
	// is held.
	threeOut := "three-out"
	disjoint := make(chan result, 1)
	go func() {
		ok, err := otherManifest.TryTransfer(third, ssh, &threeOut)
		disjoint <- result{ok, err}
	}()
	select {
	case got := <-disjoint:
		if got.err != nil || !got.ok {
			t.Fatalf("%v %v", got.ok, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waited behind an unrelated transfer")
	}
	time.Sleep(300 * time.Millisecond)
	if got := len(second.recordedBatches()); got != 1 {
		t.Fatalf("only the probe: %d batches", got)
	}
	release <- struct{}{}
	for _, done := range []chan result{started, queued} {
		if got := <-done; got.err != nil || !got.ok {
			t.Fatalf("%v %v", got.ok, got.err)
		}
	}
	// One transfer batch each: nobody was told `busy`. The shared object
	// crossed the link once.
	if got := first.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{profileTestSet(profileTestDigest(shared))}) {
		t.Fatalf("first claimed %v", got)
	}
	if got := second.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{profileTestSet()}) {
		t.Fatalf("second claimed %v", got)
	}
	if !bytes.Equal(storeRead(t, filepath.Join(home, "two-out/replica/topic")), shared) {
		t.Fatal("two-out was not published")
	}
	if got := third.claimedObjects(t); !profileTestSetsEqual(got, []map[string]struct{}{profileTestSet(profileTestDigest([]byte("other shared content")))}) {
		t.Fatalf("third claimed %v", got)
	}
	// The first launch and the unrelated one each sent objects.
	if got := generation(); got != initial+2 {
		t.Fatalf("generation %d, want %d", got, initial+2)
	}

	// A launch that finds everything present, and a prewarm that sends an
	// object, leave the generation alone.
	again := "again"
	_, err = profiles[1].TryTransfer(second, ssh, &again)
	storeMust(t, err)
	fresh := filepath.Join(home, "fresh")
	storeMust(t, os.MkdirAll(filepath.Join(fresh, "replica"), 0o777))
	storeMust(t, os.WriteFile(filepath.Join(fresh, "replica/new"), []byte("new shared content"), 0o666))
	freshManifest, err := ProfileContentManifestFromStaged(fresh, roots)
	storeMust(t, err)
	_, err = freshManifest.TryTransfer(second, ssh, nil)
	storeMust(t, err)
	if got := generation(); got != initial+2 {
		t.Fatalf("generation %d, want %d", got, initial+2)
	}
}

func TestProfileTransferSpoolsUseSecretStaging(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	staging, err := core.SecretStagingDir()
	if err != nil {
		t.Fatal(err)
	}
	check := func(file *os.File, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if rel, err := filepath.Rel(staging, file.Name()); err != nil || !filepath.IsLocal(rel) {
			t.Errorf("spool %s outside secret staging %s", file.Name(), staging)
		}
	}

	source := t.TempDir()
	login := filepath.Join(source, "login")
	if err := os.WriteFile(login, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := ProfileContentManifest{source: source, private: []string{"login"}}
	check(manifest.privateBundle())
	check(archive(func(writer *tar.Writer) error {
		return archiveAppendPath(writer, login, "login")
	}))
}
