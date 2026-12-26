//go:build unix

package mjimport

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
)

// gh clones a new project with Git, and Git may start SSH, which has no one to
// answer a host-key or passphrase question (#3166). The guard must reach SSH
// through gh and Git: in the environment, and with no controlling terminal,
// which a session of its own shows on Linux. Mjolnir sets no SSH command, so
// Git reads core.sshCommand in the repository the clone creates. A stand-in gh
// runs real Git, which reaches an `ssh` on PATH that records what it was
// given. Unix only: the stand-ins are shell scripts.
func TestCloneGithubRepositoryReachesSSHUnattended(t *testing.T) {
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "ssh-environment")
	gh := "#!/bin/sh\n[ \"$1 $2\" = 'repo clone' ] || exit 2\nexec git clone -q \"ssh://mj-test.invalid/$3.git\" \"$4\"\n"
	ssh := "#!/bin/sh\n{\n" +
		"printf 'SSH_ASKPASS_REQUIRE=%s\\n' \"${SSH_ASKPASS_REQUIRE-unset}\"\n" +
		"printf 'SSH_ASKPASS=%s\\n' \"${SSH_ASKPASS-unset}\"\n" +
		"printf 'GIT_TERMINAL_PROMPT=%s\\n' \"${GIT_TERMINAL_PROMPT-unset}\"\n" +
		"printf 'GIT_SSH_COMMAND=%s\\n' \"${GIT_SSH_COMMAND-unset}\"\n" +
		"if [ -r /proc/$$/stat ]; then set -- $(cat /proc/$$/stat); printf 'SESSION=%s\\n' \"$6\"; fi\n" +
		"} > '" + record + "'\nexit 255\n"
	for name, script := range map[string]string{"gh": gh, "ssh": ssh} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// TestMain allows only file URLs; this one reaches the stand-in ssh.
	t.Setenv("GIT_ALLOW_PROTOCOL", "ssh")
	for _, key := range []string{"GIT_SSH_COMMAND", "GIT_SSH", "SSH_ASKPASS_REQUIRE", "SSH_ASKPASS", "GIT_TERMINAL_PROMPT"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	// The daemon's executor for project creation.
	executor := core.CancellableProcessExecutorWithTimeout(30 * time.Second)
	if err := CloneGithubRepository("example/app", filepath.Join(t.TempDir(), "project"), &executor); err == nil {
		t.Fatal("the clone succeeded through a failing ssh")
	}
	recorded, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("Git did not reach ssh: %v", err)
	}
	environment := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
		key, value, _ := strings.Cut(line, "=")
		environment[key] = value
	}
	for key, want := range map[string]string{
		"SSH_ASKPASS_REQUIRE": "force",
		"SSH_ASKPASS":         "false",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_SSH_COMMAND":     "unset",
	} {
		if environment[key] != want {
			t.Errorf("ssh got %s=%s, want %s", key, environment[key], want)
		}
	}
	if runtime.GOOS == "linux" {
		own, err := unix.Getsid(0)
		if err != nil {
			t.Fatal(err)
		}
		switch session := environment["SESSION"]; session {
		case "":
			t.Error("ssh did not record its session")
		case strconv.Itoa(own):
			t.Errorf("ssh ran in this process's session %s, which can have a controlling terminal", session)
		}
	}
}
