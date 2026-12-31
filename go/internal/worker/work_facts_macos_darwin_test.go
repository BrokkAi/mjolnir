package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A helper that the harness started a moment before it was ready and work that
// began a moment after it are told apart, although all of it happens within
// one second. With the whole-second ages of ps both counted as work, and a
// session with such a helper could never be parked.
func TestProcessAgesTellApartStartsWithinOneSecond(t *testing.T) {
	start := func() uint32 {
		t.Helper()
		command := exec.Command("/bin/sleep", "60")
		if err := core.SpawnChild(command); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = command.Process.Kill()
			_ = command.Wait()
		})
		return uint32(command.Process.Pid)
	}
	helper := start()
	time.Sleep(50 * time.Millisecond)
	readyMs := core.EpochMillis()
	time.Sleep(50 * time.Millisecond)
	work := start()

	table, err := readTable("start-times")
	if err != nil {
		t.Fatal(err)
	}
	readyAge := table.SampledMs - readyMs
	found := 0
	for _, row := range table.Rows {
		switch row.Pid {
		case helper:
			found++
			if row.AgeMs < readyAge+table.ResolutionMs {
				t.Errorf("the helper is %d ms old, readiness %d ms", row.AgeMs, readyAge)
			}
		case work:
			found++
			if row.AgeMs >= readyAge+table.ResolutionMs {
				t.Errorf("the work is %d ms old, readiness %d ms", row.AgeMs, readyAge)
			}
		}
	}
	if found != 2 {
		t.Fatalf("found %d of the 2 processes among %d", found, len(table.Rows))
	}
}

// proc_pidpath reads the kernel-owned vnode path, so exec -a cannot spoof
// Described.Exe on macOS, and a declared lazy helper launched through a
// symlinked managed harness install root is excluded while a spoofed process
// claiming that path in argv[0] is still reported.
func TestDarwinLazyHelperProvenanceUsesKernelExecutablePath(t *testing.T) {
	if os.Getenv("MJ_TEST_DARWIN_HELPER_SLEEP") == "1" {
		time.Sleep(time.Minute)
		return
	}
	root := t.TempDir()
	realRoot := filepath.Join(root, "real")
	binDir := filepath.Join(realRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Copy this test binary rather than /bin/sleep: Apple Silicon rejects
	// copied platform-signed system binaries with SIGKILL.
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(selfExe)
	if err != nil {
		t.Fatal(err)
	}
	helperReal := filepath.Join(binDir, "codex-code-mode-host")
	if err := os.WriteFile(helperReal, data, 0o755); err != nil {
		t.Fatal(err)
	}
	sleepPath, err := core.EvalSymlinks("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(root, "cache")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := core.EvalSymlinks(realRoot)
	if err != nil {
		t.Fatal(err)
	}
	wantHelperExe := filepath.Join(resolvedRoot, "bin", "codex-code-mode-host")

	start := func(extraEnv []string, name string, args ...string) uint32 {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Env = append(os.Environ(), extraEnv...)
		if err := core.SpawnChild(cmd); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return uint32(cmd.Process.Pid)
	}

	// Real helper launched through the symlinked install root.
	helperPid := start([]string{"MJ_TEST_DARWIN_HELPER_SLEEP=1"}, filepath.Join(linkRoot, "bin", "codex-code-mode-host"), "-test.run=^TestDarwinLazyHelperProvenanceUsesKernelExecutablePath$")
	// Unrelated /bin/sleep whose argv[0] is spoofed via exec -a to claim the
	// helper's exact canonical path inside the harness install root.
	spoofPid := start(nil, "/bin/sh", "-c", `exec -a "$1" /bin/sleep 60`, "_", wantHelperExe)

	// Wait until both processes have completed exec so proc_pidpath reflects
	// their final executables (not /bin/sh for spoofPid).
	var helperExe, spoofExe string
	for range 200 {
		h, hok := darwinProcessExecutablePath(helperPid)
		s, sok := darwinProcessExecutablePath(spoofPid)
		if hok && h == wantHelperExe && sok && s == sleepPath {
			helperExe, spoofExe = h, s
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if helperExe != wantHelperExe {
		t.Fatalf("helper proc_pidpath = %q, want %q", helperExe, wantHelperExe)
	}
	if spoofExe != sleepPath {
		t.Fatalf("spoofed proc_pidpath = %q, want %q (exec -a must not spoof exe)", spoofExe, sleepPath)
	}

	table, err := readTable("darwin-exe-provenance")
	if err != nil {
		t.Fatal(err)
	}
	findRow := func(pid uint32) ProcRow {
		t.Helper()
		for _, row := range table.Rows {
			if row.Pid == pid {
				return row
			}
		}
		t.Fatalf("pid %d missing from process table", pid)
		return ProcRow{}
	}
	helperRow := findRow(helperPid)
	spoofRow := findRow(spoofPid)
	helperDesc := table.Reader.describe(&helperRow)
	spoofDesc := table.Reader.describe(&spoofRow)
	if !helperDesc.ExeAuthoritative || helperDesc.Exe == nil || *helperDesc.Exe != wantHelperExe {
		t.Fatalf("helper described = %+v, want authoritative %q", helperDesc, wantHelperExe)
	}
	if !spoofDesc.ExeAuthoritative || spoofDesc.Exe == nil || *spoofDesc.Exe != sleepPath {
		t.Fatalf("spoof described = %+v, want authoritative %q", spoofDesc, sleepPath)
	}

	workerPid, harnessPid := uint32(4_000_000), uint32(4_000_001)
	rows := []ProcRow{
		{Pid: harnessPid, Ppid: workerPid, AgeMs: 800_000, Marker: WorkFactsMarkerAbsent},
		{Pid: helperPid, Ppid: harnessPid, AgeMs: 100, Marker: WorkFactsMarkerAbsent},
		{Pid: spoofPid, Ppid: harnessPid, AgeMs: 100, Marker: WorkFactsMarkerAbsent},
	}
	describe := func(row *ProcRow) Described {
		if row.Pid == harnessPid {
			return Described{Command: "codex app-server", Identity: "boot:harness"}
		}
		return table.Reader.describe(row)
	}
	scanWith := func(installRoot string) []uint32 {
		facts := selectProcesses(rows, &ScanContext{
			WorkerPID:      workerPid,
			HarnessAgeMs:   700_000,
			Launch:         workFactsFirstLaunch,
			HarnessRoot:    installRoot,
			HarnessHelpers: []core.LazyHelper{{Exe: "codex-code-mode-host"}},
			ResolutionMs:   0,
		}, describe)
		return workFactsShownPids(&facts)
	}
	// Resolved install root excludes the real lazy helper but still reports
	// the exec -a spoofed process.
	if got := scanWith(resolvedRoot); len(got) != 1 || got[0] != spoofPid {
		t.Fatalf("resolved root: shown %v, want only spoofed pid %d", got, spoofPid)
	}
	// Unresolved symlinked install root excludes neither.
	if got := scanWith(linkRoot); len(got) != 2 {
		t.Fatalf("unresolved root: shown %v, want both pids reported", got)
	}
	// ownExecutablePath uses the same kernel-owned proc_pidpath source.
	ownPath, ownOK := darwinProcessExecutablePath(uint32(os.Getpid()))
	own := ownExecutablePath()
	if !ownOK || own == nil || *own != ownPath {
		t.Fatalf("ownExecutablePath() = %v, want %q (ok=%t)", own, ownPath, ownOK)
	}
}
