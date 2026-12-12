package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestLaunchStateCAS(t *testing.T) {
	root := t.TempDir()
	check := func(got LaunchResult, err error, want LaunchResult) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("got %s %v, want %s", got, err, want)
		}
	}
	r, e := PublishLaunch(root, 0, "", "a", "digest", "boot")
	check(r, e, LaunchPublished)
	if e = os.WriteFile(filepath.Join(root, ".worker-launch-state.json.orphan.tmp"), []byte("{"), 0600); e != nil {
		t.Fatal(e)
	}
	owner, e := WorkerRootOwnerAcquire(root)
	if e != nil {
		t.Fatal(e)
	}
	r, e = owner.AcceptLaunch(1, "wrong", "digest", "boot")
	check(r, e, LaunchUnexpectedRevision)
	r, e = owner.AcceptLaunch(1, "a", "digest", "wrong")
	check(r, e, LaunchUnexpectedRevision)
	r, e = owner.AcceptLaunch(1, "a", "digest", "boot")
	check(r, e, LaunchDidAccept)
	owner.Release()
	r, e = PublishLaunch(root, 2, LaunchAccepted, "a", "digest", "boot")
	check(r, e, LaunchAlreadyAccepted)
	r, e = PublishLaunch(root, 2, LaunchAccepted, "b", "digest", "boot")
	check(r, e, LaunchPublished)
	r, e = PublishLaunch(root, 2, LaunchAccepted, "stale", "digest", "boot")
	check(r, e, LaunchUnexpectedRevision)
	r, e = RevokeLaunch(root, 3, "b")
	check(r, e, LaunchDidRevoke)
	r, e = PublishLaunch(root, 2, LaunchAccepted, "c", "digest", "boot")
	check(r, e, LaunchUnexpectedRevision)
	r, e = PublishLaunch(root, 4, LaunchRevoked, "b", "digest", "boot")
	check(r, e, LaunchAlreadyRevoked)
	rec, e := ReadLaunchRecord(root)
	if e != nil || rec.State != LaunchRevoked || rec.Revision != 4 {
		t.Fatalf("record: %+v %v", rec, e)
	}
}
func TestLaunchStateConcurrent(t *testing.T) {
	root := t.TempDir()
	var wg sync.WaitGroup
	results := make(chan LaunchResult, 32)
	errs := make(chan error, 32)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e := PublishLaunch(root, 0, "", fmt.Sprint(i), "d", "b")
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
			r, e := RevokeLaunch(root, rec.Revision, rec.OperationID)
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
	r, err := PublishLaunch(root, 0, "", "a", "d", "b")
	if err != nil || r != LaunchOccupied {
		t.Fatalf("occupied: %s %v", r, err)
	}
}
