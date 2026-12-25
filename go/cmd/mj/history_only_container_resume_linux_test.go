package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A history-only suspend removes the managed clone. Resume into a container
// needs the original project's remote before it can ask Podman to provision it.
func TestAHistoryOnlyManagedCloneResumesIntoAContainer(t *testing.T) {
	suspend := func(t *testing.T, instance string) *standInSession {
		t.Helper()
		session := startStandInSession(t, instance, `
[targets.podman]
kind = "podman"
image = "localhost/never-pulled:latest"
pull_policy = "never"
`, func(root, project string) [][2]string {
			tools := filepath.Join(root, "tools")
			mustMkdirAll(t, tools)
			mustWrite(t, filepath.Join(tools, "podman"), []byte(standInPodman), 0o755)
			return [][2]string{{"PATH", tools + string(os.PathListSeparator) + os.Getenv("PATH")}}
		})

		if !exists(filepath.Join(session.project, ".mj", "clones", session.ID)) {
			t.Fatal("expected a managed clone")
		}
		if result := session.mj("suspend", "--session", session.ID, "--history-only"); !result.Status.Success() {
			t.Fatalf("mj suspend: %s\n%s\n%s", result.Status, result.Stdout, result.Stderr)
		}
		waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
			state, _, _ := session.view()
			return state == "suspended"
		}, "session %s did not suspend", session.ID)
		return session
	}
	t.Run("with origin", func(t *testing.T) {
		session := suspend(t, "resume-origin")
		result := session.mj("resume", "--session", session.ID, "--target", "podman", "--json")
		if !result.Status.Success() {
			t.Fatalf("mj resume: %s\n%s\n%s", result.Status, result.Stdout, result.Stderr)
		}
		// The stand-in engine refuses provisioning after the daemon accepts Resume.
		waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
			state, _, listing := session.view()
			if state != "error" {
				return false
			}
			var view struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(listing.Stdout, &view); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(view.Error, "stand-in podman") {
				t.Fatalf("expected Podman to refuse provisioning, got %q", view.Error)
			}
			return true
		}, "session %s never reported a provisioning error", session.ID)
	})
	t.Run("without origin", func(t *testing.T) {
		session := suspend(t, "resume-no-origin")
		session.git(session.project, "remote", "remove", "origin")
		result := session.mj("resume", "--session", session.ID, "--target", "podman", "--json")
		if result.Status.Success() || !strings.Contains(string(result.Stderr), "422 Unprocessable Entity") || !strings.Contains(string(result.Stderr), "no remote") {
			t.Errorf("mj resume: %s\n%s\n%s", result.Status, result.Stdout, result.Stderr)
		}
		if state, _, listing := session.view(); state != "suspended" {
			t.Errorf("expected session to stay suspended: %s\n%s", listing.Stdout, listing.Stderr)
		}
	})
}
