// Port of the tests in mj-targets/src/targets/cleanup.rs
// (cfg(all(test, unix))).

//go:build unix

package targets

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type cleanupTestProof struct {
	target core.TargetsTargetLocator
	root   string
}

func (p *cleanupTestProof) SessionID() string                  { return "child-123" }
func (p *cleanupTestProof) Target() *core.TargetsTargetLocator { return &p.target }
func (p *cleanupTestProof) Root() string                       { return p.root }

func TestStoppedBorrowedCleanupCannotMaskWorkerRootRemovalFailure(t *testing.T) {
	root := "/tmp/parent's workers/child-123"
	proof := &cleanupTestProof{
		target: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		root:   root,
	}
	plan, err := StoppedBorrowedWorkerCleanupPlan(proof)
	if err != nil {
		t.Fatal(err)
	}
	commands, err := plan.plan.CommandsWithoutStaging()
	if err != nil {
		t.Fatal(err)
	}
	args := commands[0].Args
	script := args[len(args)-1]
	// Emulate rm failing for the worker operand and succeeding everywhere
	// else, while recording every actual operand, including quoting.
	script = fmt.Sprintf(
		"rm() { printf '%%s\\n' \"$@\"; for arg do [ \"$arg\" != %s ] || return 1; done; }\n%s",
		core.PosixQuote(root), script,
	)
	command := core.NewCommandSpec("sh", []string{"-c", script})
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status == 0 {
		t.Fatal("a failed worker root removal must fail the cleanup")
	}
	lines := strings.Split(strings.TrimSuffix(string(output.Stdout), "\n"), "\n")
	expected := []string{"-rf", "--", root, LocalNestedProfileRoot("child-123")}
	if !reflect.DeepEqual(lines, expected) {
		t.Fatalf("rm operands = %q, want %q", lines, expected)
	}
}

// Hard-won: #2212: the approval reviewer's home outlived a destroyed session.
// It lies under the worker root, where Vibe leaves read-only directories that
// stop an unprivileged `rm`.
func TestStoppedCleanupRemovesReadOnlyTreesWithoutFollowingLinks(t *testing.T) {
	for _, borrowed := range []bool{false, true} {
		t.Run(fmt.Sprintf("borrowed=%t", borrowed), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
			worker := filepath.Join(root, "child-123")
			profile := LocalNestedProfileRoot("child-123")
			outside := filepath.Join(root, "outside")
			for _, path := range []string{
				filepath.Join(worker, "guardian", "1", "plugins"),
				filepath.Join(profile, "plugins"),
				filepath.Join(outside, "plugins"),
			} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "plugin.json"), []byte("{}"), 0o400); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
			}
			// A session's profile can itself be a link to the person's home.
			for _, link := range []string{filepath.Join(worker, "profile"), filepath.Join(worker, "guardian", "1", "credentials")} {
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
			}
			script := removeBareProfilesScript("", worker, profile, "")
			if borrowed {
				plan, err := StoppedBorrowedWorkerCleanupPlan(&cleanupTestProof{
					target: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: worker},
					root:   worker,
				})
				if err != nil {
					t.Fatal(err)
				}
				commands, err := plan.plan.CommandsWithoutStaging()
				if err != nil {
					t.Fatal(err)
				}
				script = commands[0].Args[len(commands[0].Args)-1]
			}
			command := core.NewCommandSpec("sh", []string{"-c", script})
			if _, err := ExecuteChecked(core.ProcessExecutor{}, command); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{worker, profile} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("cleanup left %s: %v", path, err)
				}
			}
			kept := filepath.Join(outside, "plugins")
			if info, err := os.Stat(kept); err != nil || info.Mode().Perm() != 0o500 {
				t.Fatalf("cleanup followed a link out of the worker root: %v %v", info, err)
			}
			if _, err := os.Stat(filepath.Join(kept, "plugin.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A worker control script runs as written where sh is bash and this
// process's environment exports bash's options: with failglob the missing
// `hel-control*` stopped the script before the root's own `hel` answered.
func TestWorkerControlScriptIgnoresExportedBashOptions(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	bashAsSh := t.TempDir()
	if err := os.Symlink(bash, filepath.Join(bashAsSh, "sh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bashAsSh+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	writeExecutable(t, filepath.Join(root, "hel"), "#!/bin/sh\ncase \"$*\" in *--help*) exit 0 ;; esac\nprintf 'alive\\n'\n")
	for name, value := range map[string]string{
		"BASHOPTS":  "failglob:nullglob:dotglob:nocaseglob",
		"SHELLOPTS": "noglob:nounset:errexit:pipefail:noclobber",
	} {
		t.Setenv(name, value)
		script := WorkerDaemonLivenessScript(root)
		command := core.NewCommandSpec("sh", []string{"-c", script.UnstagedScript()})
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 || string(output.Stdout) != "alive\n" {
			t.Fatalf("%s=%s: status %d, stdout %q, stderr %q", name, value, output.Status, output.Stdout, output.Stderr)
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}
