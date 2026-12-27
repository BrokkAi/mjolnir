package sessionruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A current worker that cannot read its GitHub token copy refuses the state
// request with `InvalidRequest`, the code an older worker uses for an unknown
// method. The sync must report the refusal, not skip the session (#3217).
func TestGithubTokenSyncReportsARealWorkersReadFailure(t *testing.T) {
	unreadable := map[string]func(t *testing.T, path string){
		"a directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"invalid content": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("two words\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, create := range unreadable {
		t.Run(name, func(t *testing.T) {
			// Short: the test dials the worker's control socket here by its full path.
			root := core.ShortTempDir(t)
			create(t, filepath.Join(root, "github-token"))
			client := realWorkerClient(t, root)
			ctx := t.Context()
			target := core.CredentialSyncTarget{SessionID: SessionID, SyncGithubToken: true}
			action, err := ReconcileGithubToken(ctx, client, &target, new("tok"))
			if action != nil || err == nil || !strings.Contains(err.Error(), "GitHub token") {
				t.Fatalf("periodic sync = %v, %v, want the worker's read failure", action, err)
			}

			home := t.TempDir()
			target = SkillsSyncTarget(home)
			target.SessionID = SessionID
			target.SkipsLoginFileSync = true
			target.SyncGithubToken = true
			canonical := &SessionCanonical{
				Login:        async.Result[*CanonicalLogin]{Err: os.ErrNotExist},
				Skills:       CollectCanonicalSkills(&target),
				Github:       GithubSyncKnown{Token: new("tok")},
				SlopcopLogin: HostSlopcopLoginSignedOut{},
			}
			sync, err := ReconcileOn(ctx, client, &target, canonical)
			if err != nil {
				t.Fatal(err)
			}
			var github []core.StepFailure
			for _, failure := range sync.Failures {
				if failure.Step == core.SyncStepGithubToken {
					github = append(github, failure)
				}
			}
			if len(github) != 1 || !strings.Contains(github[0].Detail, "GitHub token") {
				t.Fatalf("failures = %#v, want one GitHub token failure", sync.Failures)
			}
		})
	}
}
