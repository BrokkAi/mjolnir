//go:build windows

package workerreview

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsHookFindsLongStackedReceipt(t *testing.T) {
	temp := pushTestRepository(t)
	// Size from this host's temp root, leaving room for the checkout while
	// ensuring even SHA-1 receipt names cross MAX_PATH.
	minimum := filepath.Join(temp, "x", "checkout", ".git", "refs", "mj", "reviewed-stacked", strings.Repeat("0", 40), strings.Repeat("0", 40))
	segmentLength := max(1, 262-len(utf16.Encode([]rune(minimum))))
	directory := filepath.Join(temp, strings.Repeat("d", segmentLength))
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(directory, "checkout")
	if err := os.Rename(filepath.Join(temp, "checkout"), root); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "checkout", "-qb", "prerequisite")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "prerequisite")
	testsGit(root, "checkout", "-qb", "feature", "origin/prerequisite")
	commit := pushTestCommit(t, root, "feature")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	id := pushTestOriginID(t, root)
	refPath := filepath.Join(root, ".git", "refs", "mj", "reviewed-stacked", id, tree)
	if length := len(utf16.Encode([]rune(refPath))); length <= 260 {
		t.Fatalf("receipt fixture must exceed MAX_PATH: %d %s", length, refPath)
	}
	pushTestRecordScoped(t, root, tree, commit, &id)
	hookTestInstall(t, root)
	// The launching Git explicitly disables long paths; the installed hook
	// must enable them for its own calls without relying on the caller.
	command := exec.Command("git", "-c", "core.longpaths=false", "push", "origin", "HEAD:refs/heads/feature")
	command.Dir = root
	command.Env = append(os.Environ(), "MJ_REVIEW_GATE=1")
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("reviewed push failed: %v: %s", err, output.Stderr)
	}
}
