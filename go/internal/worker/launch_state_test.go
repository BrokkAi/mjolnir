package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func launchTestSettings(name string) []byte {
	body, err := json.Marshal(map[string]any{
		"session_id": name, "harness": "codex", "bridge_command": "codex-acp",
		"bridge_args": []string{}, "environment": map[string]string{}, "cwd": "/workspace",
		"execution_policy": "configured_approvals",
	})
	if err != nil {
		panic(err)
	}
	return body
}

func publishFixture(root string, revision uint64, state LaunchState, operationID, buildID string, input []byte) (LaunchResult, error) {
	digest := sha256.Sum256(input)
	return PublishSettingsLaunch(root, revision, state, operationID, buildID, input, hex.EncodeToString(digest[:]))
}

// seedPendingLaunch constructs a pre-existing record for reload crash tests.
func seedPendingLaunch(t *testing.T, root string, record LaunchRecord) {
	t.Helper()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	record.State = LaunchPending
	if err := owner.writeLaunchRecord(record); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationRejectsInvalidSettingsBeforeRootCreation(t *testing.T) {
	for _, input := range [][]byte{nil, []byte(`{"session_id":"partial"}`)} {
		root := filepath.Join(t.TempDir(), "root")
		digest := sha256.Sum256(input)
		if _, err := PublishSettingsLaunch(root, 0, "", "worker-owner-invalid", "build-a", input, hex.EncodeToString(digest[:])); err == nil {
			t.Fatal("invalid settings were accepted")
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("invalid publication touched root: %v", err)
		}
	}
}

func TestPendingLaunchMustBeRevokedBeforeSupersession(t *testing.T) {
	root := t.TempDir()
	first := launchTestSettings("first")
	second := launchTestSettings("second")
	result, err := publishFixture(root, 0, "", "worker-owner-first", "build-a", first)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish first = %s, %v", result, err)
	}
	result, err = publishFixture(root, 2, LaunchPending, "worker-owner-second", "build-b", second)
	if err != nil || result != LaunchNeedsRevocation {
		t.Fatalf("publish successor = %s, %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, core.FencedWorkerSettingsFile)); err != nil || string(data) != string(first) {
		t.Fatalf("current settings changed: %q %v", data, err)
	}
	if result, err = RevokeLaunch(root, 2, LaunchPending, "worker-owner-first"); err != nil || result != LaunchDidRevoke {
		t.Fatalf("revoke = %s, %v", result, err)
	}
	if result, err = publishFixture(root, 3, LaunchRevoked, "worker-owner-second", "build-b", second); err != nil || result != LaunchPublished {
		t.Fatalf("publish revoked successor = %s, %v", result, err)
	}
}

func TestConfiguredLaunchSnapshotsAndRetiresLegacySettings(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "launch.json")
	firstSettings := launchTestSettings("first")
	secondSettings := launchTestSettings("second")
	if err := os.WriteFile(legacy, firstSettings, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "worker-owner-first", "build-a", firstSettings)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	first, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy settings remain: %v", err)
	}
	settings := filepath.Join(root, core.FencedWorkerSettingsFile)
	if err := os.WriteFile(settings, secondSettings, 0600); err != nil {
		t.Fatal(err)
	}
	result, err = publishFixture(root, first.Revision, first.State, first.OperationID, first.BuildID, secondSettings)
	if err != nil || result != LaunchPublished {
		t.Fatalf("reobserve = %s, %v", result, err)
	}
	if body, err := os.ReadFile(first.BootInputs); err != nil || string(body) != string(firstSettings) {
		t.Fatalf("first snapshot = %q, %v", body, err)
	}
	result, err = RevokeLaunch(root, first.Revision, LaunchPending, first.OperationID)
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("revoke = %s, %v", result, err)
	}
	result, err = publishFixture(root, first.Revision+1, LaunchRevoked, "worker-owner-second", "build-b", secondSettings)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish successor = %s, %v", result, err)
	}
	second, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(second.BootInputs); err != nil || string(body) != string(secondSettings) {
		t.Fatalf("second snapshot = %q, %v", body, err)
	}
}

func TestConfiguredLaunchResumesAfterLegacySettingsMove(t *testing.T) {
	root := t.TempDir()
	settings := filepath.Join(root, core.FencedWorkerSettingsFile)
	input := launchTestSettings("already-moved")
	if err := os.WriteFile(settings, input, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "worker-owner-recovery", "build-a", input)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(record.BootInputs); err != nil || string(body) != string(input) {
		t.Fatalf("snapshot = %q, %v", body, err)
	}
}

func TestEmptyRevisionBarrierStillRunsCutover(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "launch.json")
	if err := os.WriteFile(legacy, launchTestSettings("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := RevokeLaunch(root, 0, "", "")
	if err != nil || result != LaunchDidRevoke {
		t.Fatalf("empty revocation = %s, %v", result, err)
	}
	result, err = RevokeLaunch(root, 1, LaunchRevoked, "")
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("wrong-state revocation = %s, %v", result, err)
	}
	result, err = publishFixture(root, 0, "", "worker-owner-delayed", "build-a", launchTestSettings("delayed"))
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("delayed publication = %s, %v", result, err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("revocation did not finish cutover: %v", err)
	}
	result, err = publishFixture(root, 1, LaunchCutover, "worker-owner-first", "build-a", launchTestSettings("desired"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy path survived first publication: %v", err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.Revision != 2 || record.OperationID != "worker-owner-first" {
		t.Fatalf("record = %#v, %v", record, err)
	}
}

func TestRevokingAcceptedLaunchAdvancesRevision(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-first", BuildID: "build-a", BootInputs: "boot", IncludedReloadID: "reload-first"})
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err := owner.AcceptLaunch(1, "worker-owner-first", "build-a", "boot")
	owner.Release()
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	result, err = RevokeLaunch(root, 2, LaunchAccepted, "worker-owner-first")
	if err != nil || result != LaunchAlreadyAccepted {
		t.Fatalf("revoke = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.Revision != 3 || record.State != LaunchAccepted || record.IncludedReloadID != "reload-first" {
		t.Fatalf("record = %#v, %v", record, err)
	}
}

func TestRevokingRevokedLaunchAdvancesRevision(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-first", BuildID: "build-a", BootInputs: "boot", IncludedReloadID: "reload-first"})
	if result, err := RevokeLaunch(root, 1, LaunchPending, "worker-owner-first"); err != nil || result != LaunchDidRevoke {
		t.Fatalf("first revoke = %s, %v", result, err)
	}
	if result, err := RevokeLaunch(root, 2, LaunchRevoked, "worker-owner-first"); err != nil || result != LaunchAlreadyRevoked {
		t.Fatalf("second revoke = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.Revision != 3 || record.State != LaunchRevoked || record.IncludedReloadID != "reload-first" {
		t.Fatalf("record = %#v, %v", record, err)
	}
}

func TestSettingsChangesSerializeRevisionAdvances(t *testing.T) {
	root := t.TempDir()
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-first", BuildID: "build-a", BootInputs: "boot", IncludedReloadID: "reload-first"})
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if result, err := owner.AcceptLaunch(1, "worker-owner-first", "build-a", "boot"); err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	var group sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			errors <- owner.AdvanceSettingsRevision()
		}()
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.Revision != 18 || record.State != LaunchAccepted || record.IncludedReloadID != "reload-first" {
		t.Fatalf("record = %#v, %v", record, err)
	}
}

func TestAcceptedLaunchWritesFrozenControlIdentity(t *testing.T) {
	root := t.TempDir()
	input := launchTestSettings("fixture")
	result, err := publishFixture(root, 0, "", "worker-owner-control", "build-a", input)
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs); err != nil || result != LaunchDidAccept {
		t.Fatalf("accept = %s, %v", result, err)
	}
	if err := owner.WriteControlIdentity(); err != nil {
		t.Fatal(err)
	}
	pid, birth, ok := rawStartupRecord(root)
	if !ok || pid != uint32(os.Getpid()) {
		t.Fatalf("control identity = %d / %q / %v", pid, birth, ok)
	}
	if actual, err := core.ProcessBirthIdentity(pid); err != nil || birth != actual {
		t.Fatalf("control process birth = %q, actual %q, %v", birth, actual, err)
	}
}

func TestLaunchStateCAS(t *testing.T) {
	root := t.TempDir()
	input := launchTestSettings("fixture")
	firstID, secondID := "worker-owner-a", "worker-owner-b"
	check := func(got LaunchResult, err error, want LaunchResult) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("got %s %v, want %s", got, err, want)
		}
	}
	r, e := publishFixture(root, 0, "", firstID, "digest", input)
	check(r, e, LaunchPublished)
	record, e := ReadLaunchRecord(root)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(root, ".worker-launch-state.json.orphan.tmp"), []byte("{"), 0600); e != nil {
		t.Fatal(e)
	}
	owner, e := WorkerRootOwnerAcquire(root)
	if e != nil {
		t.Fatal(e)
	}
	r, e = owner.AcceptLaunch(2, "worker-owner-wrong", "digest", record.BootInputs)
	check(r, e, LaunchUnexpectedRevision)
	r, e = owner.AcceptLaunch(2, firstID, "digest", "wrong")
	check(r, e, LaunchUnexpectedRevision)
	r, e = owner.AcceptLaunch(2, firstID, "digest", record.BootInputs)
	check(r, e, LaunchDidAccept)
	owner.Release()
	r, e = publishFixture(root, 3, LaunchAccepted, firstID, "digest", input)
	check(r, e, LaunchAlreadyAccepted)
	r, e = publishFixture(root, 3, LaunchAccepted, secondID, "digest", input)
	check(r, e, LaunchPublished)
	r, e = publishFixture(root, 3, LaunchAccepted, "worker-owner-stale", "digest", input)
	check(r, e, LaunchUnexpectedRevision)
	r, e = RevokeLaunch(root, 4, LaunchPending, secondID)
	check(r, e, LaunchDidRevoke)
	r, e = publishFixture(root, 3, LaunchAccepted, "worker-owner-c", "digest", input)
	check(r, e, LaunchUnexpectedRevision)
	r, e = publishFixture(root, 5, LaunchRevoked, secondID, "digest", input)
	check(r, e, LaunchAlreadyRevoked)
	rec, e := ReadLaunchRecord(root)
	if e != nil || rec.State != LaunchRevoked || rec.Revision != 5 {
		t.Fatalf("record: %+v %v", rec, e)
	}
}
func TestLaunchStateConcurrent(t *testing.T) {
	root := t.TempDir()
	input := launchTestSettings("concurrent")
	var wg sync.WaitGroup
	results := make(chan LaunchResult, 32)
	errs := make(chan error, 32)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e := publishFixture(root, 0, "", fmt.Sprintf("worker-owner-%d", i), "d", input)
			results <- r
			errs <- e
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	n := 0
	for r := range results {
		if r == LaunchPublished {
			n++
		} else if r != LaunchOccupied && r != LaunchUnexpectedRevision {
			t.Fatal(r)
		}
	}
	if n != 1 {
		t.Fatalf("published %d", n)
	}
	rec, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	results = make(chan LaunchResult, 32)
	errs = make(chan error, 32)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e := RevokeLaunch(root, rec.Revision, rec.State, rec.OperationID)
			results <- r
			errs <- e
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	n = 0
	for r := range results {
		if r == LaunchDidRevoke {
			n++
		} else if r != LaunchOccupied && r != LaunchUnexpectedRevision {
			t.Fatal(r)
		}
	}
	if n != 1 {
		t.Fatalf("revoked %d", n)
	}
}
func TestLaunchStateHeldProcess(t *testing.T) {
	if root := os.Getenv("MJ_LAUNCH_LOCK_TEST"); root != "" {
		owner, err := WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Release()
		fmt.Println("locked")
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
		return
	}
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchStateHeldProcess$")
	cmd.Env = append(os.Environ(), "MJ_LAUNCH_LOCK_TEST="+root)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	var line string
	if _, err = fmt.Fscanln(stdout, &line); err != nil || line != "locked" {
		t.Fatalf("child: %q %v", line, err)
	}
	r, err := publishFixture(root, 0, "", "worker-owner-a", "d", launchTestSettings("fixture"))
	if err != nil || r != LaunchOccupied {
		t.Fatalf("occupied: %s %v", r, err)
	}
}

func TestLaunchStateSharedProbe(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	owner.Release()
	held := make(chan struct{})
	release := make(chan struct{})
	probeDone := make(chan error, 1)
	go func() {
		probe, err := WorkerRootOwnerProbeUnlocked(root, func() struct{} { close(held); <-release; return struct{}{} })
		if err == nil && probe.Kind != RootLockUnlocked {
			err = fmt.Errorf("probe kind %v", probe.Kind)
		}
		probeDone <- err
	}()
	select {
	case <-held:
	case err := <-probeDone:
		t.Fatalf("probe ended before acquiring shared lock: %v", err)
	}
	done := make(chan struct {
		result LaunchResult
		err    error
	}, 1)
	go func() {
		result, err := publishFixture(root, 0, "", "worker-owner-id", "digest", launchTestSettings("fixture"))
		done <- struct {
			result LaunchResult
			err    error
		}{result, err}
	}()
	// A real probe finishes well inside the existing allowance.
	time.Sleep(25 * time.Millisecond)
	close(release)
	if err := <-probeDone; err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.result != LaunchPublished {
		t.Fatalf("publish during probe: %s %v", got.result, got.err)
	}
}

func TestLaunchStateLegacySocket(t *testing.T) {
	root := t.TempDir()
	listener := testListenLocal(t, filepath.Join(root, "control.sock"))
	defer listener.Close()
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.Close()
		}
		accepted <- err
	}()
	result, err := publishFixture(root, 0, "", "worker-owner-id", "digest", launchTestSettings("fixture"))
	if err != nil || result != LaunchOccupied {
		t.Fatalf("legacy socket: %s %v", result, err)
	}
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.Revision != 0 {
		t.Fatalf("unexpected state: %+v %v", record, err)
	}
}

// Readers of a replaceable record must not prevent its replacement on Windows.
func TestLaunchStateConcurrentReader(t *testing.T) {
	root := t.TempDir()
	input := launchTestSettings("fixture")
	result, err := publishFixture(root, 0, "", "worker-owner-initial", "digest", input)
	if err != nil || result != LaunchPublished {
		t.Fatalf("initial publish: %s %v", result, err)
	}
	stop := make(chan struct{})
	ready := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		first := true
		for {
			_, err := ReadLaunchRecord(root)
			if err != nil {
				readDone <- err
				return
			}
			if first {
				close(ready)
				first = false
			}
			select {
			case <-stop:
				readDone <- nil
				return
			default:
			}
		}
	}()
	select {
	case <-ready:
	case err := <-readDone:
		t.Fatalf("initial read: %v", err)
	}
	defer func() {
		close(stop)
		if err := <-readDone; err != nil {
			t.Errorf("read launch state: %v", err)
		}
	}()
	revision := uint64(2)
	id := "worker-owner-initial"
	for i := range 100 {
		result, err = RevokeLaunch(root, revision, LaunchPending, id)
		if err != nil || result != LaunchDidRevoke {
			t.Fatalf("revoke %d: %s %v", i, result, err)
		}
		revision++
		id = fmt.Sprintf("worker-owner-%d", i)
		result, err = publishFixture(root, revision, LaunchRevoked, id, "digest", input)
		if err != nil || result != LaunchPublished {
			t.Fatalf("publish %d: %s %v", i, result, err)
		}
		revision++
	}
}

func TestCutoverStateResumesPublication(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%t", moved), func(t *testing.T) {
			root := t.TempDir()
			input := launchTestSettings("legacy")
			if err := os.WriteFile(filepath.Join(root, "launch.json"), input, 0600); err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover}); err != nil {
				t.Fatal(err)
			}
			result, err := owner.AcceptLaunch(1, "worker-owner-a", "build", "boot")
			if err != nil || result != LaunchUnexpectedRevision {
				t.Fatalf("accept = %s %v", result, err)
			}
			owner.Release()
			if moved {
				if err := cutoverLegacyLaunch(root); err != nil {
					t.Fatal(err)
				}
			}
			path, err := core.CurrentLocalWorkerSettingsPath(root)
			if err != nil || path != filepath.Join(root, core.FencedWorkerSettingsFile) {
				t.Fatalf("settings path = %s %v", path, err)
			}
			result, err = publishFixture(root, 1, LaunchCutover, "worker-owner-a", "build", input)
			if err != nil || result != LaunchPublished {
				t.Fatalf("publication = %s %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(root, "launch.json")); !os.IsNotExist(err) {
				t.Fatalf("legacy settings: %v", err)
			}
		})
	}
}

func TestFinishCutoverIsRepeatable(t *testing.T) {
	root := t.TempDir()
	settings := launchTestSettings("legacy")
	if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover}); err != nil {
		t.Fatal(err)
	}
	owner.Release()
	for i := 0; i < 2; i++ {
		result, err := FinishCutover(root)
		if err != nil || result != LaunchPublished {
			t.Fatalf("finish = %s, %v", result, err)
		}
		got, err := os.ReadFile(filepath.Join(root, core.FencedWorkerSettingsFile))
		if err != nil || string(got) != string(settings) {
			t.Fatalf("settings = %s, %v", got, err)
		}
	}
}

// An accepted worker can read its layout without finishing a cutover itself.
func TestAcceptedWorkerNeverObservesCutover(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover}); err != nil {
		t.Fatal(err)
	}
	result, err := owner.AcceptLaunch(1, "worker-owner-a", "build", "boot")
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("accept cutover = %s, %v", result, err)
	}
	owner.Release()
	result, err = publishFixture(root, 1, LaunchCutover, "worker-owner-a", "build", launchTestSettings("destination"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil || record.State != LaunchPending {
		t.Fatalf("published record = %+v, %v", record, err)
	}
	owner, err = WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	result, err = owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept published = %s, %v", result, err)
	}
	record, err = ReadLaunchRecord(root)
	if err != nil || record.State != LaunchAccepted {
		t.Fatalf("accepted record = %+v, %v", record, err)
	}
}

func TestStandaloneCutoverRefusesAnOccupiedRoot(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if err := owner.writeLaunchRecord(LaunchRecord{State: LaunchCutover}); err != nil {
		t.Fatal(err)
	}
	if err := SettleStandaloneRoot(root); err == nil || !strings.Contains(err.Error(), "occupied") {
		t.Fatalf("settle = %v", err)
	}
}

// A crash after publishing the record can leave the included reload marker.
func TestFinishCutoverSettlesIncludedReload(t *testing.T) {
	for _, included := range []bool{true, false} {
		t.Run(fmt.Sprintf("included=%v", included), func(t *testing.T) {
			root := t.TempDir()
			candidates := filepath.Join(root, core.FencedReloadCandidatesDir)
			if err := os.MkdirAll(filepath.Join(candidates, "candidate"), 0700); err != nil {
				t.Fatal(err)
			}
			pending := core.PendingInPlaceReload{OperationID: "reload", CandidateID: "candidate"}
			body, err := json.Marshal(pending)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, core.FencedPendingReloadFile)
			if err := os.WriteFile(marker, body, 0600); err != nil {
				t.Fatal(err)
			}
			id := "other"
			if included {
				id = "reload"
			}
			seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-first", BuildID: "build", BootInputs: "boot", IncludedReloadID: id})
			for i := 0; i < 2; i++ {
				if result, err := FinishCutover(root); err != nil || result != LaunchPublished {
					t.Fatalf("finish = %s, %v", result, err)
				}
			}
			_, err = os.Stat(marker)
			if included && !os.IsNotExist(err) || !included && err != nil {
				t.Fatalf("marker stat: %v", err)
			}
			name := "candidate"
			if included {
				name = retiredCandidateName(name)
			}
			if _, err := os.Stat(filepath.Join(candidates, name)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationSweepsInterruptedBootSnapshot(t *testing.T) {
	root := t.TempDir()
	orphan := filepath.Join(root, "worker-boot-worker-owner-abandoned.json")
	if err := os.WriteFile(orphan, []byte("credentials"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := publishFixture(root, 0, "", "worker-owner-next", "build", launchTestSettings("next"))
	if err != nil || result != LaunchPublished {
		t.Fatalf("publish = %s, %v", result, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("abandoned snapshot remains: %v", err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record.BootInputs); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeOnlyClearsOwnedCloudLogin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		environment map[string]string
		kind        string
		clear       bool
	}{
		{"target cloud", nil, "owned", true},
		{"bare profile resolved from cwd", nil, "relative", false},
		{"linked common ancestor", nil, "ancestor", true},
		{"owned bare profile through linked common ancestor", nil, "bare-ancestor", true},
		{"profile linked within worker root", nil, "internal-link", false},
		{"absolute container", nil, "container", true},
		{"relative remote", nil, "remote", true},
		{"linked profiles parent", nil, "parent", false},
		{"linked sibling home", nil, "sibling", false},
		{"wrong ID", nil, "wrong", false},
		{"invalid layout", nil, "layout", false},
		{"invalid ID", nil, "invalid", false},
		{"traversal", nil, "traversal", false},
		{"profile overrides target", map[string]string{"CLAUDE_CODE_USE_VERTEX": "0"}, "owned", false},
		{"token", map[string]string{"CLAUDE_CODE_USE_VERTEX": "0", "ANTHROPIC_AUTH_TOKEN": "token"}, "owned", false},
		{"linked home", nil, "linked", false},
		{"personal home", nil, "personal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "0123456789abcdef0123456789abcdef"
			root := t.TempDir()
			home := filepath.Join(root, "profile")
			personal := filepath.Join(t.TempDir(), "profile")
			t.Chdir(filepath.Dir(personal))
			writeLogin := func(dir string) string {
				t.Helper()
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				login := filepath.Join(dir, ".credentials.json")
				if err := os.WriteFile(login, []byte("native"), 0600); err != nil {
					t.Fatal(err)
				}
				return login
			}
			personalLogin := writeLogin(personal)
			var login string
			switch tc.kind {
			case "ancestor", "bare-ancestor", "container", "remote", "parent", "sibling", "wrong", "layout", "invalid", "traversal":
				base := filepath.Join(filepath.Dir(personal), "var", "lib", "hel")
				if tc.kind == "ancestor" || tc.kind == "bare-ancestor" {
					dir := filepath.Dir(personal)
					runtimeRelayMust(t, core.InstallDirectoryLink(t.TempDir(), filepath.Join(dir, "var")))
				}
				if tc.kind == "remote" || tc.kind == "traversal" {
					base = filepath.Join(".local", "share", "hel")
				}
				workerID, profileID := id, id
				if tc.kind == "wrong" {
					profileID = "abcdef0123456789abcdef0123456789"
				}
				if tc.kind == "invalid" {
					workerID, profileID = "short", "short"
				}
				root = filepath.Join(base, "workers", workerID)
				if tc.kind == "layout" {
					root = filepath.Join(base, "sessions", workerID)
				}
				if err := os.MkdirAll(root, 0700); err != nil {
					t.Fatal(err)
				}
				profiles := filepath.Join(base, "profiles")
				home = filepath.Join(profiles, profileID)
				switch tc.kind {
				case "parent":
					login = writeLogin(filepath.Join(personal, profileID))
					if err := core.InstallDirectoryLink(personal, profiles); err != nil {
						t.Fatal(err)
					}
				case "sibling":
					if err := os.MkdirAll(profiles, 0700); err != nil {
						t.Fatal(err)
					}
					if err := core.InstallDirectoryLink(personal, home); err != nil {
						t.Fatal(err)
					}
				case "bare-ancestor":
					home = filepath.Join(root, "profile")
					login = writeLogin(home)
				case "traversal":
					login = writeLogin(home)
					home = profiles + filepath.FromSlash("/"+id+"/../"+id)
				default:
					login = writeLogin(home)
				}
			case "internal-link":
				other := filepath.Join(root, "other")
				login = writeLogin(other)
				if err := core.InstallDirectoryLink(other, home); err != nil {
					t.Fatal(err)
				}
			case "personal":
				home = personal
			case "linked":
				if err := core.InstallDirectoryLink(personal, home); err != nil {
					t.Fatal(err)
				}
			default:
				login = writeLogin(home)
				if tc.kind == "relative" {
					home = "profile"
				}
			}
			unrelated := filepath.Join(home, "unrelated.txt")
			if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			runtimeRelayMust(t, err)
			defer owner.Release()
			launch := launchConfig(home)
			launch.Harness = core.HarnessKindClaude
			launch.TargetEnvironment["CLAUDE_CODE_USE_VERTEX"] = "1"
			launch.Environment = tc.environment
			runtimeRelayMust(t, clearUnusedClaudeLogin(owner.Root(), &launch))
			if data, err := os.ReadFile(personalLogin); err != nil || string(data) != "native" {
				t.Errorf("personal login = %q, %v", data, err)
			}
			if data, err := os.ReadFile(unrelated); err != nil || string(data) != "keep" {
				t.Errorf("unrelated file = %q, %v", data, err)
			}
			if login == "" {
				return
			}
			data, err := os.ReadFile(login)
			if tc.clear {
				if !os.IsNotExist(err) {
					t.Fatalf("cloud login remains: %v", err)
				}
			} else if err != nil || string(data) != "native" {
				t.Fatalf("expected native login to survive, got %q, %v", data, err)
			}
		})
	}
}

func TestClaudePublicationPreservesLogin(t *testing.T) {
	const op = "worker-owner-claude"
	for _, name := range []string{"failed", "pending and revoked"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "profile")
			runtimeRelayMkdirAll(t, home)
			login := filepath.Join(home, ".credentials.json")
			runtimeRelayWriteFile(t, login, []byte("native"))
			launch := launchConfig(home)
			launch.Harness = core.HarnessKindClaude
			launch.TargetEnvironment["CLAUDE_CODE_USE_VERTEX"] = "1"
			input, err := json.Marshal(launch)
			runtimeRelayMust(t, err)
			if name == "failed" {
				runtimeRelayMkdirAll(t, filepath.Join(root, "worker-boot-"+op+".json"))
			}
			check := func(stage string) {
				t.Helper()
				if data, err := os.ReadFile(login); err != nil || string(data) != "native" {
					t.Errorf("%s login = %q, %v", stage, data, err)
				}
			}
			result, err := publishFixture(root, 0, "", op, "build", input)
			if name == "failed" {
				if err == nil || !strings.Contains(err.Error(), "snapshot worker settings") {
					t.Fatalf("publish = %s, %v", result, err)
				}
				check("failed")
				return
			}
			if err != nil || result != LaunchPublished {
				t.Fatalf("publish = %s, %v", result, err)
			}
			check("pending")
			if result, err := RevokeLaunch(root, 2, LaunchPending, op); err != nil || result != LaunchDidRevoke {
				t.Fatalf("revoke = %s, %v", result, err)
			}
			check("revoked")
		})
	}
}

func TestPublicationPreservesOnlyStartedParkedMove(t *testing.T) {
	for _, phase := range []string{"absent", "started", "final"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			fresh := launchTestSettings(runtimeRelayTestsSessionID)
			initial := []byte(strings.Replace(string(fresh), `"cwd":"/workspace"`, `"cwd":"/old","parked_move":{"operation_id":"move-a","prompt_context":"handoff"}`, 1))
			var config core.WorkerLaunchConfig
			if err := json.Unmarshal(initial, &config); err != nil || config.ParkedMove == nil {
				t.Fatalf("initial settings: %v", err)
			}
			if result, err := publishFixture(root, 0, "", "worker-owner-first", "build", initial); err != nil || result != LaunchPublished {
				t.Fatalf("publish: %s %v", result, err)
			}
			record, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				t.Fatal(err)
			}
			result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
			owner.Release()
			if err != nil || result != LaunchDidAccept {
				t.Fatalf("accept: %s %v", result, err)
			}
			relay, err := openRelayForHarnessWithParkedMove(t, root, runtimeRelayTestsSessionID, "1.0.0", core.HarnessKindCodex, nil, config.ParkedMove)
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "started":
				err = relay.BeginPendingParkedMove()
			case "final":
				err = relay.CompletePendingParkedMove()
			}
			relay.Shutdown()
			if err != nil {
				t.Fatal(err)
			}
			record, err = ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			if phase == "started" {
				conflict := []byte(strings.Replace(string(initial), "move-a", "move-b", 1))
				if _, err := publishFixture(root, record.Revision, record.State, "worker-owner-conflict", "build", conflict); err == nil {
					t.Fatal("replaced started move")
				}
			}
			if result, err := publishFixture(root, record.Revision, record.State, "worker-owner-second", "build", fresh); err != nil || result != LaunchPublished {
				t.Fatalf("restart: %s %v", result, err)
			}
			record, err = ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{filepath.Join(root, core.FencedWorkerSettingsFile), record.BootInputs} {
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if phase != "started" {
					if string(body) != string(fresh) {
						t.Fatalf("unexpected settings: %s", body)
					}
					continue
				}
				var got core.WorkerLaunchConfig
				if err := json.Unmarshal(body, &got); err != nil || !reflect.DeepEqual(got.ParkedMove, config.ParkedMove) || !strings.Contains(string(body), `"cwd":"/workspace"`) {
					t.Fatalf("restart settings %s: %v", body, err)
				}
			}
		})
	}
}

func TestPublicationRefusesADistinctMoveWhileOneIsStartedAndAllowsTheSameOne(t *testing.T) {
	root := t.TempDir()
	fresh := launchTestSettings(runtimeRelayTestsSessionID)
	withMove := func(id string) []byte {
		return []byte(strings.Replace(string(fresh), `"cwd":"/workspace"`, `"cwd":"/workspace","parked_move":{"operation_id":"`+id+`","prompt_context":"resume note"}`, 1))
	}
	first := withMove("move-a")
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(first, &config); err != nil || config.ParkedMove == nil {
		t.Fatalf("initial settings: %v", err)
	}
	if result, err := publishFixture(root, 0, "", "worker-owner-first", "build", first); err != nil || result != LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
	owner.Release()
	if err != nil || result != LaunchDidAccept {
		t.Fatalf("accept: %s %v", result, err)
	}
	relay, err := openRelayForHarnessWithParkedMove(t, root, runtimeRelayTestsSessionID, "1.0.0", core.HarnessKindCodex, nil, config.ParkedMove)
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.BeginPendingParkedMove(); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	record, err = ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(root, core.FencedWorkerSettingsFile)
	before := runtimeRelayReadFile(t, settings)

	// A distinct pending Move is refused and leaves the started one in place.
	_, err = publishFixture(root, record.Revision, record.State, "worker-owner-distinct", "build", withMove("move-b"))
	if err == nil || !strings.Contains(err.Error(), "launch conflicts with unfinished Move move-a") {
		t.Fatalf("distinct Move: %v", err)
	}
	if after := runtimeRelayReadFile(t, settings); string(after) != string(before) {
		t.Fatalf("a refused publication changed the settings: %s", after)
	}
	same, err := ReadLaunchRecord(root)
	if err != nil || same.Revision != record.Revision || same.OperationID != record.OperationID {
		t.Fatalf("a refused publication changed the record: %#v, %v", same, err)
	}

	// The same Move may be published again, as a retry of its own launch.
	if result, err := publishFixture(root, record.Revision, record.State, "worker-owner-same", "build", first); err != nil || result != LaunchPublished {
		t.Fatalf("same Move: %s %v", result, err)
	}
	next, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{settings, next.BootInputs} {
		var got core.WorkerLaunchConfig
		if err := json.Unmarshal(runtimeRelayReadFile(t, path), &got); err != nil || !reflect.DeepEqual(got.ParkedMove, config.ParkedMove) {
			t.Fatalf("settings %s: %v", path, err)
		}
	}
}

func TestPublicationTakesTheStartedParkedMoveFromThePreviousBootInputs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		damage  func(t *testing.T, root string, record LaunchRecord, fresh []byte)
		wantErr bool
	}{
		// A profile install writes fresh settings before the next publication.
		{"settings restaged", func(t *testing.T, root string, _ LaunchRecord, fresh []byte) {
			if err := os.WriteFile(filepath.Join(root, core.FencedWorkerSettingsFile), fresh, 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		// An earlier release could unlink the snapshot before replacing the record.
		{"boot inputs removed", func(t *testing.T, _ string, record LaunchRecord, _ []byte) {
			if err := os.Remove(record.BootInputs); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"boot inputs unreadable", func(t *testing.T, _ string, record LaunchRecord, _ []byte) {
			if err := os.Remove(record.BootInputs); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(record.BootInputs, 0700); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			fresh := launchTestSettings(runtimeRelayTestsSessionID)
			initial := []byte(strings.Replace(string(fresh), `"cwd":"/workspace"`, `"cwd":"/old","parked_move":{"operation_id":"move-a","prompt_context":"handoff"}`, 1))
			var config core.WorkerLaunchConfig
			if err := json.Unmarshal(initial, &config); err != nil || config.ParkedMove == nil {
				t.Fatalf("initial settings: %v", err)
			}
			if result, err := publishFixture(root, 0, "", "worker-owner-first", "build", initial); err != nil || result != LaunchPublished {
				t.Fatalf("publish: %s %v", result, err)
			}
			record, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				t.Fatal(err)
			}
			result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
			owner.Release()
			if err != nil || result != LaunchDidAccept {
				t.Fatalf("accept: %s %v", result, err)
			}
			relay, err := openRelayForHarnessWithParkedMove(t, root, runtimeRelayTestsSessionID, "1.0.0", core.HarnessKindCodex, nil, config.ParkedMove)
			if err != nil {
				t.Fatal(err)
			}
			err = relay.BeginPendingParkedMove()
			relay.Shutdown()
			if err != nil {
				t.Fatal(err)
			}
			record, err = ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			tc.damage(t, root, record, fresh)
			result, err = publishFixture(root, record.Revision, record.State, "worker-owner-second", "build", fresh)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "read prior parked Move") {
					t.Fatalf("publish = %s, %v", result, err)
				}
				return
			}
			if err != nil || result != LaunchPublished {
				t.Fatalf("restart: %s %v", result, err)
			}
			next, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{filepath.Join(root, core.FencedWorkerSettingsFile), next.BootInputs} {
				var got core.WorkerLaunchConfig
				if err := json.Unmarshal(runtimeRelayReadFile(t, path), &got); err != nil || !reflect.DeepEqual(got.ParkedMove, config.ParkedMove) {
					t.Fatalf("%s carries parked Move %+v, %v", filepath.Base(path), got.ParkedMove, err)
				}
			}
		})
	}
}

func TestLegacyFirstPublicationPreservesStartedParkedMove(t *testing.T) {
	root := t.TempDir()
	fresh := launchTestSettings(runtimeRelayTestsSessionID)
	initial := []byte(strings.Replace(string(fresh), `"cwd":"/workspace"`, `"cwd":"/old","parked_move":{"operation_id":"move-a","prompt_context":"handoff"}`, 1))
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(initial, &config); err != nil || config.ParkedMove == nil {
		t.Fatalf("initial settings: %v", err)
	}
	legacy := filepath.Join(root, "launch.json")
	if err := os.WriteFile(legacy, initial, 0600); err != nil {
		t.Fatal(err)
	}
	relay, err := openRelayForHarnessWithParkedMove(t, root, runtimeRelayTestsSessionID, "1.0.0", core.HarnessKindCodex, nil, config.ParkedMove)
	if err != nil {
		t.Fatal(err)
	}
	err = relay.BeginPendingParkedMove()
	relay.Shutdown()
	if err != nil {
		t.Fatal(err)
	}
	if result, err := publishFixture(root, 0, "", "worker-owner-first", "build", fresh); err != nil || result != LaunchPublished {
		t.Fatalf("first publication: %s %v", result, err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy settings remain: %v", err)
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, core.FencedWorkerSettingsFile), record.BootInputs} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got core.WorkerLaunchConfig
		if err := json.Unmarshal(body, &got); err != nil || !reflect.DeepEqual(got.ParkedMove, config.ParkedMove) || !strings.Contains(string(body), `"cwd":"/workspace"`) {
			t.Fatalf("first publication settings %s: %v", body, err)
		}
	}
	relay, err = openRelayForHarnessWithParkedMove(t, root, runtimeRelayTestsSessionID, "1.0.0", core.HarnessKindCodex, nil, config.ParkedMove)
	if err != nil {
		t.Fatal(err)
	}
	err = relay.CompletePendingParkedMove()
	relay.Shutdown()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPublicationWithTruncatedPriorSettings(t *testing.T) {
	for _, phase := range []string{"cutover", "missing snapshot", "corrupt snapshot"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			settings := filepath.Join(root, core.FencedWorkerSettingsFile)
			damaged := filepath.Join(root, "launch.json")
			var prior LaunchRecord
			if phase != "cutover" {
				if result, err := publishFixture(root, 0, "", "worker-owner-first", "build", launchTestSettings("first")); err != nil || result != LaunchPublished {
					t.Fatalf("publish first = %s, %v", result, err)
				}
				if result, err := RevokeLaunch(root, 2, LaunchPending, "worker-owner-first"); err != nil || result != LaunchDidRevoke {
					t.Fatalf("revoke = %s, %v", result, err)
				}
				var err error
				prior, err = ReadLaunchRecord(root)
				if err != nil {
					t.Fatal(err)
				}
				damaged = prior.BootInputs
				if phase == "missing snapshot" {
					if err := os.Remove(damaged); err != nil {
						t.Fatal(err)
					}
					damaged = settings
				}
			}
			if err := os.WriteFile(damaged, []byte(`{"session_id":`), 0600); err != nil {
				t.Fatal(err)
			}
			fresh := launchTestSettings("second")
			result, err := publishFixture(root, prior.Revision, prior.State, "worker-owner-second", "build", fresh)
			if phase == "corrupt snapshot" {
				if err == nil || !strings.Contains(err.Error(), "read prior parked Move") {
					t.Fatalf("publish with corrupt snapshot = %s, %v", result, err)
				}
				return
			}
			if err != nil || result != LaunchPublished {
				t.Fatalf("publish replacement = %s, %v", result, err)
			}
			next, err := ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{settings, next.BootInputs} {
				if got := runtimeRelayReadFile(t, path); string(got) != string(fresh) {
					t.Fatalf("%s was not replaced: %s", path, got)
				}
			}
		})
	}
}

func TestPublicationOverlaysInterruptedDirectoryLaunch(t *testing.T) {
	for _, tc := range []struct {
		name             string
		retained, opened bool
	}{
		{"stopped before open", false, false},
		{"stopped after open", false, true},
		{"retained before open", true, false},
		{"retained after open", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			source := runtimeRelayOpen(t, root, "1.0.0")
			if tc.retained {
				runtimeRelaySessionOpened(t, source, "native-A", false)
			}
			runtimeRelayQueue(t, source, "queued", "queued work")
			source.Shutdown()

			publish := func(previous LaunchRecord, dir string, discard bool) *core.WorkerLaunchConfig {
				t.Helper()
				var config core.WorkerLaunchConfig
				runtimeRelayMust(t, json.Unmarshal(launchTestSettings(runtimeRelayTestsSessionID), &config))
				config.Cwd = "/workspace/" + dir
				config.ResumeDirectory = &core.ResumeDirectoryLaunch{
					OperationID:   "directory-" + dir,
					PromptContext: "directory " + dir,
					DiscardNative: discard,
				}
				input, err := json.Marshal(config)
				runtimeRelayMust(t, err)
				if result, err := publishFixture(root, previous.Revision, previous.State, "worker-owner-"+dir, "build", input); err != nil || result != LaunchPublished {
					t.Fatalf("publish %s: %s %v", dir, result, err)
				}
				record, err := ReadLaunchRecord(root)
				runtimeRelayMust(t, err)
				owner, err := WorkerRootOwnerAcquire(root)
				runtimeRelayMust(t, err)
				defer owner.Release()
				result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
				if err != nil || result != LaunchDidAccept {
					t.Fatalf("accept %s: %s %v", dir, result, err)
				}
				var boot core.WorkerLaunchConfig
				runtimeRelayMust(t, json.Unmarshal(runtimeRelayReadFile(t, record.BootInputs), &boot))
				if boot.ParkedMove != nil || !reflect.DeepEqual(boot.ResumeDirectory, config.ResumeDirectory) {
					t.Fatalf("boot %s: directory %#v, Move %#v", dir, boot.ResumeDirectory, boot.ParkedMove)
				}
				return &boot
			}
			b := publish(LaunchRecord{}, "B", tc.retained)
			relay := runtimeRelayOpenForLaunch(t, root, b)
			if tc.opened {
				runtimeRelaySessionOpened(t, relay, "native-B", false)
			}
			relay.Shutdown()
			stored := runtimeRelayStoredSnapshot(t, root)
			for _, marker := range []string{
				core.ParkedMoveStartedMarker("directory-B"),
				core.ParkedMoveAppliedMarker("directory-B"),
				core.ResumeDirectoryAppliedMarker("directory-B"),
			} {
				if _, ok := stored.HandledCommands[marker]; ok {
					t.Fatalf("interrupted launch recorded %s", marker)
				}
			}

			// C replaces B in the retained journal, which may now name native-B.
			record, err := ReadLaunchRecord(root)
			runtimeRelayMust(t, err)
			c := publish(record, "C", true)
			relay = runtimeRelayOpenForLaunch(t, root, c)
			if resume := selectResumeSession(c, relay); resume != nil {
				t.Fatalf("C resumes %q, want a fresh session", *resume)
			}
			relay.setAcpReady(true)
			runtimeRelaySessionOpened(t, relay, "native-C", false)
			runtimeRelayMust(t, relay.completeStartupPrefixes())
			claimed, err := relay.ClaimPendingCommands(true)
			runtimeRelayMust(t, err)
			if len(claimed) != 1 || claimed[0].CommandID != "queued" || !runtimeRelayIs(claimed[0].HiddenPromptContext, "directory C") {
				t.Fatalf("want queued work with only C's note, got %#v", claimed)
			}
			_, err = relay.RecordCommandCompleted("queued", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			runtimeRelayMust(t, err)
			relay.Shutdown()

			relay = runtimeRelayOpenForLaunch(t, root, c)
			if !relay.hasHandledCommand(core.ResumeDirectoryAppliedMarker("directory-C")) ||
				relay.hasHandledCommand(core.ParkedMoveStartedMarker("directory-C")) ||
				relay.hasHandledCommand(core.ParkedMoveAppliedMarker("directory-C")) {
				t.Fatal("expected only the directory receipt for C")
			}
			if resume := selectResumeSession(c, relay); !runtimeRelayIs(resume, "native-C") {
				t.Fatalf("restart resumes %v, want native-C", resume)
			}
			runtimeRelayMust(t, relay.ApplyResumeDirectoryLaunch(c.ResumeDirectory))
			if relay.hasPendingStartupPrefix() || relay.snapshot.PendingPromptContext != nil {
				t.Fatal("replaying C reinstalled the handoff")
			}
		})
	}
}
