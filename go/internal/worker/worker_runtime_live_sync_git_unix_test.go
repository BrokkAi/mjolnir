//go:build !windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	testSupportGit(repo, "remote", "add", "origin", "session://github.com/project")
	for _, token := range []string{"first", "rotated", "periodic", "legacy"} {
		t.Run(token, func(t *testing.T) {
			if token == "legacy" {
				setup, err := currentGitSetupPath(root)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(launcherPath(newGithubCliPaths(setup).bin, launcherGit)); err != nil {
					t.Fatal(err)
				}
				if _, err := AttachSessionGitEnvironment(root, map[string]string{"PATH": path}, false); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := core.WriteGithubToken(filepath.Join(root, "github-token"), []byte(token)); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EXPECTED_TOKEN", token)
			repos := []core.SyncRepository{{Checkout: repo, Primary: true, AcceptedOrigin: core.AcceptedOrigin{Kind: core.AcceptedOriginKindURL, URL: "session://github.com/project"}}}
			if token == "periodic" {
				repos[0].AcceptedOrigin = core.AcceptedOrigin{}
			}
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
			if metadata.RemoteRefsStale || !slices.Contains(metadata.Prerequisites, base) || bytes.Contains(data, []byte("Accepted origin was unreachable")) || prepared.paths["git/pack"] == "" {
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
	for _, missing := range []string{"", launcherGit, launcherGitSSH} {
		var oldBin string
		if missing != "" {
			if err := ConfigureGitSetupGeneration(root, core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS()), nil, nil, true); err != nil {
				t.Fatal(err)
			}
			setup, err := currentGitSetupPath(root)
			if err != nil {
				t.Fatal(err)
			}
			oldBin = newGithubCliPaths(setup).bin
			if err := os.Remove(launcherPath(oldBin, missing)); err != nil {
				t.Fatal(err)
			}
			if _, err := AttachSessionGitEnvironment(root, map[string]string{"PATH": os.Getenv("PATH")}, true); err != nil {
				t.Fatal(err)
			}
			stage = t.TempDir()
		}
		runner, err := liveSyncGitRunner(t.Context(), root, stage, &core.WorkerLaunchConfig{NoGithubCredentials: true})
		if err != nil {
			t.Fatal(err)
		}
		if oldBin != "" && slices.Contains(filepath.SplitList(runner.Env["PATH"]), oldBin) {
			t.Fatalf("retained published PATH after staging missing %s", missing)
		}
		if !setupHasCredentialFreeLaunchers(filepath.Join(stage, "git-setup")) {
			t.Fatalf("missing %s: incomplete staged launchers", missing)
		}
		// The final value resets any headers set by the repository.
		for key, want := range map[string]string{header: "", "core.sshCommand": sshCommandFor(filepath.Join(stage, "git-setup", "bin"))} {
			got, err := runner.Run(repo, &checkpoint.GitCommand{Arguments: []string{"config", "--get", key}})
			if err != nil || got.Status != 0 || string(got.Stdout) != want+"\n" {
				t.Fatalf("%s: got %q, want %q: %v %s", key, got.Stdout, want, err, got.Stderr)
			}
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
			if _, err := releaseLiveSync(context.Background(), prepared, prepared.id); err != nil {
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

func TestLiveSyncGitPrivateSettings(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	target := map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	for _, key := range append([]string{core.WorkerTelemetryCapture, core.WorkerTelemetryConsent, core.SessionNitroMbxEnv, core.SessionGitConfigIncludePath}, core.JevPrivateEnvironment...) {
		target[key] = "target"
		t.Setenv(key, "ambient")
		script.WriteString("if printenv " + key + " >/dev/null; then exit 99; fi\n")
	}
	script.WriteString("exec " + core.PosixQuote(git) + " \"$@\"\n")
	core.InstallFakeCommand(bin, "git", script.String())
	for _, attached := range []bool{false, true} {
		if attached {
			if err := ConfigureGitSetupGeneration(root, maps.Clone(target), nil, nil, false); err != nil {
				t.Fatal(err)
			}
		}
		runner, err := liveSyncGitRunner(t.Context(), root, t.TempDir(), &core.WorkerLaunchConfig{NoGithubCredentials: !attached, TargetEnvironment: target})
		if err != nil {
			t.Fatal(err)
		}
		got, err := runner.Run(root, &checkpoint.GitCommand{Arguments: []string{"--version"}})
		if err != nil || got.Status != 0 {
			t.Fatalf("attached=%t: git status %d: %v %s", attached, got.Status, err, got.Stderr)
		}
	}
}
