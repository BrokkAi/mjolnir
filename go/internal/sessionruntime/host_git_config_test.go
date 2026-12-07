// Tests of mj-session-runtime/src/host_git_config.rs (its `#[cfg(test)]`
// module).

package sessionruntime

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// gitEnvWithout is the process environment with the named variables removed
// (Rust's `Command::env_remove`), followed by the given KEY=value overrides.
func gitEnvWithout(removed []string, overrides ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		drop := false
		for _, name := range removed {
			if key == name {
				drop = true
			}
		}
		for _, override := range overrides {
			overrideKey, _, _ := strings.Cut(override, "=")
			if key == overrideKey {
				drop = true
			}
		}
		if !drop {
			env = append(env, entry)
		}
	}
	return append(env, overrides...)
}

func strPtr(value string) *string { return &value }

func TestInheritedGitSettingsAllowOnlyPortableNonExecutableValues(t *testing.T) {
	entries, err := parseGitConfigEntries([]byte("user.name\nAgent User\x00USER.EMAIL\nagent@example.test\x00pull.rebase\ntrue\x00alias.deploy\n!ship\x00credential.helper\nstore\x00core.editor\nvim\x00include.path\n/host/config\x00user.name\nFinal User\x00"))
	if err != nil {
		t.Fatalf("parse git config entries: %v", err)
	}
	settings := inheritedGitSettingsOf(entries)

	want := map[string]string{
		"pull.rebase": "true",
		"user.email":  "agent@example.test",
		"user.name":   "Final User",
	}
	if !reflect.DeepEqual(settings, want) {
		t.Fatalf("settings = %v, want %v", settings, want)
	}
}

// Hard-won: #1368: one valueless key such as `[core] bare` made the whole config unreadable.
func TestInheritedGitSettingsReadValuelessKeysAsTrue(t *testing.T) {
	entries, err := parseGitConfigEntries([]byte("core.bare\x00rerere.enabled\x00user.name\nAgent User\x00"))
	if err != nil {
		t.Fatalf("parse git config entries: %v", err)
	}
	settings := inheritedGitSettingsOf(entries)

	want := map[string]string{
		"rerere.enabled": "true",
		"user.name":      "Agent User",
	}
	if !reflect.DeepEqual(settings, want) {
		t.Fatalf("settings = %v, want %v", settings, want)
	}
}

func TestInheritedGitSettingsRejectNonUTF8Output(t *testing.T) {
	if _, err := parseGitConfigEntries([]byte("user.name\n\xff\x00")); err == nil {
		t.Fatal("non-UTF-8 output parsed")
	}
}

// Hard-won: dbe0e48f4: a controller with no ~/.gitconfig failed every container launch.
func TestHostGitIdentityReadsMissingFilesAsUnsetAndSavesIntoThem(t *testing.T) {
	home := t.TempDir()
	system := filepath.Join(home, "system-gitconfig")
	git := func() *exec.Cmd {
		command := exec.Command("git")
		command.Env = gitEnvWithout(
			[]string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"},
			"GIT_CONFIG_SYSTEM="+system,
			"HOME="+home,
			"XDG_CONFIG_HOME="+filepath.Join(home, "xdg"),
		)
		return command
	}

	config, err := readHostGitConfig(git)
	if err != nil {
		t.Fatalf("read host git config: %v", err)
	}
	if config == nil {
		t.Fatal("git reported as not installed")
	}
	if merged := config.merged(); len(merged) != 0 {
		t.Fatalf("merged = %v, want empty", merged)
	}
	identity, err := hostGitIdentity(git)
	if err != nil {
		t.Fatalf("host git identity: %v", err)
	}
	if !identity.NeedsSetup() {
		t.Fatalf("identity %+v does not need setup", identity)
	}

	// A system-wide name applies to host sessions, so it counts; the
	// missing email is still worth asking for.
	if err := os.WriteFile(system, []byte("[user]\n\tname = System Name\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identity, err = hostGitIdentity(git)
	if err != nil {
		t.Fatalf("host git identity: %v", err)
	}
	want := client.GitIdentity{Name: strPtr("System Name"), Email: nil, PerDirectory: false}
	if !reflect.DeepEqual(identity, want) {
		t.Fatalf("identity = %+v, want %+v", identity, want)
	}

	// The prompt's answer must create the missing global file, override the
	// system name, and read back whole.
	identity, err = writeGlobalGitIdentity(git, " Ada Lovelace ", "ada@example.test")
	if err != nil {
		t.Fatalf("write global git identity: %v", err)
	}
	want = client.GitIdentity{
		Name:         strPtr("Ada Lovelace"),
		Email:        strPtr("ada@example.test"),
		PerDirectory: false,
	}
	if !reflect.DeepEqual(identity, want) {
		t.Fatalf("identity = %+v, want %+v", identity, want)
	}
	info, err := os.Stat(filepath.Join(home, ".gitconfig"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("global .gitconfig is not a file: %v", err)
	}
}

// Hard-won: #1368: Save wrote a plain identity over the user's per-directory includeIf identities.
func TestHostGitIdentityDoesNotOfferToOverridePerDirectoryIdentities(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(home, ".gitconfig"),
		[]byte("[includeIf \"gitdir:~/work/\"]\n\tpath = work.gitconfig\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	git := func() *exec.Cmd {
		command := exec.Command("git")
		command.Env = gitEnvWithout(
			[]string{"GIT_CONFIG_GLOBAL"},
			"GIT_CONFIG_NOSYSTEM=1",
			"HOME="+home,
			"XDG_CONFIG_HOME="+filepath.Join(home, "xdg"),
		)
		return command
	}

	identity, err := hostGitIdentity(git)
	if err != nil {
		t.Fatalf("host git identity: %v", err)
	}
	if !(identity.PerDirectory && !identity.IsComplete()) {
		t.Fatalf("identity %+v: want per-directory and incomplete", identity)
	}
	if identity.NeedsSetup() {
		t.Fatalf("identity %+v needs setup", identity)
	}
}
