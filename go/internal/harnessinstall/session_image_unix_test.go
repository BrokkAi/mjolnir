//go:build unix

// Port of the tests in mj-harness-install/src/session_image.rs
// (`#[cfg(all(test, unix))]`).

package harnessinstall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func sessionImageExecutable(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// sessionImageRunSnippet runs the exact install-layer snippet against a fake
// `mise` whose `bin-paths` prints miseOutput and exits with status.
func sessionImageRunSnippet(t *testing.T, root, miseOutput string, status int) ([]byte, error) {
	t.Helper()
	fake := filepath.Join(root, "fake")
	if err := os.MkdirAll(fake, 0o777); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = bin-paths ] || exit 64\ncat <<'EOF_PATHS'\n%s\nEOF_PATHS\nexit %d\n", miseOutput, status)
	sessionImageExecutable(t, filepath.Join(fake, "mise"), script)
	binDir := filepath.Join(root, "out bin")
	command := exec.Command("/bin/sh", "-c", fallbackWrappersCommand(binDir))
	command.Env = append(os.Environ(), "PATH="+fake+":/usr/bin:/bin")
	return command.CombinedOutput()
}

func TestFallbackWrappersRunBakedToolsWithFirstDirectoryWinning(t *testing.T) {
	root := t.TempDir()
	// A space and a single quote exercise the quoting at both levels.
	first := filepath.Join(root, "first dir")
	second := filepath.Join(root, "it's second")
	missing := filepath.Join(root, "missing")
	for _, directory := range []string{first, second} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	sessionImageExecutable(t, filepath.Join(first, "gh"), "#!/bin/sh\necho first-gh \"$0\" \"$@\"\n")
	sessionImageExecutable(t, filepath.Join(second, "gh"), "#!/bin/sh\necho second-gh\n")
	sessionImageExecutable(t, filepath.Join(second, "node"), "#!/bin/sh\necho node \"$1\"\n")
	if err := os.WriteFile(filepath.Join(second, "data"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	listing := fmt.Sprintf("%s\n%s\n\n%s", first, missing, second)

	// Building from an earlier session image leaves its wrappers behind;
	// they must neither win over the new recipe's tools nor survive it.
	bin := filepath.Join(root, "out bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	sessionImageExecutable(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho stale-gh\n")
	sessionImageExecutable(t, filepath.Join(bin, "removed"), "#!/bin/sh\necho stale-removed\n")

	if output, err := sessionImageRunSnippet(t, root, listing, 0); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(bin, "data")); !os.IsNotExist(err) {
		t.Fatalf("a non-executable got a wrapper: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bin, "removed")); !os.IsNotExist(err) {
		t.Fatalf("a stale wrapper survived: %v", err)
	}
	for _, name := range []string{"gh", "node"} {
		info, err := os.Stat(filepath.Join(bin, name))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o755 {
			t.Fatalf("%s mode %o", name, mode)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		output, err := exec.Command(filepath.Join(bin, name), args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(output)
	}
	if got, want := run("gh", "a b", "c"), fmt.Sprintf("first-gh %s a b c\n", filepath.Join(first, "gh")); got != want {
		t.Fatalf("gh printed %q, want %q", got, want)
	}
	if got := run("node", "x"); got != "node x\n" {
		t.Fatalf("node printed %q", got)
	}
}

func TestFallbackWrappersAcceptAnEmptyToolList(t *testing.T) {
	root := t.TempDir()
	if output, err := sessionImageRunSnippet(t, root, "", 0); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	entries, err := os.ReadDir(filepath.Join(root, "out bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("%d wrappers for no tools", len(entries))
	}
}

func TestFallbackWrappersFailWhenMiseBinPathsFails(t *testing.T) {
	root := t.TempDir()
	if output, err := sessionImageRunSnippet(t, root, "", 3); err == nil {
		t.Fatalf("the snippet succeeded: %s", output)
	}
}

func TestContainerfilePutsFallbackWrappersAfterShimsAndBeforeChown(t *testing.T) {
	base := ImageBase{
		Reference: "docker.io/library/ubuntu:noble@sha256:" + strings.Repeat("a", 64),
		User:      "hel",
		Workdir:   "/workspace",
	}
	mise := MiseArtifact{
		URL:     "https://example.invalid/mise",
		Version: "1",
		Sha256:  strings.Repeat("b", 64),
	}
	text, err := Containerfile(&base, "linux/amd64", &mise, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "PATH=/opt/mise/shims:/opt/mj-image/bin:$PATH\n") {
		t.Fatal(text)
	}
	install := strings.Index(text, "&& mise install && rm -rf '/opt/mj-image/bin' && mkdir -p '/opt/mj-image/bin'")
	chown := strings.Index(text, "&& chown -R hel")
	if install < 0 || chown < 0 || install >= chown {
		t.Fatalf("install at %d, chown at %d:\n%s", install, chown, text)
	}
}
