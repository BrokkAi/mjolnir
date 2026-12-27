//go:build unix

package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// failingSaveExports has a daemon publication and fails every project save
// with err.
type failingSaveExports struct {
	ExportRuntime
	err error
}

func (failingSaveExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return wiretypes.RuntimeProjection{}, true, nil
}

func (e failingSaveExports) CreateViewerBundle(context.Context, string, *[]string, bool) (controller.QuickBundleCreation, error) {
	return controller.QuickBundleCreation{}, e.err
}

// When the repository is on GitHub but the project save fails, the refusal
// the viewer shows names the repository and offers to use it, and keeps the
// save's own error, which can name host paths, in the daemon log only. A
// save the daemon refused keeps the words of that refusal.
func TestCreatedRepositoryWhoseSaveFailsIsRefusedWithoutTheSaveError(t *testing.T) {
	programs := t.TempDir()
	gh := "#!/bin/sh\n[ \"$1 $2\" = \"repo create\" ] || exit 2\necho \"https://github.com/me/$3\"\n"
	if err := os.WriteFile(filepath.Join(programs, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	secret := "/secret/host/path/config.toml"
	// As the config save fails: each step names its file in a layer of its
	// own, because the log's error chain shows an OS error without its path.
	saveErr := fmt.Errorf("lock config %s: %w", secret, &fs.PathError{Op: "open", Path: secret, Err: syscall.EACCES})
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "save error",
			err:  saveErr,
			want: "me/fresh is on GitHub, but it could not be saved as a project. Check the daemon log, then use the existing repository.",
		},
		{
			name: "refusal",
			err:  core.RefusalPreconditionf("GitHub's API rate limit was reached. Wait a few minutes and retry.").Wrap(saveErr),
			want: "me/fresh is on GitHub, but it could not be saved as a project: GitHub's API rate limit was reached. Wait a few minutes and retry.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLifecycleLogs(t)
			backend := NewApiBackend(client.SessionControl{}, noSessionStates, failingSaveExports{err: tc.err})
			result, err := backend.CreateProject(t.Context(), core.CreateProjectRequest{Repository: "fresh"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Failed {
				t.Fatalf("creation succeeded: %#v", result.Value)
			}
			if got := result.Err.Message(); got != tc.want {
				t.Errorf("refusal = %q, want %q", got, tc.want)
			}
			if code, ok := result.Err.Code(); !ok || code != core.GithubRepositoryExistsCode {
				t.Errorf("refusal code = %q, %v; want %q", code, ok, core.GithubRepositoryExistsCode)
			}
			text := logs.String()
			if !strings.Contains(text, `level=WARN msg="project creation failed"`) || !strings.Contains(text, secret) {
				t.Errorf("daemon log does not keep the save error:\n%s", text)
			}
		})
	}
}
