package core

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsWorkerIdentityChild(t *testing.T) {
	if root := os.Getenv("MJ_IDENTITY_CHILD"); root != "" {
		identity, err := CurrentWorkerIdentity()
		if err != nil {
			panic(err)
		}
		body, err := json.Marshal(identity)
		if err != nil {
			panic(err)
		}
		temporary := filepath.Join(root, "identity.tmp")
		if err := os.WriteFile(temporary, body, 0600); err != nil {
			panic(err)
		}
		if err := replaceFile(temporary, filepath.Join(root, "identity")); err != nil {
			panic(err)
		}
		for {
			if _, err := os.Stat(filepath.Join(root, "exit")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestWindowsWorkerIdentityChild$")
	child.Env = append(os.Environ(), "MJ_IDENTITY_CHILD="+root)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.WriteFile(filepath.Join(root, "exit"), nil, 0600)
		if child.ProcessState == nil {
			_ = child.Wait()
		}
	}()
	var body []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		body, err = os.ReadFile(filepath.Join(root, "identity"))
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	var identity WorkerIdentity
	if err := json.Unmarshal(body, &identity); err != nil {
		t.Fatal(err)
	}
	check := func(w WorkerIdentity, want bool) {
		t.Helper()
		alive, err := w.IsAlive()
		if err != nil || alive != want {
			t.Fatalf("%+v alive=%v, want %v: %v", w, alive, want, err)
		}
	}
	check(identity, true)
	birth, err := ProcessBirthIdentity(identity.Pid)
	if err != nil || birth != fmt.Sprintf("win:%d", identity.Start) {
		t.Fatalf("birth %q: %v", birth, err)
	}
	changed := identity
	changed.Start++
	check(changed, false)
	if err := os.WriteFile(filepath.Join(root, "exit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	check(identity, false)
}
