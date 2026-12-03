// Port of the tests in mj-store/src/database/target_secrets.rs.

package store

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func targetSecretsRuntime(environment ...[2]string) core.TargetRuntimeSettings {
	values := map[string]string{}
	for _, entry := range environment {
		values[entry[0]] = entry[1]
	}
	return core.TargetRuntimeSettings{
		Kind:            "local-podman",
		Connection:      core.TargetConnectionLocal{},
		ExecutionPolicy: core.ExecutionPolicyConfiguredApprovals,
		Environment:     values,
	}
}

// Rows written before secrets were recorded as references hold the resolved
// value in every copy of the runtime; the scrub must reach them all, leave
// literals and other targets alone, and be a no-op the second time.
func TestScrubMovesResolvedSecretsOutOfEveryRecordedRuntimeAndIsIdempotent(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	session := TestSession("scrubbed", "project")
	session.TargetTemplateID = "sandbox"
	sessionRuntime := targetSecretsRuntime([2]string{"API_KEY", "sk-secret-value"}, [2]string{"MODE", "fast"})
	session.TargetRuntime = &sessionRuntime
	other := TestSession("other-target", "project")
	other.TargetTemplateID = "elsewhere"
	otherRuntime := targetSecretsRuntime([2]string{"API_KEY", "literal-here"})
	other.TargetRuntime = &otherRuntime
	if err := SaveSessionTo(path, &session); err != nil {
		t.Fatal(err)
	}
	if err := SaveSessionTo(path, &other); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	// Saving a session records its physical environment, with a copy of the
	// runtime, and a Move in flight records a prepared destination whose
	// target is not named beside it.
	var placementText string
	if err := connection.QueryRow("SELECT placement_json FROM environments WHERE owner_session_id='scrubbed'").Scan(&placementText); err != nil {
		t.Fatal(err)
	}
	placement, err := jsonvalue.Parse([]byte(placementText))
	if err != nil {
		t.Fatal(err)
	}
	encodedRuntime, err := json.Marshal(targetSecretsRuntime([2]string{"API_KEY", "sk-secret-value"}))
	if err != nil {
		t.Fatal(err)
	}
	destinationRuntime, err := jsonvalue.Parse(encodedRuntime)
	if err != nil {
		t.Fatal(err)
	}
	placementObject := placement.(jsonvalue.Object)
	placementObject.Set("prepared_destination", jsonvalue.Object{
		{Key: "operation_id", Value: "move-1"},
		{Key: "destination", Value: jsonvalue.Object{{Key: "runtime", Value: destinationRuntime}}},
	})
	encodedPlacement, err := jsonvalue.Marshal(placementObject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("UPDATE environments SET placement_json=?1 WHERE owner_session_id='scrubbed'", string(encodedPlacement)); err != nil {
		t.Fatal(err)
	}
	// A lease keeps the target it was created on: a Move's retained source
	// still holds the old target's runtime while its session moved on.
	oldTargetRuntime, err := json.Marshal(targetSecretsRuntime([2]string{"API_KEY", "old-target-literal"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, target_template_id, runtime_json)
                 SELECT 'retained-source', environment_id, worker_session_id, kind, host, resource_id, 'old-target', ?1
                   FROM environment_workers WHERE worker_session_id='scrubbed' LIMIT 1`, string(oldTargetRuntime)); err != nil {
		t.Fatal(err)
	}
	// A store created at this revision has nothing to repair; one upgraded
	// from an earlier revision is marked by the migration.
	pending := func() int64 {
		t.Helper()
		var count int64
		if err := connection.QueryRow("SELECT count(*) FROM target_secret_scrub_pending").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := pending(); got != 0 {
		t.Fatalf("%d pending scrubs in a new store", got)
	}
	if changed, err := scrubResolvedTargetSecretsIn(connection, &TargetEnvironmentReferences{}); err != nil || changed != 0 {
		t.Fatalf("(%d, %v)", changed, err)
	}
	if _, err := connection.Exec("INSERT INTO target_secret_scrub_pending(singleton) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	templates := TargetEnvironmentReferences{
		byTarget: map[string]map[string]core.EnvironmentValue{
			"sandbox": {"API_KEY": core.EnvironmentValueFromSecret{Value: "stored"}},
		},
		literalKeys: map[string]struct{}{},
	}
	changed, err := scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	// The session row, its environment, and its worker lease.
	if changed != 3 {
		t.Fatalf("changed %d rows", changed)
	}
	if got := pending(); got != 0 {
		t.Fatalf("the repair runs once: %d pending", got)
	}
	var retained string
	if err := connection.QueryRow("SELECT runtime_json FROM environment_workers WHERE lease_id='retained-source'").Scan(&retained); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(retained, "old-target-literal") {
		t.Fatal(retained)
	}
	var reference core.EnvironmentValue = core.EnvironmentValueFromSecret{Value: "stored"}
	scrubbed, err := loadSessionWith(connection, "scrubbed", configuredSessionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	if scrubbed == nil {
		t.Fatal("scrubbed session is missing")
	}
	recorded := scrubbed.TargetRuntime
	if want := map[string]string{"MODE": "fast"}; !maps.Equal(recorded.Environment, want) {
		t.Fatalf("environment %v, want %v", recorded.Environment, want)
	}
	if want := map[string]core.EnvironmentValue{"API_KEY": reference}; !maps.Equal(recorded.EnvironmentReferences, want) {
		t.Fatalf("environment references %v, want %v", recorded.EnvironmentReferences, want)
	}
	untouched, err := loadSessionWith(connection, "other-target", configuredSessionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	if untouched == nil {
		t.Fatal("other session is missing")
	}
	if value := untouched.TargetRuntime.Environment["API_KEY"]; value != "literal-here" {
		t.Fatalf("other target's literal became %q", value)
	}
	var stored string
	if err := connection.QueryRow("SELECT group_concat(target_runtime_json) FROM sessions").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "sk-secret-value") {
		t.Fatal(stored)
	}
	if err := connection.QueryRow("SELECT placement_json FROM environments WHERE owner_session_id='scrubbed'").Scan(&placementText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(placementText, "sk-secret-value") {
		t.Fatal(placementText)
	}
	if count := strings.Count(placementText, "environment_references"); count != 2 {
		t.Fatalf("%d references in %s", count, placementText)
	}
	var leases string
	if err := connection.QueryRow("SELECT group_concat(runtime_json) FROM environment_workers").Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(leases, "environment_references") || strings.Contains(leases, "sk-secret-value") {
		t.Fatal(leases)
	}
	again, err := scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("a second scrub changed %d rows", again)
	}
	// A literal recorded after the upgrade stays a literal when its target's
	// configuration later makes that key a reference.
	later := TestSession("later", "project")
	later.TargetTemplateID = "sandbox"
	laterRuntime := targetSecretsRuntime([2]string{"API_KEY", "plain"})
	later.TargetRuntime = &laterRuntime
	if err := SaveSessionTo(path, &later); err != nil {
		t.Fatal(err)
	}
	if changed, err := scrubResolvedTargetSecretsIn(connection, &templates); err != nil || changed != 0 {
		t.Fatalf("(%d, %v)", changed, err)
	}
	kept, err := loadSessionWith(connection, "later", configuredSessionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	if kept == nil {
		t.Fatal("the later session is missing")
	}
	if value := kept.TargetRuntime.Environment["API_KEY"]; value != "plain" {
		t.Fatalf("API_KEY became %q", value)
	}
	if len(kept.TargetRuntime.EnvironmentReferences) != 0 {
		t.Fatalf("%v", kept.TargetRuntime.EnvironmentReferences)
	}
	// A key another target gives a plain value is never guessed at for a
	// runtime that does not name its target.
	templates.literalKeys["API_KEY"] = struct{}{}
	if without := templates.withoutATarget(); len(without) != 0 {
		t.Fatalf("%v", without)
	}
}

const targetSecretsSentinel = "sk-super-secret-legacy-sentinel-987654321"

// targetSecretsLegacyStore is a store upgraded from before revision 157: one
// session whose recorded runtime holds the sentinel as a resolved secret,
// and the mark the upgrade leaves.
func targetSecretsLegacyStore(t *testing.T, path string) TargetEnvironmentReferences {
	t.Helper()
	// Several rows share a page, as a real store's do, so a rewritten row
	// leaves its earlier bytes in the page's free space.
	for index := range 6 {
		session := TestSession(fmt.Sprintf("legacy-%d", index), "project")
		session.TargetTemplateID = "sandbox"
		runtime := targetSecretsRuntime([2]string{"API_KEY", targetSecretsSentinel})
		session.TargetRuntime = &runtime
		if err := SaveSessionTo(path, &session); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("INSERT INTO target_secret_scrub_pending(singleton) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	return TargetEnvironmentReferences{
		byTarget: map[string]map[string]core.EnvironmentValue{
			"sandbox": {"API_KEY": core.EnvironmentValueFromSecret{Value: "stored"}},
		},
		literalKeys: map[string]struct{}{},
	}
}

// targetSecretsSentinelOnDisk is where the sentinel survives: the database
// file or its log.
func targetSecretsSentinelOnDisk(path string) []string {
	contains := func(suffix string) bool {
		bytes, _ := os.ReadFile(path + suffix)
		return strings.Contains(string(bytes), targetSecretsSentinel)
	}
	found := []string{}
	for _, file := range [][2]string{{"", "database"}, {"-wal", "log"}} {
		if contains(file[0]) {
			found = append(found, file[1])
		}
	}
	return found
}

// The scrub frees pages that held a secret. They must be zeroed and the log
// frames that still carry their earlier images dropped, or the secret is
// still readable from the files.
func TestScrubbingLeavesNoSecretInTheDatabaseFileOrItsLog(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	templates := targetSecretsLegacyStore(t, path)
	if found := targetSecretsSentinelOnDisk(path); !slices.Equal(found, []string{"database"}) {
		t.Fatalf("the fixture holds it: %q", found)
	}

	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 18 {
		t.Fatalf("changed %d rows", changed)
	}
	if found := targetSecretsSentinelOnDisk(path); len(found) != 0 {
		t.Fatalf("the sentinel survives in %q", found)
	}
	var secureDelete int64
	if err := connection.QueryRow("PRAGMA secure_delete").Scan(&secureDelete); err != nil {
		t.Fatal(err)
	}
	if secureDelete != 0 {
		t.Fatalf("the previous setting is restored: secure_delete = %d", secureDelete)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if found := targetSecretsSentinelOnDisk(path); len(found) != 0 {
		t.Fatalf("the sentinel survives in %q", found)
	}
}

// A reader that holds the log keeps the earlier page images alive. The
// repair then stays marked, and the next start finishes it.
func TestAReaderHoldingTheLogLeavesTheRepairMarkedUntilItLetsGo(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	templates := targetSecretsLegacyStore(t, path)
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec("PRAGMA busy_timeout = 0;"); err != nil {
		t.Fatal(err)
	}
	reader, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := reader.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil {
		t.Fatal(err)
	}
	pending := func() int64 {
		t.Helper()
		var count int64
		if err := connection.QueryRow("SELECT count(*) FROM target_secret_scrub_pending").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	changed, err := scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 18 {
		t.Fatalf("changed %d rows", changed)
	}
	if got := pending(); got != 1 {
		t.Fatalf("the log could not be truncated, so the mark stays: %d", got)
	}
	if _, err := reader.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}

	changed, err = scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Fatalf("nothing is left to rewrite: changed %d rows", changed)
	}
	if got := pending(); got != 0 {
		t.Fatalf("%d pending", got)
	}
	if found := targetSecretsSentinelOnDisk(path); len(found) != 0 {
		t.Fatalf("the sentinel survives in %q", found)
	}
	changed, err = scrubResolvedTargetSecretsIn(connection, &templates)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Fatalf("changed %d rows", changed)
	}
}
