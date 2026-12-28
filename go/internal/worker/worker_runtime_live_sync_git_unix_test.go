//go:build !windows

package worker

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLiveSyncGitRotatingSessionToken(t *testing.T) {
	root, home, repo, bin := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	testSupportGit(repo, "init", "-b", "main")
	for _, name := range []string{"base", "local"} {
		testSupportGit(repo, "-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", name)
	}
	base := testSupportGit(repo, "rev-parse", "HEAD^")
	core.InstallFakeCommand(bin, "gh", `#!/bin/sh
cat >/dev/null
if [ "$1 $2 $3" = "auth git-credential get" ]; then
 printf 'username=test\npassword=%s\n' "$GH_TOKEN"
fi
`)
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	// A local Git transport advertises the base only after Git obtains
	// the expected token from the real session helper for github.com.
	core.InstallFakeCommand(bin, "git-remote-session", `#!/bin/sh
while read -r command; do
 case "$command" in
 capabilities) printf 'fetch\n\n' ;;
 list)
   printf 'protocol=https\nhost=github.com\n\n' | git credential fill | grep -qx "password=$EXPECTED_TOKEN" || exit 1
   printf '%s refs/heads/main\n\n' "$(git rev-parse HEAD^)" ;;
 *) exit 0 ;;
 esac
done
`)
	env := map[string]string{"PATH": path, "HOME": home}
	if err := ConfigureGitSetupGeneration(root, env, &home, nil, false); err != nil {
		t.Fatal(err)
	}
	launch, err := json.Marshal(map[string]any{
		"session_id": "sync", "harness": "codex", "harness_home": home, "cwd": repo,
		"bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{},
		"execution_policy": true, "target_environment": map[string]string{"PATH": path},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, filepath.Join(root, "launch.json"), launch)
	for _, token := range []string{"first", "rotated"} {
		t.Run(token, func(t *testing.T) {
			if _, err := core.WriteGithubToken(filepath.Join(root, "github-token"), []byte(token)); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EXPECTED_TOKEN", token)
			repos := []core.SyncRepository{{Checkout: repo, Primary: true, AcceptedOrigin: core.AcceptedOrigin{Kind: core.AcceptedOriginKindURL, URL: "session://github.com/project"}}}
			lock := &sync.Mutex{}
			lock.Lock()
			prepared, response, err := prepareLiveSync(t.Context(), root, nil, repos, nil, core.SyncWorkerFields{}, nil, newLiveSyncPermit(lock))
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.drop()
			data, err := os.ReadFile(prepared.paths["git/metadata.json"])
			if err != nil {
				t.Fatalf("%v: %#v", err, response)
			}
			var metadata checkpoint.WorkspaceSnapshotMetadata
			if err := json.Unmarshal(data, &metadata); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(metadata.Prerequisites, base) || bytes.Contains(data, []byte("Accepted origin was unreachable")) || prepared.paths["git/pack"] == "" {
				t.Fatalf("expected delta against %s: %s", base, data)
			}
		})
	}
}

func TestLiveSyncGitStagedCredentialFreeSetup(t *testing.T) {
	root, home, repo, stage := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	testSupportGit(repo, "init", "-b", "main")
	const header = "http.https://github.com/org/repo.extraheader"
	testSupportGit(repo, "config", header, "host-header")
	runner, err := liveSyncGitRunner(t.Context(), root, stage, &core.WorkerLaunchConfig{NoGithubCredentials: true})
	if err != nil {
		t.Fatal(err)
	}
	// The final value resets any headers set by the repository.
	for key, want := range map[string]string{header: "", "core.sshCommand": sshCommandFor(filepath.Join(stage, "git-setup", "bin"))} {
		got, err := runner.Run(repo, &checkpoint.GitCommand{Arguments: []string{"config", "--get", key}})
		if err != nil || got.Status != 0 || string(got.Stdout) != want+"\n" {
			t.Fatalf("%s: got %q, want %q: %v %s", key, got.Stdout, want, err, got.Stderr)
		}
	}
	launch, err := json.Marshal(map[string]any{
		"session_id": "sync", "harness": "codex", "harness_home": home, "cwd": repo,
		"bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{},
		"execution_policy": true, "no_github_credentials": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtimeRelayWriteFile(t, filepath.Join(root, "launch.json"), launch)
	for _, release := range []bool{false, true} {
		lock := &sync.Mutex{}
		lock.Lock()
		prepared, _, err := prepareLiveSync(t.Context(), root, nil, []core.SyncRepository{{Checkout: repo, Primary: true}}, nil, core.SyncWorkerFields{}, nil, newLiveSyncPermit(lock))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(prepared.drop)
		setup := filepath.Join(prepared.directory, "git-setup")
		if _, err := os.Stat(filepath.Join(setup, "bin", "git-ssh")); err != nil {
			t.Fatal(err)
		}
		for name, source := range prepared.paths {
			if core.PathStartsWith(source, setup) || core.PathStartsWith(name, "git-setup") {
				t.Fatalf("exposed setup: %s", name)
			}
		}
		if release {
			if _, err := releaseLiveSync(prepared, prepared.id); err != nil {
				t.Fatal(err)
			}
		} else {
			prepared.drop()
		}
		if _, err := os.Stat(setup); !os.IsNotExist(err) {
			t.Fatalf("setup survived release=%t: %v", release, err)
		}
	}
}
