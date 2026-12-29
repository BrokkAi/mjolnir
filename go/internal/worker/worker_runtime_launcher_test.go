//go:build unix || windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1589: rotating Git setup hid the stable cargo and mbx launchers.
func TestMbxLaunchersSurviveShellResetAndGitReload(t *testing.T) {
	const windows = runtime.GOOS == "windows"
	pathKey, cacheKey, binKey := "PATH", "MBX_SHIMS_DIR", "MJ_MBX_BIN"
	if windows {
		pathKey, cacheKey, binKey = "Path", "Mbx_Shims_Dir", "Mj_Mbx_Bin"
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"cargo", "mbx", "gh"} {
		if err := os.WriteFile(launcherPath(bin, tool), nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	miseShims := filepath.Join(root, "mise", "shims")
	if err := os.MkdirAll(miseShims, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcherPath(miseShims, "cargo"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	bare := map[string]string{}
	if err := restoreMbxLauncher(root, nil, bare); err != nil {
		t.Fatal(err)
	}
	if _, ok := core.LookupEnvironment(bare, binKey); ok {
		t.Fatal("injected bare launcher")
	}
	for _, present := range []bool{false, true} {
		env := map[string]string{binKey: bin}
		if present {
			env[pathKey] = ""
		}
		if err := restoreMbxLauncher(root, nil, env); err != nil {
			t.Fatal(err)
		}
		if path, _ := core.LookupEnvironment(env, "PATH"); path != bin {
			t.Fatalf("restored empty PATH: %q", path)
		}
		if windows {
			continue
		}
		delete(env, "PATH")
		if present {
			env[pathKey] = ""
		}
		// sh may supply a default PATH when absent, so explicitly unset it in that case.
		script := launcherPathShell() + `printf '%s' "$PATH"`
		if !present {
			script = "unset PATH\n" + script
		}
		cmd := exec.Command("/bin/sh", "-c", script)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.Output()
		if err != nil || string(out) != bin {
			t.Fatalf("shell empty PATH: %q %v", out, err)
		}
	}
	relative := filepath.FromSlash(".local/share/mjolnir/workers/sess/bin")
	relativeHome := "relative-home"
	for _, home := range []*string{&root, nil, &relativeHome} {
		env := map[string]string{binKey: relative}
		if err := restoreMbxLauncher(root, home, env); err != nil {
			t.Fatal(err)
		}
		expected := bin
		if home == &root {
			expected = filepath.Join(root, relative)
		}
		launcher, _ := core.LookupEnvironment(env, binKey)
		path, _ := core.LookupEnvironment(env, "PATH")
		if launcher != expected || path != expected {
			t.Fatalf("relative launcher: %#v", env)
		}
	}
	resetPath := miseShims
	if !windows {
		resetPath += ":/usr/bin:/bin"
	}
	env := map[string]string{pathKey: resetPath, cacheKey: filepath.Join(root, "mbx-shims"), "MISE_DATA_DIR": filepath.Join(root, "mise")}
	check := func(tool, want string) {
		t.Helper()
		path, _ := core.LookupEnvironment(env, "PATH")
		if got, ok := core.LookPathIn(tool, path); !ok || got != want && !(windows && strings.EqualFold(got, want)) {
			t.Fatalf("%s resolved to %q, want %q in PATH %q", tool, got, want, path)
		}
	}
	for _, generation := range []string{"harness-git-first", "harness-git-reload"} {
		gitBin := filepath.Join(root, generation, "bin")
		if err := os.MkdirAll(gitBin, 0755); err != nil {
			t.Fatal(err)
		}
		gitGh := launcherPath(gitBin, "gh")
		if err := os.WriteFile(gitGh, nil, 0755); err != nil {
			t.Fatal(err)
		}
		env["MJ_GITHUB_CLI_BIN"] = gitBin
		restoreAndCheck := func() {
			t.Helper()
			if err := restoreMbxLauncher(root, nil, env); err != nil {
				t.Fatal(err)
			}
			check("cargo", launcherPath(bin, "cargo"))
			check("mbx", launcherPath(bin, "mbx"))
			if err := projectToolsApplyEnvironment(env, []string{root}, nil); err != nil {
				t.Fatal(err)
			}
			if err := prependGithubCLIPath(gitBin, env, core.ThisMachineOS()); err != nil {
				t.Fatal(err)
			}
			check("gh", gitGh)
			check("cargo", launcherPath(bin, "cargo"))
			check("mbx", launcherPath(bin, "mbx"))
		}
		restoreAndCheck()
		var path string
		if windows {
			// Native launches rebuild PATH directly after a reset.
			core.SetEnvironmentForTarget(env, pathKey, strings.Join([]string{miseShims, bin, bin}, string(os.PathListSeparator)), core.ThisMachineOS())
			restoreAndCheck()
			path, _ = core.LookupEnvironment(env, "PATH")
		} else {
			if err := shellEnvironmentConfigure(filepath.Join(root, "bash-env"), env); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/bash", "-c", "command -v cargo; command -v mbx")
			for k, v := range env {
				if k == "PATH" {
					v = resetPath
				}
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != bin+"/cargo\n"+bin+"/mbx\n" {
				t.Fatalf("shell reset: %q %v", out, err)
			}
			cmd = exec.Command("/bin/bash", "-c", `. "$MJ_SESSION_BASH_ENV"; . "$MJ_SESSION_BASH_ENV"; command -v gh; command -v cargo; printf '%s' "$PATH"`)
			for k, v := range env {
				if k == "PATH" {
					v = miseShims + ":" + bin + ":/usr/bin:/bin:" + bin
				}
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			out, err = cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			parts := strings.SplitN(string(out), "\n", 3)
			if len(parts) != 3 || parts[0] != gitGh || parts[1] != filepath.Join(bin, "cargo") {
				t.Fatalf("resolved: %q", out)
			}
			path = parts[2]
		}
		entries := filepath.SplitList(path)
		if windows && (len(entries) != 3 || entries[2] != miseShims) {
			t.Fatalf("lost inherited PATH after reset: %s", path)
		}
		count := 0
		for _, entry := range entries {
			if entry == bin {
				count++
			}
		}
		if len(entries) < 2 || entries[0] != gitBin || entries[1] != bin || count != 1 {
			t.Fatalf("PATH: %s", path)
		}
	}
	if windows {
		return
	}
	cmd := exec.Command("/bin/sh", "-c", bazelPathScript()+"printf '%s' \"$PATH\"")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin", "MJ_MBX_BIN=" + bin}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "/usr/bin" {
		t.Fatalf("bazel PATH: %s %v", out, err)
	}
}
