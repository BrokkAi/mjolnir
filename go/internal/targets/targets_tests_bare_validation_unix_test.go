// Port of mj-targets/src/targets/tests.rs: bare SSH project validation over
// a loopback ssh (Unix only, as in Rust).

//go:build unix

package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// loopbackSSH runs what ssh would hand the remote login shell, on this
// machine.
type loopbackSSH struct {
	testExecutor
	seen []core.CommandSpec
}

func newLoopbackSSH(t *testing.T) *loopbackSSH {
	executor := &loopbackSSH{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.seen = append(executor.seen, *command)
		if command.Program != "ssh" {
			t.Fatalf("program %q", command.Program)
		}
		remote := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&remote)
	}
	return executor
}

func TestBareProjectValidationAsksOneQuestionAndTellsTheAnswersApart(t *testing.T) {
	git := func(directory string, args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory, "-c", "user.name=T", "-c", "user.email=t@example.test"}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, output)
		}
	}
	root := t.TempDir()
	project := filepath.Join(root, "user's project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	git(project, "init", "-q")
	ssh := testSSH()
	validate := func(path string) error {
		t.Helper()
		executor := newLoopbackSSH(t)
		err := core.ValidateBareProjectDirectory(&ssh, path, executor)
		if len(executor.seen) != 1 {
			t.Fatalf("%s: %d commands", path, len(executor.seen))
		}
		return err
	}
	// A repository without a commit has no HEAD, and says so.
	err := validate(project)
	if err == nil || !strings.Contains(err.Error(), "has no valid Git HEAD") {
		t.Fatalf("%v", err)
	}
	if _, ok := core.RefusalOf(err); ok {
		t.Fatalf("a missing HEAD is a refusal: %v", err)
	}
	git(project, "commit", "-q", "--allow-empty", "-m", "initial")
	if err := validate(project); err != nil {
		t.Fatal(err)
	}
	// A plain directory exists but is not a repository.
	plain := filepath.Join(root, "plain")
	if err := os.Mkdir(plain, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := validate(plain); err == nil || !strings.Contains(err.Error(), "has no valid Git HEAD") {
		t.Fatalf("%v", err)
	}
	// A path that is missing, or is a file, is the caller's to correct.
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "missing"), filepath.Join(root, "file")} {
		err := validate(path)
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("%s: a refusal expected, got %v", path, err)
		}
		if refusal.Kind() != core.RefusalKindUnusable {
			t.Fatalf("%s: %v", path, refusal.Kind())
		}
		if !strings.Contains(refusal.Message(), "does not exist or is not a directory") {
			t.Fatal(refusal.Message())
		}
	}

	// The missing-directory status alone, without its sentinel, and ssh's
	// own status 255 are not a missing directory.
	for _, answer := range []struct {
		status int
		stderr string
	}{{44, "fatal: odd\n"}, {255, "Connection refused\n"}} {
		executor := newPodmanPreflightExecutor(core.CommandOutput{Status: answer.status, Stdout: []byte{}, Stderr: []byte(answer.stderr)})
		err := core.ValidateBareProjectDirectory(&ssh, "/srv/project", executor)
		if err == nil {
			t.Fatalf("%d: validated", answer.status)
		}
		if _, ok := core.RefusalOf(err); ok {
			t.Fatalf("%d: %v", answer.status, err)
		}
		if answer.status == 255 && !strings.Contains(err.Error(), "remote directory check failed") {
			t.Fatalf("%v", err)
		}
	}
}
