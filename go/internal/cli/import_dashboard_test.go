// Port of the tests of mj-cli/src/import.rs that exercise what the dashboard
// uses: the native session discovery and locating a session across homes.
// The tests of the `mj import` command itself (import_native, import_source,
// indexed_import_source and the argument parsing) are in import_test.go.

package cli

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestImportLatestOpencodeSessionAcrossHomesUsesSessionTimestamp(t *testing.T) {
	directory := t.TempDir()
	homeA := filepath.Join(directory, "home-a")
	homeB := filepath.Join(directory, "home-b")
	for _, fixture := range []struct {
		home      string
		id        string
		updatedAt int64
		fileMtime int64
	}{
		{homeA, "older-session", 1_794_272_400_000, 1_800_000_000},
		{homeB, "newer-session", 1_794_272_500_000, 1_700_000_000},
	} {
		data := filepath.Join(fixture.home, ".data/opencode")
		if err := os.MkdirAll(data, 0o755); err != nil {
			t.Fatal(err)
		}
		database := filepath.Join(data, "opencode.db")
		connection, err := sql.Open("sqlite", database)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := connection.Exec(`CREATE TABLE session_v2 (id TEXT, title TEXT, directory TEXT,
                    time_created INTEGER, time_updated INTEGER, parent_id TEXT);`); err != nil {
			t.Fatal(err)
		}
		if _, err := connection.Exec("INSERT INTO session_v2 VALUES (?1, 'Session', '/work/app', ?2, ?2, NULL)", fixture.id, fixture.updatedAt); err != nil {
			t.Fatal(err)
		}
		if err := connection.Close(); err != nil {
			t.Fatal(err)
		}
		modified := time.Unix(fixture.fileMtime, 0)
		if err := os.Chtimes(database, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	home, located, err := locateClientNativeSession(
		core.HarnessKindOpenCode,
		[]string{homeA, homeB},
		mjimport.ClaudeSessionSelectionLatest{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if home != homeB {
		t.Fatalf("home %q, want %q", home, homeB)
	}
	if located.NativeSessionID != "newer-session" {
		t.Fatalf("session %q, want newer-session", located.NativeSessionID)
	}
}

// importDialogText is the rendered dashboard as one string of cell symbols.
func importDialogText(t *testing.T, dashboard *tui.DashboardState) string {
	t.Helper()
	buffer := uv.NewBuffer(120, 40)
	tui.RenderCombined(chat.NewFrame(buffer), dashboard, map[string]*chat.ActiveChat{}, nil, false)
	return strings.Join(chat.BufferLines(buffer), "")
}

// Hard-won: 9ca25dbd2: Sessions Open kept scanning forever after skipping DSH's native store.
// Hard-won: 9913663aa: the multi-home Import scan never reported completion, so "scanning 0/0" stayed forever.
func TestNativeDiscoverySettlesTheDialogWithoutLocalHistory(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "profile")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	home2 := filepath.Join(directory, "profile2")
	if err := os.Mkdir(home2, 0o755); err != nil {
		t.Fatal(err)
	}
	type profile struct {
		id   string
		kind core.HarnessKind
	}
	profiles := []profile{
		{"bedrock-claude", core.HarnessKindClaude},
		{"dsh", core.HarnessKindDsh},
	}
	dashboard := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	dashboard.ShowResumeDialog(1, tui.ResumeProfilePlaceholders(func(yield func(string, core.HarnessKind) bool) {
		for _, profile := range profiles {
			if !yield(profile.id, profile.kind) {
				return
			}
		}
	}))
	dashboard.ApplyResumeCandidates(1, client.ResumeCandidates{}, nil)
	request, ok := dashboard.ResumeSearchRequestID()
	if !ok {
		t.Fatal("the resume dialog has no search request")
	}
	dashboard.ApplyWikiSearch(request, client.WikiSearchPage{
		Rows:   []client.WikiRow{},
		Status: client.WikiStatus{State: client.WikiIndexStateReady},
	})
	for range 2 {
		dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
	}
	if !strings.Contains(importDialogText(t, dashboard), "scanning") {
		t.Fatal("the dialog does not show the scan before it starts")
	}
	cache := mjimport.NewNativeScanCache()
	for _, profile := range profiles {
		completed := discoverImportHomes(profile.id, profile.kind, []string{home, home2}, cache, func(partial *tui.ImportProfileOption) {
			snapshot := *partial
			snapshot.Sessions = slices.Clone(partial.Sessions)
			dashboard.ApplyResumeProfile(1, snapshot)
			if _, running := partial.Scan.(tui.ImportScanRunning); running {
				if !strings.Contains(importDialogText(t, dashboard), "scanning") {
					t.Error("a running scan does not show as scanning")
				}
			}
		})
		if _, done := completed.Scan.(tui.ImportScanDone); !done {
			t.Fatalf("%+v", completed)
		}
		dashboard.ApplyResumeProfile(1, completed)
	}
	rendered := importDialogText(t, dashboard)
	if !strings.Contains(rendered, "No importable sessions") {
		t.Fatalf("no empty-state text: %s", rendered)
	}
	if strings.Contains(strings.ToLower(rendered), "scanning") {
		t.Fatalf("still scanning: %s", rendered)
	}
	if strings.Contains(rendered, "Scan failed") {
		t.Fatalf("scan failed: %s", rendered)
	}
	_, afterImport, found := strings.Cut(rendered, "Import")
	if !found {
		t.Fatalf("no Import tab: %s", rendered)
	}
	tabTail, _, found := strings.Cut(afterImport, "Archived")
	if !found {
		t.Fatalf("no Archived tab: %s", rendered)
	}
	if strings.TrimSpace(tabTail) != "" {
		t.Fatalf("unexpected Import tab indicator: %q", tabTail)
	}

	// An absent store is empty; an existing, unreadable store still fails
	// visibly.
	if err := os.WriteFile(filepath.Join(home, "projects"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	failed := discoverImportHomes("bedrock-claude", core.HarnessKindClaude, []string{home2, home}, cache, func(*tui.ImportProfileOption) {})
	if _, failedScan := failed.Scan.(tui.ImportScanFailed); !failedScan {
		t.Fatalf("scan %+v, want failed", failed.Scan)
	}
	dashboard.ApplyResumeProfile(1, failed)
	rendered = importDialogText(t, dashboard)
	if !strings.Contains(rendered, "Scan failed for bedrock-claude") {
		t.Fatalf("no failure text: %s", rendered)
	}
	if strings.Contains(strings.ToLower(rendered), "scanning") {
		t.Fatalf("still scanning: %s", rendered)
	}
}

// Hard-won: 1fe0c7aa4f: Launch finding I2-16 saw one native Grok session twice in import discovery; this checks the deduplicated session listing.
func TestANativeSessionIsListedOnce(t *testing.T) {
	option := func(id, title string) tui.ImportSessionOption {
		return tui.ImportSessionOption{NativeSessionID: id, Title: title}
	}
	var sessions []tui.ImportSessionOption
	pushUniqueSession(&sessions, option("c8180e55", "newest"))
	pushUniqueSession(&sessions, option("7459ec1d", "other"))
	pushUniqueSession(&sessions, option("c8180e55", "older copy"))
	var titles []string
	for _, session := range sessions {
		titles = append(titles, session.Title)
	}
	if want := []string{"newest", "other"}; !slices.Equal(titles, want) {
		t.Fatalf("titles %v, want %v", titles, want)
	}
}

func TestDiscoveryChecksCurrentGitAvailabilityEvenWithCachedSessionMetadata(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "profile")
	project := filepath.Join(directory, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(home, "projects/test")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(map[string]any{
		"type": "user", "cwd": project, "sessionId": "native-test",
		"message": map[string]any{"role": "user", "content": "Investigate a hang"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "native-test.jsonl"), record, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := mjimport.NewNativeScanCache()
	scan := func() tui.ImportProfileOption {
		return discoverImportProfile("test", core.HarnessKindClaude, home, cache, func(*tui.ImportProfileOption) {})
	}
	profile := scan()
	if _, done := profile.Scan.(tui.ImportScanDone); !done {
		t.Fatalf("%+v", profile.Scan)
	}
	// Hard-won: DSH campaign 2026-10-23: Import tab reported unsupported DSH scans as failures
	for _, kind := range []core.HarnessKind{core.HarnessKindDsh, core.HarnessKindOpenCode} {
		skipped := discoverImportProfile("empty", kind, home, cache, func(*tui.ImportProfileOption) {})
		if _, done := skipped.Scan.(tui.ImportScanDone); !done {
			t.Fatalf("%v: %+v", kind, skipped.Scan)
		}
		if len(skipped.Sessions) != 0 {
			t.Fatalf("%v: sessions %+v", kind, skipped.Sessions)
		}
	}
	if len(profile.Sessions) != 1 {
		t.Fatalf("sessions %+v, want one", profile.Sessions)
	}
	if reason := profile.Sessions[0].UnavailableReason; reason == nil || *reason != "missing Git repo" || !profile.Sessions[0].MissingGitRepo {
		t.Fatalf("unavailable reason %v (missing repository: %v), want missing Git repo", reason, profile.Sessions[0].MissingGitRepo)
	}

	output, err := core.RunWithInput(exec.Command("git", "init", "--quiet", project), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("git init failed: %s", output.Stderr)
	}
	if reason := scan().Sessions[0].UnavailableReason; reason != nil {
		t.Fatalf("unavailable reason %q, want none", *reason)
	}

	if err := os.WriteFile(filepath.Join(project, ".git/config"), []byte("[broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile = scan()
	reason := profile.Sessions[0].UnavailableReason
	if reason == nil {
		t.Fatal("a broken Git config left the session available")
	}
	if !strings.Contains(*reason, "could not inspect Git repo") {
		t.Fatalf("reason %q", *reason)
	}
	if !strings.Contains(*reason, "bad config") {
		t.Fatalf("reason %q", *reason)
	}
}
