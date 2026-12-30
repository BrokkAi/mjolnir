package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A warning startup finds is published before any client can attach, and a
// surface starts after the notices already published, so a notice would
// reach no dashboard started after the daemon (#2870). The warning rides in
// every snapshot instead: a client decodes it in its own language and
// reports it once, and the browser never sees its private paths.
func TestColdStartedDashboardReportsEc2StartupWarning(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	installIsolatedWriter(t)
	quiet := testRuntimeState(t)
	encoded, err := json.Marshal(feedMustChanges(t, quiet, nil, false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "startup_diagnostics") {
		t.Fatal("a daemon that found nothing at startup sent startup_diagnostics")
	}

	root := core.Ec2RecordsDir()
	other := filepath.Join(t.TempDir(), "other-store.db")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.Ec2OwnerFile), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	if err := state.hydrateDeadConfiguredEc2Operations(t.Context()); err != nil {
		t.Fatal(err)
	}
	english := requireOneStartupDiagnostic(t, state, other).English()
	snapshot := feedMustChanges(t, state, nil, false)
	encoded, err = json.Marshal(snapshot.In(l10n.For("fr")))
	if err != nil {
		t.Fatal(err)
	}
	var received wiretypes.RuntimeFrame
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	metadata := received.Projection.Metadata
	if len(metadata.StartupDiagnostics) != 1 || metadata.StartupDiagnostics[0].Text == english || !strings.Contains(metadata.StartupDiagnostics[0].Text, other) {
		t.Fatalf("a French client received startup diagnostics %+v; English is %q", metadata.StartupDiagnostics, english)
	}

	incarnation := received.Cursor.Incarnation
	cursor := wiretypes.RuntimeNoticeCursorAfter(incarnation, metadata.Notices)
	if replayed := cursor.TakeNew(incarnation, metadata.Notices); len(replayed) != 0 {
		t.Fatalf("an attaching surface replayed notices %+v", replayed)
	}
	if reported := cursor.TakeStartupDiagnostics(incarnation, metadata.StartupDiagnostics); len(reported) != 1 {
		t.Fatalf("a cold-started surface reported startup diagnostics %+v", reported)
	}
	state.pushNotice("", "later")
	changed := feedMustChanges(t, state, &snapshot.Cursor, false)
	if changed.Changes == nil || changed.Changes.Metadata == nil {
		t.Fatal("a later notice published no metadata")
	}
	if again := cursor.TakeStartupDiagnostics(changed.Cursor.Incarnation, changed.Changes.Metadata.StartupDiagnostics); len(again) != 0 {
		t.Fatalf("a later publication of the same daemon reported startup diagnostics again: %+v", again)
	}

	views, err := state.browserViews(nil)
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(views.Current)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public), other) {
		t.Fatal("the browser projection names a startup diagnostic's private path")
	}
}
