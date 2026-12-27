//go:build unix

package controller

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A relative source is read as a GitHub owner/repository only when nothing is
// at that path. A path the controller cannot look through is a failure to
// inspect it, not a GitHub repository and not the caller's to fix.
func TestARelativeSourceIsReadAsGitHubOnlyWhenNothingIsThere(t *testing.T) {
	t.Chdir(t.TempDir())
	// A symbolic link loop fails the lookup with ELOOP, even for root, which
	// a directory without read permission does not.
	requireNoError(t, os.Symlink("projects", "projects"))
	config := core.DefaultConfig()
	_, err := CreateBundleFromSourcesInConfig(&config, []string{"projects/app"})
	requireErrorContains(t, err, "inspect local repository path")
	if _, refused := core.RefusalOf(err); refused {
		t.Fatalf("a path that could not be inspected was refused: %v", err)
	}
	created, err := CreateBundleFromSourcesInConfig(&config, []string{"owner/app"})
	requireNoError(t, err)
	if got := config.Bundles[created].Primary().Github; got == nil || *got != "owner/app" {
		t.Fatalf("github = %v", got)
	}
}
