package daemon

import (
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
	metadata, err := loadUsageWikiMeta(db, root)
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
	INSERT INTO session_contexts VALUES ('a','one'),('b','two'),('c','one');
	INSERT INTO project_session_aliases VALUES ('a','alias-a'),('b','alias-b'),('c','alias-c')`)
	if err != nil {
		t.Fatal(err)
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
			match, err := historyRetainedProjectMatcher(conn, func(_, dir, bundle string) bool {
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
