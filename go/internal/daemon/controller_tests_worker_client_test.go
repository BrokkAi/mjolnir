//go:build unix

// Rust gates this module with #[cfg(unix)]: it starts a Unix stand-in relay or shell fixture.

package daemon

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/workerbin"
)

func TestMain(m *testing.M) {
	// Fixtures install this test binary as a session's worker, so it runs
	// worker commands as the worker does and never runs its suite for one.
	if len(os.Args) >= 2 && os.Args[1] == "worker" {
		os.Exit(workerbin.Main())
	}
	os.Exit(sessionruntime.RunWithAWSHelperFixture(m.Run))
}

// An open AWS failure outlives the task that reported it: the replacement
// task's first clean cycle is reported too, so the notices end the failure and
// report a later recurrence.
func TestAReplacedRenewalTaskStillEndsTheFailureItsPredecessorReported(t *testing.T) {
	home, scratch := t.TempDir(), t.TempDir()
	token := filepath.Join(scratch, "token-source")
	requireNoError(t, os.WriteFile(token, []byte("pat"), 0600))
	cli := sessionruntime.GrantingAwsCli(scratch)
	root := filepath.Join(scratch, "session")
	requireNoError(t, os.Mkdir(root, 0755))
	marker := filepath.Join(root, "install-fails")
	requireNoError(t, os.WriteFile(marker, nil, 0600))
	target := sessionruntime.AwsSyncSessionNamed(home, root, token, cli, "replaced", nil)
	coordinator := sessionruntime.SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	coordinator.Handle.SetTargets([]core.CredentialSyncTarget{target})
	nextPartial := func() core.CredentialSyncResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for {
			result, ok := coordinator.Result(ctx)
			if !ok {
				t.Fatal("a renewal result did not arrive")
			}
			if result.Partial {
				return result
			}
		}
	}
	var notices CredentialSyncNotices
	state := core.StateState{}
	failed := nextPartial()
	if len(failed.Failures()) == 0 {
		t.Fatalf("expected failure: %+v", failed)
	}
	if _, ok := notices.notice(&failed, &state); !ok {
		t.Fatal("failure was not reported")
	}
	requireNoError(t, os.Remove(marker))
	changed := target
	source := *target.AwsCredentials
	source.Environment = maps.Clone(source.Environment)
	source.Environment["AWS_REGION"] = "us-east-2"
	changed.AwsCredentials = &source
	coordinator.Handle.SetTargets([]core.CredentialSyncTarget{changed})
	clean := nextPartial()
	if len(clean.Failures()) != 0 {
		t.Fatalf("expected clean result: %+v", clean)
	}
	if notice, ok := notices.notice(&clean, &state); ok {
		t.Fatalf("unexpected notice: %s", notice)
	}
	if _, ok := notices.notice(&failed, &state); !ok {
		t.Fatal("recurrence was not reported")
	}
}
