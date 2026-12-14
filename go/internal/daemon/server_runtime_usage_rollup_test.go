package daemon

import (
	"path/filepath"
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
