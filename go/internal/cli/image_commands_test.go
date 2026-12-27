// Port of the tests of mj-cli/src/image_commands.rs.

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestImageBuildPrintGolden(t *testing.T) {
	base := harnessinstall.ImageBase{
		Reference: "ghcr.io/brokkai/mjolnir/session-base@sha256:" + strings.Repeat("a", 64),
		User:      "hel",
		Workdir:   "/workspace",
	}
	mise := harnessinstall.MiseArtifact{
		Version: "2026.11.9",
		URL:     "https://github.com/jdx/mise/releases/download/v2026.11.9/mise-v2026.11.9-linux-x64-musl",
		Sha256:  "e55de2c37a08a9dfdb3ca95490f90f914b5ef362b62761f1bb2110e5d57210f7",
	}
	files := map[string]string{
		".nvmrc":    "24\n",
		"mise.toml": "[tools]\npython = \"3.15\"\n",
	}
	text, err := harnessinstall.Containerfile(&base, "linux/amd64", &mise, files, []core.HarnessKind{})
	if err != nil {
		t.Fatal(err)
	}
	core.AssertGolden(t, "testdata", "image-build-print", text)
}

func TestImageStatusGolden(t *testing.T) {
	status := []client.ImageStatus{
		{
			Platform:  "linux/amd64",
			Image:     "localhost:5000/projects/app:0123456789abcdef",
			Current:   pointer(true),
			NoBuilder: false,
		},
		{
			Platform:  "linux/arm64",
			Image:     "localhost:5000/projects/app:fedcba9876543210",
			Current:   pointer(false),
			NoBuilder: false,
		},
		{
			Platform:  "linux/riscv64",
			Image:     "localhost:5000/projects/app:0011223344556677",
			Current:   nil,
			NoBuilder: false,
		},
	}
	core.AssertGolden(t, "testdata", "image-status", renderImageStatus(status))
}

func TestImageRecipeUsesTheLinkedWorktreeButNotTheBareDotGitParent(t *testing.T) {
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		output, err := core.RunWithInput(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !output.Status.Success() {
			t.Fatalf("git %v: %s", args, output.Stderr)
		}
	}

	root := filepath.Join(t.TempDir(), "projects")
	src := t.TempDir()
	git(src, "init", "-b", "main")
	git(src, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	bare := filepath.Join(root, ".git")
	git(src, "clone", "--bare", src, bare)
	git(bare, "worktree", "add", "-b", "feat", "../feat")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}

	if got, _, err := collectImageRecipe(t.Context(), &sub); err == nil || !strings.Contains(err.Error(), "--path must be inside a repository") {
		t.Errorf("expected outside repository error, got root %q and error %v", got, err)
	}
	feat := filepath.Join(root, "feat")
	nested := filepath.Join(feat, "x")
	if err := os.Mkdir(nested, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(feat, ".nvmrc"), []byte("24\n"), 0644); err != nil {
		t.Fatal(err)
	}
	want, err := core.Canonicalize(feat)
	if err != nil {
		t.Fatal(err)
	}
	if got, files, err := collectImageRecipe(t.Context(), &nested); err != nil || got != want || files[".nvmrc"] != "24\n" {
		t.Errorf("linked recipe: root %q files %v error %v", got, files, err)
	}
}
