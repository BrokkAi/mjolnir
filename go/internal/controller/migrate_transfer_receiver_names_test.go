package controller

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedDestinationNameConflictsBeforePublication(t *testing.T) {
	for _, tc := range []struct{ title, data, config, wiki string }{
		{"generated config", "config.toml", "", ""},
		{"main database", "", "mj.sqlite3", ""},
		{"duplicate", "Notes", "Notes", ""},
		{"generated outputs", "", "", "config.toml"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			root := t.TempDir()
			s := newStage(root)
			if err := s.create(); err != nil {
				t.Fatal(err)
			}
			for scope, name := range map[TransferScope]string{TransferScopeData: tc.data, TransferScopeConfig: tc.config} {
				if name != "" {
					if err := os.WriteFile(filepath.Join(s.raw(scope), name), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			cfg := ReceiverConfig{DataDir: root, ConfigDir: root, HomeDir: root, SessionwikiDb: filepath.Join(root, tc.wiki)}
			req := CommitPublication{MigrateSessionwiki: tc.wiki != ""}
			req.RewriteSpec.NewDataRoot, req.RewriteSpec.NewConfigRoot, req.RewriteSpec.NewHome = root, root, root
			req.ConfigRewriteSpec.NewConfigRoot, req.ConfigRewriteSpec.NewHome = root, root
			_, err := publish(&cfg, &s, &req)
			if err == nil || !strings.Contains(err.Error(), "migration entries conflict") {
				t.Errorf("expected name conflict, got %v", err)
			}
			for _, path := range []string{s.publication(), filepath.Join(root, "config.toml"), filepath.Join(root, "mj.sqlite3"), filepath.Join(root, "Notes")} {
				if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("expected %s absent, got %v", path, err)
				}
			}
		})
	}
}

func TestSharedDestinationNameCaseInsensitive(t *testing.T) {
	claim := func(dir, name string) error { return claimDestinationName(dir, strings.ToLower(name)) }
	for _, tc := range []struct{ data, config string }{
		{"Notes", "notes"},
		{"CONFIG.TOML", "other"},
	} {
		t.Run(tc.data, func(t *testing.T) {
			root := t.TempDir()
			err := checkSharedDestinationNameCollisions(root, []string{"config.toml"}, []string{tc.data}, []string{tc.config}, claim)
			if err == nil || !strings.Contains(err.Error(), "migration entries conflict") {
				t.Fatalf("expected name conflict, got %v", err)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("expected empty staging directory, got %v, %v", entries, err)
			}
		})
	}
}
