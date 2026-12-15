package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestUsageWikiMetaFiltersToolsAndPrefersThisInstance(t *testing.T) {
	root := t.TempDir()
	db, err := store.OpenConnection(filepath.Join(root, "wiki.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE files(path TEXT,session_id TEXT,title TEXT,project TEXT,tool TEXT,kind TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ path, id, title, tool, kind string }{
		{filepath.Join(root, "sessions", "owned"), "duplicate", "owned", "mjolnir", "main"},
		{filepath.Join(root, "other"), "native", "native", "claude", "main"},
		{filepath.Join(root, "child"), "child", "child", "mjolnir", "subagent"},
		{filepath.Join(root, "..", "outside"), "duplicate", "outside", "mjolnir", "main"},
	} {
		if _, err := db.Exec(`INSERT INTO files(path,session_id,title,project,tool,kind) VALUES (?1,?2,?3,'project',?4,?5)`, row.path, row.id, row.title, row.tool, row.kind); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := loadUsageWikiMeta(ctx, db, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wiki scan: %v", err)
	}
	metadata, err := loadUsageWikiMeta(context.Background(), db, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) != 1 || metadata["duplicate"].Title != "owned" {
		t.Fatalf("metadata: %+v", metadata)
	}
}

func TestUsageProjectMatcherMatchesCloneAndCatalogBasename(t *testing.T) {
	repo := "/home/user/repo"
	bundles := map[string]core.ProjectBundle{"other": {Repositories: []core.ProjectRepository{{Local: &repo}}}}
	match := usageProjectMatcher(repo, core.ProjectCatalogView{}, bundles)
	if !match("", repo+"/.mj/clones/123", "clone") {
		t.Fatal("managed clone did not match when another bundle matched")
	}
	if match("", "/home/user/repository", "clone") {
		t.Fatal("matched unrelated path prefix")
	}
	clone := repo + "/.mj/clones/123"
	for _, tc := range []struct {
		query, dir string
		want       bool
	}{
		{clone, clone, true},
		{clone, repo + "/.mj/clones/456", false},
		{repo, clone, true},
		{"repo", clone, true},
		{clone, repo, false},
	} {
		if got := usageProjectMatcher(tc.query, core.ProjectCatalogView{}, nil)("", tc.dir, ""); got != tc.want {
			t.Errorf("query %q, dir %q: %v", tc.query, tc.dir, got)
		}
	}
	identity := core.RepositoryIdentityLocal{Root: "/actual/repo"}
	catalog := core.ProjectCatalogView{Locations: []core.ProjectLocation{{Directory: "/some/repo", Identity: identity}}, Projects: []core.SavedProject{{BundleID: "catalog", Project: core.ProjectBundleSnapshot{Identities: map[string]core.RepositoryIdentity{"one": identity}}}}}
	if !usageProjectMatcher("repo", catalog, nil)("", "", "catalog") {
		t.Fatal("catalog location basename not matched")
	}
	local := "/another/wanted"
	catalog.Projects = append(catalog.Projects, core.SavedProject{BundleID: "local", Project: core.ProjectBundleSnapshot{Bundle: core.ProjectBundle{Repositories: []core.ProjectRepository{{Local: &local}}}}})
	if !usageProjectMatcher("wanted", catalog, nil)("", "", "local") {
		t.Fatal("catalog local basename not matched")
	}
	workspace := "/workspace/repo"
	guarded := usageProjectMatcher(workspace, core.ProjectCatalogView{}, map[string]core.ProjectBundle{"own": {Repositories: []core.ProjectRepository{{Local: &workspace}}}})
	if !guarded("", "", "own") || guarded("", workspace, "other") {
		t.Fatal("ambiguous container path matched unrelated bundle")
	}
}

func TestHistoryRetainedProjectMatcherAmbiguity(t *testing.T) {
	conn, err := store.OpenConnection(filepath.Join(t.TempDir(), "history-matcher.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = conn.Exec(`CREATE TABLE session_contexts(session_id TEXT, bundle_id TEXT);
	CREATE TABLE project_session_aliases(session_id TEXT, bundle_id TEXT);
	CREATE TABLE project_catalog(bundle_id TEXT);
	CREATE TABLE project_aliases(bundle_id TEXT, canonical_id TEXT);
	INSERT INTO session_contexts VALUES ('a','one'),('b','two'),('c','one');
	INSERT INTO project_session_aliases VALUES ('a','alias-a'),('b','alias-b'),('c','alias-c')`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := historyRetainedProjectMatcher(ctx, conn, func(_, _, _ string) bool { return true }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled retained project scan: %v", err)
	}
	for _, tc := range []struct {
		name, query string
		alias       bool
	}{
		{"aliases", "/workspace/repo", true},
		{"directory fallback", "/workspace/repo", false},
		{"host path", "/host/repo", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match, err := historyRetainedProjectMatcher(context.Background(), conn, func(_, dir, bundle string) bool {
				if tc.alias {
					return strings.HasPrefix(bundle, "alias-")
				}
				return dir == tc.query
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range []struct{ id, bundle string }{{"a", "one"}, {"c", "one"}, {"b", "two"}} {
				if bundle, ok := match(entry.id, tc.query); !ok || bundle != entry.bundle {
					t.Fatalf("%s: bundle %q matched %v", entry.id, bundle, ok)
				}
			}
		})
	}
}

func TestHistoryUsageRetiredProjectIDReused(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	oldPath, newPath := "/host/old-repo", "/host/new-repo"
	snapshot := func(path string) core.ProjectBundleSnapshot {
		return core.ProjectBundleSnapshot{
			Bundle:         core.ProjectBundle{PrimaryRepo: "repo", Repositories: []core.ProjectRepository{{ID: "repo", Local: &path, Destination: "."}}},
			Identities:     map[string]core.RepositoryIdentity{"repo": core.RepositoryIdentityLocal{Root: path}},
			NetworkSources: map[string]core.NetworkGitSource{},
		}
	}
	old, current := snapshot(oldPath), snapshot(newPath)
	if _, err := store.StoreCatalogProject("project", &old, true); err != nil {
		t.Fatal(err)
	}
	oldSession := store.TestSession("old", "project")
	if err := store.SaveSessionTo(store.DatabasePath(), &oldSession); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreCatalogProject("project", &current, true); err != nil {
		t.Fatal(err)
	}
	newSession := store.TestSession("new", "project")
	if err := store.SaveSessionTo(store.DatabasePath(), &newSession); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = conn.Exec(`INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES
		('old','turn',1,'{"completed_at_ms":100,"raw_outcome":{"command_id":"turn","completed_ordinal":1,"completed_at_ms":100,"outcome":{"kind":"completed","stop_reason":"EndTurn"}}}'),
		('new','turn',1,'{"completed_at_ms":100,"raw_outcome":{"command_id":"turn","completed_ordinal":1,"completed_at_ms":100,"outcome":{"kind":"completed","stop_reason":"EndTurn"}}}')`)
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Bundles["project"] = current.Bundle
	for _, tc := range []struct{ path, want, excluded string }{{oldPath, "old", "new"}, {newPath, "new", "old"}} {
		matcher, err := historyProjectMatcher(context.Background(), tc.path, config)
		if err != nil {
			t.Fatal(err)
		}
		history, err := historyRetainedProjectMatcher(context.Background(), conn, matcher)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := history(tc.want, ""); !ok {
			t.Fatalf("history %s did not match %s", tc.path, tc.want)
		}
		if _, ok := history(tc.excluded, ""); ok {
			t.Fatalf("history %s matched %s", tc.path, tc.excluded)
		}
		report, err := store.LoadUsageRollup(context.Background(), core.UsageRollupQuery{Project: &tc.path, Top: 10}, store.UsagePricingContext{}, nil, matcher, nil)
		if err != nil {
			t.Fatal(err)
		}
		if report.SessionCount != 1 || len(report.Sessions) != 1 || report.Sessions[0].SessionID != tc.want {
			t.Fatalf("usage %s: %+v", tc.path, report.Sessions)
		}
	}
}

func TestUsageProjectMatcherCatalogedManagedCheckoutIsExact(t *testing.T) {
	repo := "/host/repo"
	clone := repo + "/.mj/clones/one"
	sibling := repo + "/.mj/clones/two"
	identity := core.RepositoryIdentityLocal{Root: repo}
	catalog := core.ProjectCatalogView{
		Locations: []core.ProjectLocation{
			{Directory: clone, CheckoutRoot: clone, RepositoryRoot: repo, Identity: identity},
			{Directory: sibling, CheckoutRoot: sibling, RepositoryRoot: repo, Identity: identity},
			{Directory: repo, CheckoutRoot: repo, RepositoryRoot: repo, Identity: identity},
		},
		Projects: []core.SavedProject{
			{BundleID: "one", Project: core.ProjectBundleSnapshot{Identities: map[string]core.RepositoryIdentity{"repo": identity}}},
			{BundleID: "two", Project: core.ProjectBundleSnapshot{Identities: map[string]core.RepositoryIdentity{"repo": identity}}},
		},
	}
	bundles := map[string]core.ProjectBundle{"alias": {Repositories: []core.ProjectRepository{{Local: &clone}}}}
	match := usageProjectMatcher(clone, catalog, bundles)
	for _, tc := range []struct {
		dir, bundle string
		want        bool
	}{
		{clone, "one", true}, {clone + "/", "alias", true}, {sibling, "two", false},
		{sibling, "alias", false}, {"", "one", false}, {"", "alias", false}, {repo, "one", false},
	} {
		if got := match("", tc.dir, tc.bundle); got != tc.want {
			t.Errorf("dir %q bundle %q: %v", tc.dir, tc.bundle, got)
		}
	}
	root := usageProjectMatcher(repo, catalog, bundles)
	if !root("", clone, "one") || !root("", sibling, "two") || !root("", "", "one") {
		t.Fatal("repository query lost catalog identity expansion")
	}

	conn, err := store.OpenConnection(filepath.Join(t.TempDir(), "clone-alias.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = conn.Exec(`CREATE TABLE session_contexts(session_id TEXT,bundle_id TEXT);
	CREATE TABLE project_session_aliases(session_id TEXT,bundle_id TEXT);
	CREATE TABLE project_catalog(bundle_id TEXT);
	CREATE TABLE project_aliases(bundle_id TEXT,canonical_id TEXT);
	INSERT INTO session_contexts VALUES ('s','two');
	INSERT INTO project_session_aliases VALUES ('s','alias')`)
	if err != nil {
		t.Fatal(err)
	}
	historyMatch, err := historyRetainedProjectMatcher(context.Background(), conn, match)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := historyMatch("s", sibling); ok {
		t.Fatal("alias matched sibling checkout")
	}
	if _, ok := historyMatch("s", ""); ok {
		t.Fatal("alias matched unknown checkout")
	}
	if _, ok := historyMatch("s", clone); !ok {
		t.Fatal("alias missed exact checkout")
	}
}
