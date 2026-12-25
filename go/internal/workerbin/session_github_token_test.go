package workerbin

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// secretCheckingExecutor runs commands on this machine after checking that
// none of secrets is in a command's debug or serialized form.
type secretCheckingExecutor struct {
	core.ProcessExecutor
	t       *testing.T
	secrets []string
}

func (e secretCheckingExecutor) check(command *core.CommandSpec) {
	encoded, err := json.Marshal(command)
	if err != nil {
		e.t.Error(err)
	}
	for _, secret := range e.secrets {
		for _, form := range []string{fmt.Sprintf("%v", command), fmt.Sprintf("%+v", command), fmt.Sprintf("%#v", command), string(encoded)} {
			if strings.Contains(form, secret) {
				e.t.Errorf("a printed or serialized form of the command contains %q", secret)
			}
		}
	}
}

func (e secretCheckingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.check(command)
	return e.ProcessExecutor.Execute(command)
}

func (e secretCheckingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	e.check(command)
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
}

func (e secretCheckingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e secretCheckingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

// The controller installs a configured session token in a local worker root
// before the worker starts: with a POSIX script on Linux and macOS, and with
// the root's own hel.exe on Windows, where this test binary stands in for it.
func TestSessionPatInstallationRotatesAtomicallyWithoutExposingTheSecret(t *testing.T) {
	tokens := []string{"github_pat_first", "github_pat_rotated"}
	observed := secretCheckingExecutor{t: t, secrets: tokens}

	directory := t.TempDir()
	root := filepath.Join(directory, "worker 資料 with spaces")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(self)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "hel.exe"), body, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(directory, "source")
	github := core.GithubConfig{SessionTokenPath: &path}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, token := range tokens {
		if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := workerstaging.InstallConfiguredSessionGithubToken(&github, observed, locator, root); err != nil {
			t.Fatal(err)
		}
		installed, err := os.ReadFile(filepath.Join(root, "github-token"))
		if err != nil {
			t.Fatal(err)
		}
		if string(installed) != token+"\n" {
			t.Fatalf("installed token = %q, want %q", installed, token+"\n")
		}
		info, err := os.Stat(filepath.Join(root, "github-token"))
		if err != nil {
			t.Fatal(err)
		}
		// Windows has no file modes (Go reports every writable file as
		// 0666); an owner-only ACL there is #1788.
		if mode := info.Mode().Perm(); runtime.GOOS != "windows" && mode != 0o600 {
			t.Fatalf("mode = %o", mode)
		}
	}
	// A malicious destination must not redirect a credential write.
	other := filepath.Join(directory, "unrelated")
	if err := os.WriteFile(other, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "github-token")); err != nil {
		t.Fatal(err)
	}
	if _, err := core.InstallObstructingLink(other, filepath.Join(root, "github-token")); err != nil {
		t.Fatal(err)
	}
	if err := workerstaging.InstallConfiguredSessionGithubToken(&github, observed, locator, root); err == nil {
		t.Fatal("a linked destination was written")
	}
	if untouched, err := os.ReadFile(other); err != nil || string(untouched) != "unchanged" {
		t.Fatalf("the link's target = %q, %v", untouched, err)
	}
	// A wiped worker root names the real problem instead of mktemp's
	// cryptic "No such file or directory". On Windows the root's hel.exe
	// goes with it, and the error names that.
	if err := os.Remove(filepath.Join(root, "github-token")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	err := workerstaging.InstallConfiguredSessionGithubToken(&github, observed, locator, root)
	want := "session worker root is missing"
	if runtime.GOOS == "windows" {
		want = "hel.exe"
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v", err)
	}
}
