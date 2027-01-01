// Port of the `#[cfg(test)]` module of mj-controller/src/controller/checkpoint/host_cache.rs.

package controller

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// hostCacheExecutorBase is what each hand-written executor of these tests
// shares: no deadline to pause, and cancellation only through the process.
type hostCacheExecutorBase struct {
	core.CommandExecutorDefaults
}

func (hostCacheExecutorBase) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }
func (hostCacheExecutorBase) CancellationRequestedWithoutDeadline() bool {
	return false
}
func (hostCacheExecutorBase) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("these tests run no cleanup commands")
}
func (hostCacheExecutorBase) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("these tests run no cleanup commands")
}

type failingSSHExecutor struct{ hostCacheExecutorBase }

const failingSSHMessage = "ssh: connect to host unreachable.example port 22: Connection refused"

func (failingSSHExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New(failingSSHMessage)
}

func (failingSSHExecutor) ExecuteWithoutDeadline(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New(failingSSHMessage)
}

func (failingSSHExecutor) ExecuteWithStdinWithoutDeadline(*core.CommandSpec, io.Reader) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New(failingSSHMessage)
}

// Runs each `ssh` command as a local shell in a fake remote `$HOME`, the
// way the SSH server would, and records what crossed the "wire".
type localSSH struct {
	hostCacheExecutorBase
	home string
	// Purposes of commands that fail as an unreachable host would.
	unreachable []string
	mu          sync.Mutex
	purposes    []string
	stdinCalls  atomic.Int64
}

func newLocalSSH(home string) *localSSH {
	return &localSSH{home: home}
}

func (l *localSSH) count(purpose string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := 0
	for _, candidate := range l.purposes {
		if candidate == purpose {
			seen++
		}
	}
	return seen
}

func (l *localSSH) shellCommand(command *core.CommandSpec) core.CommandSpec {
	if command.Program != "ssh" {
		panic("assertion `left == right` failed: the fixture executes only ssh, got " + core.RustDebugString(command.Program))
	}
	if len(command.Args) == 0 {
		panic("missing remote command")
	}
	line := command.Args[len(command.Args)-1]
	// A login starts in `$HOME`; the shims directory comes first on PATH.
	// PATH is set in the script, where `$HOME` is already spelled as the
	// shell spells it (on Windows, Git's MSYS shell; core.POSIXShell, where
	// git is in /cmd rather than /usr/bin).
	shell := core.NewCommandSpec(hostCacheShell(), []string{"-c",
		"export PATH=\"$HOME/shims:/usr/bin:/bin:/cmd\" && cd \"$HOME\" && " + line})
	shell.Env = map[string]string{"HOME": l.home}
	if input, ok := command.SensitiveStdin(); ok {
		shell = shell.WithSensitiveStdin(slices.Clone(input))
	}
	return shell
}

// hostCacheShell is the stand-in host's POSIX shell.
func hostCacheShell() string {
	shell, err := core.POSIXShell()
	if err != nil {
		panic(err)
	}
	return shell
}

// hostPath is where a path the stand-in host reports lies on this machine
// (core.POSIXShellPathOnHost).
func (l *localSSH) hostPath(t *testing.T, path string) string {
	t.Helper()
	local, err := core.POSIXShellPathOnHost(path)
	requireNoError(t, err)
	return local
}

// remoteHome is the stand-in host's HOME as the host spells it, which an SSH
// login reports and a promotion may already know (on Windows, Git's MSYS
// shell spells %TEMP% as /tmp).
func (l *localSSH) remoteHome(t *testing.T) string {
	t.Helper()
	spec := core.NewCommandSpec("ssh", []string{"fixture", `printf %s "$HOME"`})
	shell := l.shellCommand(&spec)
	output, err := core.ProcessExecutor{}.Execute(&shell)
	requireNoError(t, err)
	if output.Status != 0 {
		t.Fatalf("read the stand-in host's HOME: %s", output.Stderr)
	}
	return string(output.Stdout)
}

// hostModeChecked is whether the stand-in host keeps POSIX file modes. A real
// host does; on Windows the stand-in is this machine's filesystem through
// Git's MSYS shell, which keeps none.
var hostModeChecked = runtime.GOOS != "windows"

func (l *localSSH) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	l.mu.Lock()
	l.purposes = append(l.purposes, command.Purpose)
	l.mu.Unlock()
	if slices.Contains(l.unreachable, command.Purpose) {
		return core.CommandOutput{}, errors.New("ssh: connect to host fixture port 22: Connection refused")
	}
	shell := l.shellCommand(command)
	return core.ProcessExecutor{}.Execute(&shell)
}

func (l *localSSH) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return l.Execute(command)
}

func (l *localSSH) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	l.stdinCalls.Add(1)
	shell := l.shellCommand(command)
	return core.ProcessExecutor{}.ExecuteWithStdin(&shell, input)
}

func (l *localSSH) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return l.ExecuteWithStdin(command, input)
}

func hostCacheFixtureSSH() core.SshTarget {
	return core.SshTarget{Destination: "fixture", SSHArgs: []string{}}
}

func hostCacheContainerLocator() *core.TargetsTargetLocator {
	ssh := hostCacheFixtureSSH()
	return &core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorSshPodman,
		SSH:              &ssh,
		ContainerID:      "session-container",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
	}
}

func hostCacheSSHBare(ssh core.SshTarget, workspace string, workerID *string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: workspace, WorkerID: workerID}
}

func hostCacheLocalBare(workerRoot string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
}

// Write a >64 KiB staged archive where a suspend leaves it on the host.
func stageOnHost(t *testing.T, home string, session string, operation string) (string, []byte, string) {
	t.Helper()
	relative := ".local/share/hel/transfers/" + session + "-" + operation + ".hel.zip"
	data := make([]byte, 160*1024)
	for index := range data {
		data[index] = byte(index % 251)
	}
	path := filepath.Join(home, relative)
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	requireNoError(t, os.WriteFile(path, data, 0o666))
	sha, err := checkpoint.CheckpointSha256(path)
	requireNoError(t, err)
	return relative, data, sha
}

func writeShim(t *testing.T, home string, name string, body string) {
	t.Helper()
	directory := filepath.Join(home, "shims")
	requireNoError(t, os.MkdirAll(directory, 0o777))
	core.InstallScriptOnlyFake(directory, name, "#!/bin/sh\n"+body+"\n")
}

// hostCacheInIsolatedStore re-runs the test alone in a child with its own
// store; true in the child.
func hostCacheInIsolatedStore(t *testing.T, marker string) bool {
	t.Helper()
	if _, inChild := os.LookupEnv(marker); inChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::checkpoint::host_cache::tests", t.Name())).
		Env(marker, "1").
		IsolatedStore(t.TempDir()))
	return false
}

func hostCacheNow() string {
	return core.FormatChronoRFC3339(time.Now())
}

func hostCacheRows(t *testing.T, session string) []store.HostSnapshotCacheEntry {
	t.Helper()
	rows, err := store.ListHostSnapshotCacheEntriesForSession(session)
	requireNoError(t, err)
	return rows
}

func hostCacheFileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	requireNoError(t, err)
	return info.Mode().Perm()
}

// Destroying an EC2 host forgets exactly the cache rows of the machine whose
// own key it is, and never creates a store.
func TestRetiringADestroyedHostsCacheRowsLeavesEveryOtherHost(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_RETIRE_CHILD") {
		return
	}
	destroyed := "/records/aaaa/id_ed25519"
	if _, err := os.Stat(store.DatabasePath()); err == nil {
		t.Fatal("the store exists before the test creates one")
	}
	retired, err := RetireHostSnapshotCacheForSSHIdentity(destroyed)
	requireNoError(t, err)
	if retired != 0 {
		t.Fatalf("retired = %d", retired)
	}
	if _, err := os.Stat(store.DatabasePath()); err == nil {
		t.Fatal("retiring rows on a machine with no store must not create one")
	}
	installIsolatedWriter(t)

	key := func(identity *string, extraArgs ...string) string {
		return HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "a@1.example", SSHArgs: core.SSHArgsWithIdentity(extraArgs, identity)}, "/work", nil))
	}
	otherKey, sameName := "/records/bbbb/id_ed25519", destroyed+".pub"
	at := hostCacheNow()
	for _, entry := range []struct{ session, host string }{
		{"sess-own-key", key(&destroyed)},
		{"sess-own-key-with-options", key(&destroyed, "-p", "22")},
		{"sess-other-key", key(&otherKey)},
		{"sess-extra-key", key(&otherKey, "-i", destroyed)},
		{"sess-extra-key-glued", key(nil, "-i"+destroyed)},
		{"sess-same-name", key(&sameName)},
		{"sess-no-key", key(nil)},
		{"sess-local", "local"},
	} {
		_, err := store.RecordHostSnapshotCacheEntry(entry.session, entry.host, "sha", "/cache/archive.hel.zip", at, nil) // Legacy rows have only the host key.
		requireNoError(t, err)
	}

	retired, err = RetireHostSnapshotCacheForSSHIdentity(destroyed)
	requireNoError(t, err)
	if retired != 2 {
		t.Fatalf("retired = %d, want 2", retired)
	}
	entries, err := store.ListAllHostSnapshotCacheEntries()
	requireNoError(t, err)
	remaining := make([]string, 0, len(entries))
	for _, entry := range entries {
		remaining = append(remaining, entry.SessionID)
	}
	if want := []string{"sess-other-key", "sess-extra-key", "sess-extra-key-glued", "sess-same-name", "sess-no-key", "sess-local"}; !slices.Equal(remaining, want) {
		t.Fatalf("remaining = %v, want %v", remaining, want)
	}
}

// Hard-won: ddd712e31: syncing a disposable cache copy wedged suspend.
func TestPromotingRetainedStagingSendsNoArchiveBytesAndReusesTheKnownHome(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_PROMOTE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	home := t.TempDir()
	remoteHome := newLocalSSH(home).remoteHome(t)
	writeShim(t, home, "sync", "touch \"$HOME/sync-called\"\nexit 1")
	staging, data, sha := stageOnHost(t, home, "sess-1", "op-1")
	locator := hostCacheContainerLocator()
	executor := newLocalSSH(home)
	rowID, err := RecordHostStagingEntry("sess-1", locator, "op-1", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)
	rows := hostCacheRows(t, "sess-1")
	if len(rows) != 1 || rows[0].MachineID == nil || *rows[0].MachineID != "fixture" {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].SHA256 != "staging:op-1" {
		t.Fatalf("sha256 = %q", rows[0].SHA256)
	}

	cached, err := PromoteHostSnapshotCache(&HostCachePromotion{
		MachineID:       new(core.MachineID("fixture")),
		SessionID:       "sess-1",
		Locator:         locator,
		SourceHostPath:  staging,
		RemoveSource:    true,
		KnownRemoteHome: &remoteHome,
		SHA256:          sha,
		StagingRowID:    &rowID,
	}, executor)
	requireNoError(t, err)

	got, err := os.ReadFile(executor.hostPath(t, cached))
	requireNoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("the cached archive differs from the staged one")
	}
	if name := filepath.Base(cached); name != sha+".hel.zip" {
		t.Fatalf("name = %q", name)
	}
	if mode := hostCacheFileMode(t, executor.hostPath(t, cached)); hostModeChecked && mode != 0o600 {
		t.Fatalf("mode = %o", mode)
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("staging must be consumed")
	}
	if info, err := os.Stat(filepath.Join(home, ".local/share/hel/transfers")); err != nil || !info.IsDir() {
		t.Fatal("the shared staging directory must stay")
	}
	if _, err := os.Stat(filepath.Join(home, "sync-called")); err == nil {
		t.Fatal("promotion synced")
	}
	if calls := executor.stdinCalls.Load(); calls != 0 {
		t.Fatalf("stdin calls = %d", calls)
	}
	if count := executor.count("resolve remote host HOME for snapshot cache"); count != 0 {
		t.Fatalf("home lookups = %d", count)
	}
	if count := executor.count("promote host archive into snapshot cache"); count != 1 {
		t.Fatalf("promotions = %d", count)
	}
	rows = hostCacheRows(t, "sess-1")
	if len(rows) != 1 || rows[0].MachineID == nil || *rows[0].MachineID != "fixture" {
		t.Fatalf("only the cache row remains: %+v", rows)
	}
	if rows[0].SHA256 != sha {
		t.Fatalf("sha256 = %q, want %q", rows[0].SHA256, sha)
	}
	if rows[0].Path != cached {
		t.Fatalf("path = %q, want %q", rows[0].Path, cached)
	}

	// Resume reads the promoted copy through the shared verification.
	workerID := "sess-1"
	bare := hostCacheSSHBare(hostCacheFixtureSSH(), "/srv/app", &workerID)
	restored := filepath.Join(home, "restored/archive.hel.zip")
	staged, err := TryStageHostSnapshotCache(executor, bare, "sess-1", sha, restored)
	requireNoError(t, err)
	if !staged {
		t.Fatal("the promoted copy was not reused")
	}
	got, err = os.ReadFile(restored)
	requireNoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("the restored archive differs")
	}

	// A bare target's own archive is cached without being consumed, and
	// the home is looked up once when the transfer did not learn it.
	own := filepath.Join(home, "worker/checkpoint.hel.zip")
	requireNoError(t, os.MkdirAll(filepath.Dir(own), 0o777))
	requireNoError(t, os.WriteFile(own, data, 0o666))
	second, err := PromoteHostSnapshotCache(&HostCachePromotion{
		MachineID:       new(core.MachineID("fixture")),
		SessionID:       "sess-2",
		Locator:         bare,
		SourceHostPath:  own,
		RemoveSource:    false,
		KnownRemoteHome: nil,
		SHA256:          sha,
		StagingRowID:    nil,
	}, executor)
	requireNoError(t, err)
	if second == cached {
		t.Fatal("the second copy took the first one's path")
	}
	got, err = os.ReadFile(executor.hostPath(t, second))
	requireNoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("the second copy differs")
	}
	if _, err := os.Stat(own); err != nil {
		t.Fatal("the owner removes its own archive")
	}
	if count := executor.count("resolve remote host HOME for snapshot cache"); count != 1 {
		t.Fatalf("home lookups = %d", count)
	}
	if calls := executor.stdinCalls.Load(); calls != 0 {
		t.Fatalf("stdin calls = %d", calls)
	}
}

func TestPromotionCopiesThenRenamesWhenStagingIsOnAnotherFilesystem(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_EXDEV_CHILD") {
		return
	}
	installIsolatedWriter(t)
	home := t.TempDir()
	remoteHome := newLocalSSH(home).remoteHome(t)
	// `ln` across filesystems fails with EXDEV; the shim fails the same way.
	writeShim(t, home, "ln", "echo 'ln: Invalid cross-device link' >&2\nexit 1")
	staging, data, sha := stageOnHost(t, home, "sess-x", "op-x")
	locator := hostCacheContainerLocator()
	executor := newLocalSSH(home)
	rowID, err := RecordHostStagingEntry("sess-x", locator, "op-x", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)
	promotion := func(source string, row int64) *HostCachePromotion {
		return &HostCachePromotion{
			MachineID:       new(core.MachineID("fixture")),
			SessionID:       "sess-x",
			Locator:         locator,
			SourceHostPath:  source,
			RemoveSource:    true,
			KnownRemoteHome: &remoteHome,
			SHA256:          sha,
			StagingRowID:    &row,
		}
	}

	cached, err := PromoteHostSnapshotCache(promotion(staging, rowID), executor)
	requireNoError(t, err)
	got, err := os.ReadFile(executor.hostPath(t, cached))
	requireNoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("the cached archive differs")
	}
	if mode := hostCacheFileMode(t, executor.hostPath(t, cached)); hostModeChecked && mode != 0o600 {
		t.Fatalf("mode = %o", mode)
	}
	copyDir := filepath.Dir(executor.hostPath(t, cached))
	entries, err := os.ReadDir(copyDir)
	requireNoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{sha + ".hel.zip"}; !slices.Equal(names, want) {
		t.Fatalf("no temporary file may remain beside the published archive: %v", names)
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("the staging file remains")
	}

	// A copy that fails midway leaves no temporary file or empty copy
	// directory, and the staging file is still removed.
	writeShim(t, home, "cp", "head -c 1024 \"$2\" > \"$3\"\nexit 1")
	staging, _, _ = stageOnHost(t, home, "sess-x", "op-y")
	rowID, err = RecordHostStagingEntry("sess-x", locator, "op-y", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)
	before, err := os.ReadDir(filepath.Dir(copyDir))
	requireNoError(t, err)
	_, err = PromoteHostSnapshotCache(promotion(staging, rowID), executor)
	if err == nil {
		t.Fatal("a failed copy was promoted")
	}
	if text := alternateErrorText(err); !strings.Contains(text, "status") {
		t.Fatalf("%s", text)
	}
	after, err := os.ReadDir(filepath.Dir(copyDir))
	requireNoError(t, err)
	if len(after) != len(before) {
		t.Fatalf("the failed copy must not leave a copy directory: %d -> %d", len(before), len(after))
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("the staging file remains")
	}
	rows := hostCacheRows(t, "sess-x")
	// The failed copy's outcome was not confirmed, so its row stays for
	// expiry to reclaim; no file exists at its path.
	if len(rows) != 2 {
		t.Fatalf("%+v", rows)
	}
	if _, err := os.Stat(rows[1].Path); err == nil {
		t.Fatalf("a file exists at %s", rows[1].Path)
	}
}

func TestPromotionOfTamperedStagingFailsVisiblyWithoutUploadingOrCaching(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_TAMPER_CHILD") {
		return
	}
	installIsolatedWriter(t)
	home := t.TempDir()
	remoteHome := newLocalSSH(home).remoteHome(t)
	staging, data, sha := stageOnHost(t, home, "sess-t", "op-t")
	locator := hostCacheContainerLocator()
	executor := newLocalSSH(home)
	rowID, err := RecordHostStagingEntry("sess-t", locator, "op-t", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)
	data[100*1024] ^= 0xff
	requireNoError(t, os.WriteFile(filepath.Join(home, staging), data, 0o666))

	_, err = PromoteHostSnapshotCache(&HostCachePromotion{
		MachineID:       new(core.MachineID("fixture")),
		SessionID:       "sess-t",
		Locator:         locator,
		SourceHostPath:  staging,
		RemoveSource:    true,
		KnownRemoteHome: &remoteHome,
		SHA256:          sha,
		StagingRowID:    &rowID,
	}, executor)
	if err == nil {
		t.Fatal("tampered staging was promoted")
	}
	text := alternateErrorText(err)
	if !strings.Contains(text, "status 46") || !strings.Contains(text, "differs") {
		t.Fatalf("%s", text)
	}
	if _, err := os.Stat(filepath.Join(home, ".cache")); err == nil {
		t.Fatal("nothing may be cached")
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("tampered staging must be removed")
	}
	if rows := hostCacheRows(t, "sess-t"); len(rows) != 0 {
		t.Fatalf("neither the cache row nor the staging row may remain: %+v", rows)
	}
	if calls := executor.stdinCalls.Load(); calls != 0 {
		t.Fatalf("stdin calls = %d", calls)
	}
}

func TestInterruptedPromotionLeavesAStagingRowThatDestroyAndExpiryReap(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_CRASH_CHILD") {
		return
	}
	installIsolatedWriter(t)
	home := t.TempDir()
	remoteHome := newLocalSSH(home).remoteHome(t)
	staging, _, sha := stageOnHost(t, home, "sess-c", "op-c")
	locator := hostCacheContainerLocator()
	down := newLocalSSH(home)
	down.unreachable = []string{
		"promote host archive into snapshot cache",
		"remove remote checkpoint staging",
	}
	healthy := newLocalSSH(home)
	rowID, err := RecordHostStagingEntry("sess-c", locator, "op-c", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)

	_, err = PromoteHostSnapshotCache(&HostCachePromotion{
		MachineID:       new(core.MachineID("fixture")),
		SessionID:       "sess-c",
		Locator:         locator,
		SourceHostPath:  staging,
		RemoveSource:    true,
		KnownRemoteHome: &remoteHome,
		SHA256:          sha,
		StagingRowID:    &rowID,
	}, down)
	if err == nil {
		t.Fatal("an unreachable host promoted the archive")
	}

	if _, err := os.Stat(filepath.Join(home, staging)); err != nil {
		t.Fatal("an unreachable host keeps the file")
	}
	rows := hostCacheRows(t, "sess-c")
	if len(rows) != 2 {
		t.Fatalf("staging row and possible cache row: %+v", rows)
	}
	if !slices.ContainsFunc(rows, func(row store.HostSnapshotCacheEntry) bool { return row.ID == rowID && row.Path == staging }) {
		t.Fatalf("the staging row is gone: %+v", rows)
	}
	// Resume lookups by a real digest never see the staging row.
	found, err := store.LookupHostSnapshotCacheEntries(HostCacheKey(locator), sha)
	requireNoError(t, err)
	if len(found) != 1 {
		t.Fatalf("found = %+v", found)
	}
	if found[0].Path == staging {
		t.Fatal("a lookup by digest found the staging row")
	}
	staged, err := TryStageHostSnapshotCache(healthy, locator, "sess-c", sha, "/unused.hel.zip")
	requireNoError(t, err)
	if staged {
		t.Fatal("no cache copy exists, and the staging file is not one")
	}

	// Destroy leaves a removed machine's rows to the expiry sweep.
	config := &core.Config{}
	warnings, err := CleanupSessionHostSnapshotCache("sess-c", failingSSHExecutor{}, config)
	requireNoError(t, err)
	if len(warnings) != 0 || len(hostCacheRows(t, "sess-c")) != 2 {
		t.Fatalf("unexpected cleanup of removed machine: %v", warnings)
	}

	// Destroy reaps the file and both rows, and keeps the shared directory.
	config.Machines = map[core.MachineID]core.Machine{"fixture": core.MachineSsh{SSH: core.SshConnection{Host: "fixture"}}}
	warnings, err = CleanupSessionHostSnapshotCache("sess-c", healthy, config)
	requireNoError(t, err)
	if len(warnings) != 0 {
		t.Fatalf("%v", warnings)
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("the staging file remains")
	}
	if info, err := os.Stat(filepath.Join(home, ".local/share/hel/transfers")); err != nil || !info.IsDir() {
		t.Fatal("the shared staging directory must stay")
	}
	if rows := hostCacheRows(t, "sess-c"); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}

	// So does the expiry sweep, when nothing destroys the session.
	staging, _, _ = stageOnHost(t, home, "sess-e", "op-e")
	_, err = RecordHostStagingEntry("sess-e", locator, "op-e", staging, nil)
	requireNoError(t, err)
	swept := SweepExpiredHostSnapshotCache(healthy, time.Now().Add(49*time.Hour), func() bool { return false })
	if swept.Count != 1 {
		t.Fatalf("swept = %+v", swept)
	}
	if _, err := os.Stat(filepath.Join(home, staging)); err == nil {
		t.Fatal("the staging file remains")
	}
	if info, err := os.Stat(filepath.Join(home, ".local/share/hel/transfers")); err != nil || !info.IsDir() {
		t.Fatal("the shared staging directory must stay")
	}
	if rows := hostCacheRows(t, "sess-e"); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
}

func TestAtomicPublishVerifiedReuseAndCorruptHashFallback(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_REUSE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	archive := filepath.Join(temp, "verified.hel.zip")
	requireNoError(t, os.WriteFile(archive, []byte("fake verified archive payload"), 0o666))
	sha, err := checkpoint.CheckpointSha256(archive)
	requireNoError(t, err)

	locator := hostCacheLocalBare(filepath.Join(temp, "worker"))

	cached, err := PublishHostSnapshotCache("sess-1", locator, archive, sha)
	requireNoError(t, err)
	if _, err := os.Stat(cached); err != nil {
		t.Fatal("published cache file must exist")
	}
	// Rust: #[cfg(unix)]
	if runtime.GOOS != "windows" {
		if fileMode := hostCacheFileMode(t, cached); fileMode != 0o600 {
			t.Fatalf("cached archive must be mode 0600: %o", fileMode)
		}
		if dirMode := hostCacheFileMode(t, filepath.Dir(cached)); dirMode != 0o700 {
			t.Fatalf("cached copy directory must be mode 0700: %o", dirMode)
		}
	}
	rows, err := store.LookupHostSnapshotCacheEntries("local", sha)
	requireNoError(t, err)
	if len(rows) != 1 || rows[0].MachineID == nil || *rows[0].MachineID != core.LocalMachineID {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].SessionID != "sess-1" {
		t.Fatalf("session = %q", rows[0].SessionID)
	}
	if rows[0].Path != cached {
		t.Fatalf("path = %q, want %q", rows[0].Path, cached)
	}

	// Valid hash reuses the cached file.
	staged, err := TryStageHostSnapshotCache(core.ProcessExecutor{}, locator, "sess-1", sha, "/unused/local-bare.hel.zip")
	requireNoError(t, err)
	if !staged {
		t.Fatal("a valid cached copy was not reused")
	}

	// Corrupt the cached file: resume must detect mismatch, delete the
	// corrupted file, remove its DB row, and fall back (return false).
	requireNoError(t, os.WriteFile(cached, []byte("corrupted bytes"), 0o666))
	staged, err = TryStageHostSnapshotCache(core.ProcessExecutor{}, locator, "sess-1", sha, "/unused/local-bare.hel.zip")
	requireNoError(t, err)
	if staged {
		t.Fatal("a corrupted copy was reused")
	}
	if _, err := os.Stat(cached); err == nil {
		t.Fatal("corrupted cache file must be deleted")
	}
	rows, err = store.LookupHostSnapshotCacheEntries("local", sha)
	requireNoError(t, err)
	if len(rows) != 0 {
		t.Fatalf("DB row must be removed after deleting corrupted file: %+v", rows)
	}
}

func TestDestroyCleanupRemovesSupersededCopiesAndWarnsOnUnreachableHost(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_DESTROY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	archive1 := filepath.Join(temp, "a1.hel.zip")
	archive2 := filepath.Join(temp, "a2.hel.zip")
	requireNoError(t, os.WriteFile(archive1, []byte("first suspend"), 0o666))
	requireNoError(t, os.WriteFile(archive2, []byte("second suspend"), 0o666))
	sha1, err := checkpoint.CheckpointSha256(archive1)
	requireNoError(t, err)
	sha2, err := checkpoint.CheckpointSha256(archive2)
	requireNoError(t, err)

	locator := hostCacheLocalBare(filepath.Join(temp, "worker"))
	path1, err := PublishHostSnapshotCache("sess-destroy", locator, archive1, sha1)
	requireNoError(t, err)
	path2, err := PublishHostSnapshotCache("sess-destroy", locator, archive2, sha2)
	requireNoError(t, err)

	// Also record a remote SSH copy for the same session on an unreachable host.
	workerID := "sess-destroy"
	remoteHost := HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "unreachable.example", SSHArgs: []string{}}, "/srv/app", &workerID))
	remoteRowID, err := store.RecordHostSnapshotCacheEntry("sess-destroy", remoteHost, sha2,
		"/home/u/.cache/mjolnir/snapshot-cache/remote.hel.zip", hostCacheNow(), new(core.MachineID("unreachable")))
	requireNoError(t, err)

	// Run cleanup with an executor that fails SSH commands (local uses the filesystem directly).
	config := &core.Config{Machines: map[core.MachineID]core.Machine{"unreachable": core.MachineSsh{SSH: core.SshConnection{Host: "unreachable.example"}}}}
	warnings, err := CleanupSessionHostSnapshotCache("sess-destroy", failingSSHExecutor{}, config)
	requireNoError(t, err)
	if _, err := os.Stat(path1); err == nil {
		t.Fatal("superseded local copy must be removed")
	}
	if _, err := os.Stat(path2); err == nil {
		t.Fatal("latest local copy must be removed")
	}
	if len(warnings) != 1 {
		t.Fatalf("unreachable host must emit a warning: %v", warnings)
	}
	remaining := hostCacheRows(t, "sess-destroy")
	if len(remaining) != 1 {
		t.Fatalf("unreachable host row must be retained: %+v", remaining)
	}
	if remaining[0].ID != remoteRowID {
		t.Fatalf("id = %d, want %d", remaining[0].ID, remoteRowID)
	}
}

func TestLoadPackBytesIntoBareCloneCacheAddsObjects(t *testing.T) {
	// The mirror's 64-character key and Git's pack name leave no room for
	// t.TempDir()'s test-named directory under Windows' 260-character limit.
	temp := core.ShortTempDir(t)
	src := filepath.Join(temp, "src")
	requireNoError(t, os.MkdirAll(src, 0o777))

	git := func(dir string, args ...string) string {
		t.Helper()
		command := core.NewCommandSpec("git", append([]string{"-C", dir}, args...))
		output, err := core.ProcessExecutor{}.Execute(&command)
		requireNoError(t, err)
		if output.Status != 0 {
			t.Fatalf("git %v failed: %s", args, core.LossyUTF8(output.Stderr))
		}
		return strings.TrimSpace(core.LossyUTF8(output.Stdout))
	}

	git(src, "init", "-b", "main")
	git(src, "config", "user.email", "test@example.com")
	git(src, "config", "user.name", "Test")
	requireNoError(t, os.WriteFile(filepath.Join(src, "hello.txt"), []byte("hello clone cache\n"), 0o666))
	git(src, "add", "hello.txt")
	git(src, "commit", "-m", "initial")
	commitOID := git(src, "rev-parse", "HEAD")

	// Create a packfile containing the commit and its tree/blob.
	packCommand := core.NewCommandSpec("git", []string{"-C", src, "pack-objects", "--stdout", "--revs"})
	packOutput, err := core.ProcessExecutor{}.ExecuteWithStdin(&packCommand, bytes.NewReader([]byte(commitOID+"\n")))
	requireNoError(t, err)
	if packOutput.Status != 0 {
		t.Fatalf("pack-objects status = %d", packOutput.Status)
	}
	if len(packOutput.Stdout) == 0 {
		t.Fatal("the pack is empty")
	}

	// Initialize an empty bare clone-cache mirror at the real
	// `.cache/mjolnir/git/mirrors/<key>/repo.git` layout and stream the pack.
	origin := "https://github.com/brokkai/example-repo.git"
	relativeMirror := buildcache.MirrorRepoRelativePath(origin)
	if !strings.HasPrefix(relativeMirror, ".cache/mjolnir/git/mirrors/") || !strings.HasSuffix(relativeMirror, "/repo.git") {
		t.Fatalf("unexpected mirror layout: %s", relativeMirror)
	}
	home := temp
	if runtime.GOOS == "windows" {
		home = `\\?\` + temp
		t.Setenv("USERPROFILE", home)
		resolved, ok := core.UserHome()
		if !ok || resolved != home {
			t.Fatalf("home=%q ok=%v", resolved, ok)
		}
		home = resolved
	}
	cache := hostCacheMirrorPath(hostCacheTargetLocal{}, home, relativeMirror)
	if runtime.GOOS == "windows" && strings.Contains(cache, "/") {
		t.Fatalf("verbatim path contains slash: %q", cache)
	}
	requireNoError(t, os.MkdirAll(cache, 0o777))
	git(cache, "init", "--bare")
	loaded, err := loadPackReaderIntoBareRepo(hostCacheTargetLocal{}, cache, bytes.NewReader(packOutput.Stdout), core.ProcessExecutor{})
	requireNoError(t, err)
	if !loaded {
		t.Fatal("existing bare clone cache mirror must accept the pack")
	}

	// Verify the commit object is now present in the clone cache mirror.
	if objectType := git(cache, "cat-file", "-t", commitOID); objectType != "commit" {
		t.Fatalf("object type = %q", objectType)
	}

	// Non-existent clone cache returns Ok(false).
	missing := filepath.Join(temp, "does-not-exist.git")
	loadedMissing, err := loadPackReaderIntoBareRepo(hostCacheTargetLocal{}, missing, bytes.NewReader(packOutput.Stdout), core.ProcessExecutor{})
	requireNoError(t, err)
	if loadedMissing {
		t.Fatal("a missing clone cache accepted the pack")
	}
}

func TestLoadSnapshotPackIntoCloneCacheSkipsArchiveWorkWhenNoEligiblePack(t *testing.T) {
	packPath := "git/project/origin-delta.pack"
	manifest := core.ArchiveManifest{Repositories: []core.RepositoryManifest{
		{Metadata: core.RepositoryMetadata{ID: "plain", Origin: "https://example.com/plain.git"}},
		{Metadata: core.RepositoryMetadata{ID: "originless"}, OriginDeltaPackPath: &packPath},
	}}
	missing := filepath.Join(t.TempDir(), "absent.hel.zip")
	loaded, err := LoadSnapshotPackIntoCloneCache(
		hostCacheSSHBare(hostCacheFixtureSSH(), "/srv/app", nil),
		missing,
		&manifest,
		failingSSHExecutor{},
	)
	requireNoError(t, err)
	if loaded != 0 {
		t.Fatalf("loaded = %d, want 0", loaded)
	}
}

func TestLoadSnapshotPackIntoCloneCacheImportsPackWithoutVerifyingArchiveAgain(t *testing.T) {
	fixture := newExportFixture(t, true)
	repository := exportOriginDeltaRepository(t, &fixture, fixture.base)
	input := CheckpointArchiveInput(exportSession, 0, []checkpoint.RepositorySnapshot{repository}, []core.NativeArtifact{})
	archivePath := filepath.Join(fixture.temp, "pack-cache.hel.zip")
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &input)
	requireNoError(t, err)
	if verified.Manifest.Repositories[0].OriginDeltaPackPath == nil {
		t.Fatal("the archive has no OriginDelta pack")
	}

	home := core.ShortTempDir(t)
	executor := newLocalSSH(home)
	remoteHome := executor.remoteHome(t)
	relativeMirror := buildcache.MirrorRepoRelativePath(repository.Metadata.Origin)
	cacheRepo := executor.hostPath(t, remoteHome+"/"+relativeMirror)
	requireNoError(t, os.MkdirAll(cacheRepo, 0o777))
	store.TestGit(cacheRepo, []string{"init", "--bare"})

	// Restore has already verified this archive. Corrupt the manifest entry
	// so a second full verification must fail, while the pack entry remains
	// readable through the ZIP central directory.
	raw, err := os.ReadFile(archivePath)
	requireNoError(t, err)
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	requireNoError(t, err)
	var manifestEntry *zip.File
	for _, file := range reader.File {
		if file.Name == "manifest.json" {
			manifestEntry = file
			break
		}
	}
	if manifestEntry == nil {
		t.Fatal("the archive has no manifest.json")
	}
	offset, err := manifestEntry.DataOffset()
	requireNoError(t, err)
	raw[offset] ^= 0xff
	requireNoError(t, os.WriteFile(archivePath, raw, 0o666))
	if _, err := checkpoint.VerifyArchiveStreaming(archivePath); err == nil {
		t.Fatal("the corrupted archive still verifies")
	}

	loaded, err := LoadSnapshotPackIntoCloneCache(
		hostCacheSSHBare(hostCacheFixtureSSH(), "/srv/app", nil),
		archivePath,
		&verified.Manifest,
		executor,
	)
	requireNoError(t, err)
	if loaded != 1 {
		t.Fatalf("loaded = %d, want 1", loaded)
	}
	if objectType := store.TestGit(cacheRepo, []string{"cat-file", "-t", repository.Metadata.HeadCommit}); objectType != "commit" {
		t.Fatalf("object type = %q, want commit", objectType)
	}
}

func TestDuplicateSha256RowsUseExclusivePathsWithoutDeletionRace(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_DUP_SHA_CHILD") {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	archive := filepath.Join(temp, "same.hel.zip")
	requireNoError(t, os.WriteFile(archive, []byte("identical archive content"), 0o666))
	sha, err := checkpoint.CheckpointSha256(archive)
	requireNoError(t, err)

	locator := hostCacheLocalBare(filepath.Join(temp, "worker"))
	pathA, err := PublishHostSnapshotCache("sess-a", locator, archive, sha)
	requireNoError(t, err)
	pathB, err := PublishHostSnapshotCache("sess-b", locator, archive, sha)
	requireNoError(t, err)
	if pathA == pathB {
		t.Fatal("each host_snapshot_cache row must own an exclusive path")
	}
	for _, path := range []string{pathA, pathB} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}

	// Destroying sess-a removes path_a without touching sess-b's path_b.
	warnings, err := CleanupSessionHostSnapshotCache("sess-a", core.ProcessExecutor{}, &core.Config{})
	requireNoError(t, err)
	if len(warnings) != 0 {
		t.Fatalf("%v", warnings)
	}
	if _, err := os.Stat(pathA); err == nil {
		t.Fatal("destroyed session's copy must be removed")
	}
	if _, err := os.Stat(pathB); err != nil {
		t.Fatal("other session's copy with the same sha256 must remain intact")
	}
	staged, err := TryStageHostSnapshotCache(core.ProcessExecutor{}, locator, "sess-b", sha, "/unused.hel.zip")
	requireNoError(t, err)
	if !staged {
		t.Fatal("sess-b must still be able to reuse its verified cached copy")
	}
}

func TestRecordingAStagingRowWakesTheExpiryTaskAndAmbiguousFailuresKeepCacheRows(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_WAKE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	home := t.TempDir()
	remoteHome := newLocalSSH(home).remoteHome(t)
	locator := hostCacheContainerLocator()

	// Recording wakes a task that is sleeping on an empty table.
	wakeup := HostSnapshotCacheWakeup()
	staging, _, sha := stageOnHost(t, home, "sess-w", "op-w")
	rowID, err := RecordHostStagingEntry("sess-w", locator, "op-w", staging, new(core.MachineID("fixture")))
	requireNoError(t, err)
	woken, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wakeup.Notified(woken); err != nil {
		t.Fatalf("recording a staging row must wake the expiry task: %v", err)
	}

	// A promotion that dies with an unknown outcome (status 255, as a
	// dropped SSH session reports) keeps the cache row even though no
	// probe can confirm the file; a status the script exits with before
	// writing anything (46) removes it.
	promote := func(executor *localSSH) (string, error) {
		return PromoteHostSnapshotCache(&HostCachePromotion{
			MachineID:       new(core.MachineID("fixture")),
			SessionID:       "sess-w",
			Locator:         locator,
			SourceHostPath:  staging,
			RemoveSource:    false,
			KnownRemoteHome: &remoteHome,
			SHA256:          sha,
			StagingRowID:    nil,
		}, executor)
	}
	writeShim(t, home, "mv", "exit 255")
	executor := newLocalSSH(home)
	_, err = promote(executor)
	if err == nil {
		t.Fatal("a promotion whose move died succeeded")
	}
	if text := alternateErrorText(err); !strings.Contains(text, "status 255") {
		t.Fatalf("%s", text)
	}
	cacheRows := func(session string) int {
		t.Helper()
		count := 0
		for _, row := range hostCacheRows(t, session) {
			if row.SHA256 == sha {
				count++
			}
		}
		return count
	}
	if count := cacheRows("sess-w"); count != 1 {
		t.Fatalf("unknown outcome keeps the cache row: %d", count)
	}
	// The script's trap removed its temporary file and empty directory.
	leftovers, err := os.ReadDir(filepath.Join(home, ".cache/mjolnir/snapshot-cache"))
	requireNoError(t, err)
	if len(leftovers) != 0 {
		t.Fatalf("%d entries remain", len(leftovers))
	}

	requireNoError(t, os.WriteFile(filepath.Join(home, staging), []byte("tampered"), 0o666))
	before := cacheRows("sess-w")
	if _, err := promote(executor); err == nil {
		t.Fatal("tampered staging was promoted")
	}
	if after := cacheRows("sess-w"); after != before {
		t.Fatalf("status 46 drops its own row: %d -> %d", before, after)
	}
	RetireHostStagingEntry(rowID)
}
