//go:build windows

package workerbin

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type launcherBootstrapRecord struct {
	Args []string `json:"args"`
	Size int64    `json:"size"`
}

func init() {
	if log := os.Getenv("MJ_TEST_REAL_LAUNCHER_LOG"); log != "" {
		executable, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		if strings.EqualFold(filepath.Base(executable), "hel.exe") || strings.EqualFold(filepath.Base(filepath.Dir(executable)), "bin") {
			os.Exit(Main())
		}
		body, err := json.Marshal(struct {
			Args  []string `json:"args"`
			Token string   `json:"token"`
		}{os.Args[1:], os.Getenv("GH_TOKEN")})
		if err != nil || os.WriteFile(log, body, 0o600) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	log := os.Getenv("MJ_TEST_GIT_BOOTSTRAP_LOG")
	if log == "" {
		return
	}
	executable, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	if strings.EqualFold(filepath.Base(executable), "gh.exe") || strings.EqualFold(filepath.Base(executable), "git.exe") {
		os.Exit(Main())
	}
	info, err := os.Stat(executable)
	if err != nil {
		os.Exit(2)
	}
	body, err := json.Marshal(launcherBootstrapRecord{Args: os.Args[1:], Size: info.Size()})
	if err != nil || os.WriteFile(log, body, 0o600) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestWindowsGitLauncherBootstrapUsesCurrentWorkerAndPreservesArgv(t *testing.T) {
	root := core.ShortTempDir(t)
	setup := filepath.Join(root, "harness-git-test space")
	bin := filepath.Join(setup, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyExecutable := func(destination string, suffix []byte) {
		t.Helper()
		in, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		out, err := os.Create(destination)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			t.Fatal(err)
		}
		if _, err := out.Write(suffix); err != nil {
			out.Close()
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	worker := filepath.Join(root, "hel.exe")
	copyExecutable(worker, nil)
	launcher := filepath.Join(bin, "gh.exe")
	copyExecutable(launcher, nil)
	log := filepath.Join(root, "args.json")
	t.Setenv("MJ_TEST_GIT_BOOTSTRAP_LOG", log)
	readRecord := func() launcherBootstrapRecord {
		t.Helper()
		body, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var record launcherBootstrapRecord
		if err := json.Unmarshal(body, &record); err != nil {
			t.Fatal(err)
		}
		want := []string{"worker", "windows-session-launcher", "gh", launcher, "literal%PATH%", "two words", "--flag"}
		if !reflect.DeepEqual(record.Args, want) {
			t.Fatalf("argv=%q, want %q", record.Args, want)
		}
		return record
	}
	invoke := func() launcherBootstrapRecord {
		t.Helper()
		status, err := core.RunInteractive(exec.Command(launcher, "literal%PATH%", "two words", "--flag"))
		if err != nil || !status.Success() {
			t.Fatalf("bootstrap status=%v err=%v", status, err)
		}
		return readRecord()
	}
	before := invoke()
	next := filepath.Join(root, "hel.next.exe")
	copyExecutable(next, []byte("new-build"))
	if err := os.Rename(next, worker); err != nil {
		t.Fatal(err)
	}
	after := invoke()
	if after.Size != before.Size+int64(len("new-build")) {
		t.Fatalf("did not run promoted worker: before=%d after=%d", before.Size, after.Size)
	}
	sh, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	bash := filepath.Join(filepath.Dir(sh), "bash.exe")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BASH_ENV", "")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	status, err := core.RunInteractive(exec.Command(bash, "-c", `gh 'literal%PATH%' 'two words' --flag`))
	if err != nil || !status.Success() {
		t.Fatalf("Git Bash launcher status=%v err=%v", status, err)
	}
	if got := readRecord(); got.Size != after.Size {
		t.Fatalf("Git Bash ran wrong worker size %d, want %d", got.Size, after.Size)
	}
	git := filepath.Join(bin, "git.exe")
	copyExecutable(git, nil)
	status, err = core.RunInteractive(exec.Command(git, "worker", "windows-session-launcher", "alias argument"))
	if err != nil || !status.Success() {
		t.Fatalf("git alias bootstrap status=%v err=%v", status, err)
	}
	body, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var record launcherBootstrapRecord
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	want := []string{"worker", "windows-session-launcher", "git", git, "worker", "windows-session-launcher", "alias argument"}
	if !reflect.DeepEqual(record.Args, want) {
		t.Fatalf("git alias argv=%q, want %q", record.Args, want)
	}
}

// The pinned image delegates into the current worker's real policy, which
// reads the session token at every invocation and passes argv without a shell.
func TestWindowsLauncherBootstrapRunsCurrentPolicy(t *testing.T) {
	root := core.ShortTempDir(t)
	setup := filepath.Join(root, "harness-git-policy")
	bin, fakes := filepath.Join(setup, "bin"), filepath.Join(root, "fakes")
	for _, dir := range []string{bin, fakes} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, destination := range []string{filepath.Join(root, "hel.exe"), filepath.Join(bin, "gh.exe"), filepath.Join(fakes, "gh.exe")} {
		input, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		output, err := os.Create(destination)
		if err != nil {
			input.Close()
			t.Fatal(err)
		}
		_, copyErr := io.Copy(output, input)
		closeErr := output.Close()
		inputErr := input.Close()
		if copyErr != nil || closeErr != nil || inputErr != nil {
			t.Fatalf("copy test executable: %v %v %v", copyErr, closeErr, inputErr)
		}
	}
	token := filepath.Join(root, "github-token")
	settings, err := json.Marshal(map[string]any{"token_file": token})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setup, "gh-launcher.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "policy.json")
	t.Setenv("MJ_TEST_REAL_LAUNCHER_LOG", log)
	t.Setenv("PATH", strings.Join([]string{bin, fakes, os.Getenv("PATH")}, string(os.PathListSeparator)))
	for _, value := range []string{"first", "rotated"} {
		if err := os.WriteFile(token, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(filepath.Join(bin, "gh.exe"), "literal%PATH%", "two words")
		output, err := core.RunWithInput(command, nil)
		if err != nil || !output.Status.Success() {
			t.Fatalf("launcher: %s %v", output.Stderr, err)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			Args  []string `json:"args"`
			Token string   `json:"token"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		if record.Token != value || !reflect.DeepEqual(record.Args, []string{"literal%PATH%", "two words"}) {
			t.Fatalf("token/argv = %q / %q", record.Token, record.Args)
		}
	}
}
