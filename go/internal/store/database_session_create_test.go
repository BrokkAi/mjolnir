// Port of the tests in mj-store/src/database/session_create.rs.

package store

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 4e82c9302e: session_create_end mixed an SQL intent check with a stale cached session record
func TestSessionCreateEndReadsFailureBeforeCachePublication(t *testing.T) {
	const child = "MJ_TEST_CREATE_END_SNAPSHOT"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::session_create::tests",
			"TestSessionCreateEndReadsFailureBeforeCachePublication")).
			Env(child, "1").
			Env("MJ_INSTANCE", "create-end-snapshot").
			IsolatedStore(t.TempDir()).
			Run()
		return
	}

	owner := InstallIsolatedTestWriter()
	record := session("cancelled-create", "project")
	record.State = core.SessionStateProvisioning
	if err := SaveNewSession(&record, nil, false, false); err != nil {
		t.Fatal(err)
	}

	id := record.ID
	record.State = core.SessionStateStartupCleanup
	lastError := "creation cancelled"
	record.LastError = &lastError
	committed := make(chan struct{}, 1)
	publish := make(chan struct{}, 1)
	write := make(chan error, 1)
	go func() {
		_, err := submitDatabaseWrite("settle cancelled create", func(connection *Connection) (struct{}, error) {
			tx, err := connection.Begin()
			if err != nil {
				return struct{}{}, err
			}
			defer tx.Rollback()
			if err := updateLifecycleFields(tx, &record); err != nil {
				return struct{}{}, err
			}
			if err := tx.Commit(); err != nil {
				return struct{}{}, err
			}
			committed <- struct{}{}
			<-publish
			return struct{}{}, nil
		})
		write <- err
	}()
	select {
	case <-committed:
	case err := <-write:
		t.Fatalf("the write ended before it committed: %v", err)
	}
	cached, cachedErr := LoadSessionRecord(id)
	outcome, outcomeErr := SessionCreateEnd(id)
	publish <- struct{}{}
	if err := <-write; err != nil {
		t.Fatal(err)
	}

	if cachedErr != nil {
		t.Fatal(cachedErr)
	}
	if cached == nil {
		t.Fatal("the cached record is missing")
	}
	if cached.State != core.SessionStateProvisioning {
		t.Fatalf("cached state = %v", cached.State)
	}
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if failed, ok := outcome.(CreateEndFailed); !ok || failed.Message != "creation cancelled" {
		t.Fatalf("outcome = %#v", outcome)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
}
