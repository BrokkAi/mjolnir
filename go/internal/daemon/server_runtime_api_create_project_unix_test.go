//go:build unix

package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func (e failingSaveExports) CreateBundleFromSources(context.Context, []string, bool) (controller.QuickBundleCreation, error) {
	return controller.QuickBundleCreation{}, e.err
}

// When the repository is on GitHub but the project save fails, the refusal
// the viewer shows names the repository and offers to use it, and keeps the
// save's own error, which can name host paths, in the daemon log only: one
// WARN line. A save the daemon refused keeps that refusal's text, in the
// reader's language when it has one, and logs no WARN.
func TestCreatedRepositoryWhoseSaveFailsIsRefusedWithoutTheSaveError(t *testing.T) {
	programs := t.TempDir()
	gh := "#!/bin/sh\n[ \"$1 $2\" = \"repo create\" ] || exit 2\necho \"https://github.com/me/$3\"\n"
	if err := os.WriteFile(filepath.Join(programs, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	secret := "/secret/host/path/config.toml"
	cases := []struct {
		name   string
		err    error
		want   string
		french string
		warn   bool
	}{
		{
			name:   "save error",
			err:    &fs.PathError{Op: "open", Path: secret, Err: syscall.EACCES},
			want:   "me/fresh is on GitHub, but it could not be saved as a project. Check the daemon log, then use the existing repository.",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet. Consultez le journal du démon, puis utilisez le dépôt existant.",
			warn:   true,
		},
		{
			name:   "refusal",
			err:    core.RefusalPreconditionf("GitHub's API rate limit was reached. Wait a few minutes and retry."),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: GitHub's API rate limit was reached. Wait a few minutes and retry.",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : La limite de requêtes de l'API GitHub est atteinte. Attendez quelques minutes et réessayez.",
		},
		{
			name:   "handoff after creation",
			err:    core.UpgradeHandoffWaitingRefusal(),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: a daemon upgrade handoff is waiting",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : un transfert de mise à niveau du démon est en attente",
		},
		{
			name:   "refusal without words",
			err:    core.RefusalPrecondition("The saved projects changed meanwhile."),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: The saved projects changed meanwhile.",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : The saved projects changed meanwhile.",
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
			if got := result.Err.Words().In(l10n.For("fr")); got != tc.french {
				t.Errorf("French refusal = %q, want %q", got, tc.french)
			}
			if code, ok := result.Err.Code(); !ok || code != core.GithubRepositoryExistsCode {
				t.Errorf("refusal code = %q, %v; want %q", code, ok, core.GithubRepositoryExistsCode)
			}
			var warnings []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
					warnings = append(warnings, line)
				}
			}
			switch {
			case !tc.warn && len(warnings) != 0:
				t.Errorf("a refused save logged\n%s", strings.Join(warnings, "\n"))
			case tc.warn && (len(warnings) != 1 || !strings.Contains(warnings[0], secret)):
				t.Errorf("daemon log does not keep the save error in one line:\n%s", logs.String())
			}
		})
	}
}
