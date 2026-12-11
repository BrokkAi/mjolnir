//go:build windows

package workerreview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
)

func TestBoundedGitRecordsReviewRefUnderLongWindowsPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("long-", 20))
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	git := checkpoint.SystemGit{}
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base"},
	} {
		output, err := git.Run(root, &checkpoint.GitCommand{Arguments: args})
		if err != nil || output.Status != 0 {
			t.Fatalf("git %v: %v: %s", args, err, output.Stderr)
		}
	}
	runner := NewBoundedGit(30 * time.Second)
	defer runner.CancellationGuard().Cancel()
	if head, err := EnsureSessionStartHead(runner, root, "long-path-review-session"); err != nil || head == nil {
		t.Fatalf("record session start: %v, %v", head, err)
	}
}
