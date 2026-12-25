package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInPodman answers what preparing a Move to a container asks its engine.
// It cannot create one, so a Move that got past its refusal would fail.
const standInPodman = `#!/bin/sh
host='{"arch":"amd64","os":"linux","cpus":16,"memTotal":68719476736,"cgroupVersion":"v2","cgroupControllers":["cpu","memory","pids"],"serviceIsRemote":false,"security":{"rootless":true},"idMappings":{"uidmap":[{"container_id":0,"host_id":1000,"size":1},{"container_id":1,"host_id":100000,"size":65536}]}}'
case "$*" in
--version) echo "podman version 5.0.0" ;;
"info --format {{json .Host}}") echo "$host" ;;
"info --format json") echo "{\"host\":$host}" ;;
*) echo "stand-in podman: $*" >&2; exit 125 ;;
esac
`

// A Move that the source checkout blocks is a refusal the person can act on:
// a conflict that speaks of the Move and lists the blockers, also in the one
// outcome --json prints. A real daemon and worker answer the real client.
func TestAMoveBlockedByItsCheckoutIsRefusedInItsOwnWordsAndAsJSON(t *testing.T) {
	session := startStandInSession(t, "move-refusal", `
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
	mj := session.mj
	// Git status hides this edit, so no checkpoint could carry it.
	clone := filepath.Join(session.project, ".mj", "clones", session.ID)
	session.git(clone, "update-index", "--skip-worktree", "notes.txt")
	mustWrite(t, filepath.Join(clone, "notes.txt"), []byte("hidden edit\n"), 0o666)

	const refusal = "HTTP 409 Conflict: cannot move until these blockers are resolved:\n\n1. Hidden tracked edits (1 item)\n  - notes.txt\n  Fix: "
	move := []string{"move", "--session", session.ID, "--target", "podman", "--yes"}
	plain := mj(move...)
	if plain.Status.Success() || len(plain.Stdout) != 0 || !strings.Contains(string(plain.Stderr), refusal) {
		t.Errorf("mj move: %s\nstdout: %s\nstderr: %s", plain.Status, plain.Stdout, plain.Stderr)
	}
	scripted := mj(append(move, "--json")...)
	var outcome core.MoveOutcome
	if err := json.Unmarshal(scripted.Stdout, &outcome); err != nil {
		t.Fatalf("mj move --json printed no single outcome: %v\nstdout: %s\nstderr: %s", err, scripted.Stdout, scripted.Stderr)
	}
	if scripted.Status.Success() || outcome.Outcome != "failed" || outcome.SessionID != session.ID || outcome.TargetTemplateID != "podman" ||
		outcome.Error == nil || !strings.HasPrefix(*outcome.Error, refusal) {
		t.Errorf("mj move --json: %s\nstdout: %s\nstderr: %s", scripted.Status, scripted.Stdout, scripted.Stderr)
	}
}
