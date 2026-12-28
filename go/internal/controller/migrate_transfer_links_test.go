//go:build unix

package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMigrationLayoutLinks(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		combined     bool
	}{
		{"shared-to-separate", "shared", false},
		{"shared-to-combined", "shared", true},
		{"config-alias", "alias", false},
		{"alias-to-combined", "alias", true},
		{"separate-to-separate", "separate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTransferWorld(t)
			shared := tc.source != "separate"
			switch tc.source {
			case "shared":
				w.aConfig = w.aData
			case "alias":
				parent := filepath.Dir(w.aData)
				w.aConfig = filepath.Join(parent, "config")
				requireNoError(t, os.Symlink("data", w.aConfig))
				requireNoError(t, os.Symlink(".", filepath.Join(parent, "alias")))
			}
			if tc.combined {
				w.bData = filepath.Join(w.root, "b/combined")
				w.bConfig = w.bData
			}
			link := func(name, target string) {
				t.Helper()
				requireNoError(t, os.Symlink(target, filepath.Join(w.aConfig, name)))
			}
			dangling := map[string]string{
				"missing-detour": "missing/../projects/preferences.json",
				"file-detour":    "b/../projects/preferences.json",
			}
			transferWrite(t, filepath.Join(w.aConfig, "projects/preferences.json"), []byte("{}"))
			if shared {
				transferWrite(t, filepath.Join(w.aConfig, "preferences.json"), []byte("{}"))
				transferWrite(t, filepath.Join(w.aConfig, "b"), []byte("nested"))
				requireNoError(t, os.MkdirAll(filepath.Join(w.aConfig, "sub"), 0o755))
				link("sub/a", "../b")
				link("go.json", "../data/preferences.json")
				link("local.json", "preferences.json")
				link("detour", "projects/../preferences.json")
				link("project", "projects/preferences.json")
				link("root-link", ".")
				link("preferences-link", "root-link/projects/preferences.json")
				link("root-up", "../data")
				link("sub/data-root", "../../data")
				for name, target := range dangling {
					link(name, target)
				}
				link("store.db", "mj.sqlite3")
				if tc.source == "alias" {
					link("via-data", "../data/projects/preferences.json")
					link("via-parent", "../alias/data/projects/preferences.json")
					link("external-root", "../config")
				}
			} else {
				link("go.json", "projects/preferences.json")
			}
			transferWrite(t, filepath.Join(w.aConfig, "other-keys/token"), []byte("credential"))
			dir := "keys-dir"
			target := "other-keys"
			config := core.DefaultConfig()
			if shared {
				dir = "projects/x/keys-dir"
				target = "../../other-keys"
				// The scan contains the directory link but no entries below it.
				link("token-link", dir+"/token")
			} else {
				key := filepath.Join(w.aConfig, dir, "token")
				config.Github.SessionTokenPath = &key
			}
			link(dir, target)
			requireNoError(t, config.SaveTo(filepath.Join(w.aConfig, "config.toml")))

			pipe := newTransferPipe()
			receiver := spawnTransferReceiver(w.receiver(nil), pipe.receiver)
			defer func() {
				requireNoError(t, pipe.sender.Close())
				requireNoError(t, <-receiver)
			}()
			sender := NewSender(w.plan(t), pipe.sender, pipe.writer())
			ctx := context.Background()
			dest, err := sender.Hello(ctx)
			requireNoError(t, err)
			db, err := store.OpenConnection(core.DataLayoutAt(w.aData).Database())
			requireNoError(t, err)
			pre, err := InspectPreflight(db, &config, w.aData, w.aConfig, w.aHome, dest.HomeDir, dest, "192.0.2.1", false, func(string) (bool, error) { return false, nil })
			transferDropDatabase(t, db)
			requireNoError(t, err)
			sender.plan.RequiredFiles = pre.RequiredFiles
			phase, err := sender.Phase1WithHello(ctx, dest)
			requireNoError(t, err)
			_, err = sender.Phase2(ctx, phase, newTransferHooks(t, w, w.fence("t1")))
			requireNoError(t, err)

			check := func(link, original, leaf, actual, shadow, want string, split bool) {
				t.Helper()
				target, err := os.Readlink(link)
				if err != nil || filepath.IsAbs(target) != split || (!split && original != "" && target != original) {
					t.Errorf("link %s = %q (%v), want absolute=%t, original=%q", link, target, err, split, original)
				}
				via, err := os.Stat(filepath.Join(link, leaf))
				file, fileErr := os.Lstat(actual)
				if err != nil || fileErr != nil || !file.Mode().IsRegular() || !os.SameFile(via, file) {
					t.Errorf("%s (%v) should resolve to %s (%v)", link, err, actual, fileErr)
				}
				if want != "" {
					if data, err := os.ReadFile(filepath.Join(link, leaf)); err != nil || string(data) != want {
						t.Errorf("read through %s: got %q (%v), want %q", link, data, err, want)
					}
				}
				if _, err := os.Lstat(shadow); shadow != actual && !os.IsNotExist(err) {
					t.Errorf("expected no copy at %s, got %v", shadow, err)
				}
			}
			root, other := w.bConfig, w.bData
			split := shared && !tc.combined
			if shared {
				root, other = other, root
				local := func(name, original, file, want string) {
					t.Helper()
					check(filepath.Join(w.bConfig, name), original, "", filepath.Join(w.bConfig, file), filepath.Join(w.bData, file), want, false)
				}
				local("go.json", "", "preferences.json", "{}")
				local("local.json", "preferences.json", "preferences.json", "{}")
				local("detour", "", "preferences.json", "{}")
				local("sub/a", "../b", "b", "nested")
				checkRoot := func(name, expected string) {
					t.Helper()
					check(filepath.Join(w.bConfig, name), expected, "preferences.json", filepath.Join(w.bConfig, "preferences.json"), filepath.Join(w.bData, "preferences.json"), "{}", false)
				}
				checkRoot("root-link", ".")
				checkRoot("root-up", ".")
				checkRoot("sub/data-root", "..")
				if tc.source == "alias" {
					checkRoot("external-root", ".")
				}
				for name, target := range dangling {
					path := filepath.Join(w.bConfig, name)
					if got, err := os.Readlink(path); err != nil || got != target {
						t.Errorf("link %s = %q (%v), want %q", path, got, err, target)
					}
					if _, err := os.Stat(path); err == nil {
						t.Errorf("dangling link %s unexpectedly resolves", path)
					}
				}
				check(filepath.Join(w.bConfig, "store.db"), "mj.sqlite3", "", core.DataLayoutAt(w.bData).Database(), filepath.Join(w.bConfig, "mj.sqlite3"), "", split)
				check(filepath.Join(w.bConfig, "token-link"), dir+"/token", "", filepath.Join(w.bConfig, "other-keys/token"), filepath.Join(w.bData, "other-keys/token"), "credential", split)
				if split {
					alias, err := os.Readlink(filepath.Join(w.bConfig, "token-link"))
					if err != nil || alias != filepath.Join(w.bData, dir, "token") {
						t.Errorf("link through directory alias = %q (%v)", alias, err)
					}
				}
			}
			project := func(name, original string) {
				t.Helper()
				const prefs = "projects/preferences.json"
				check(filepath.Join(w.bConfig, name), original, "", filepath.Join(root, prefs), filepath.Join(other, prefs), "{}", split)
			}
			if shared {
				project("project", "projects/preferences.json")
				project("preferences-link", "")
			} else {
				project("go.json", "projects/preferences.json")
			}
			if tc.source == "alias" {
				project("via-data", "")
				project("via-parent", "")
			}
			check(filepath.Join(root, dir), target, "token", filepath.Join(w.bConfig, "other-keys/token"), filepath.Join(w.bData, "other-keys/token"), "credential", split)
			if !shared {
				got, err := core.ConfigLoadFrom(filepath.Join(w.bConfig, "config.toml"))
				requireNoError(t, err)
				if path := got.Github.SessionTokenPath; path == nil || *path != filepath.Join(w.bConfig, dir, "token") {
					t.Error("credential path should use the migrated directory link")
				}
			}
		})
	}
}

func TestMigrationLegacyConfigAliases(t *testing.T) {
	w := newTransferWorld(t)
	w.aConfig = filepath.Join(w.aHome, "config-alias")
	requireNoError(t, os.Symlink(w.aData, w.aConfig))
	home := core.HarnessKindCodex.ManagedProfileHomeIn(w.aData, "login")
	transferWrite(t, filepath.Join(home, "auth.json"), []byte("{}"))
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"login": core.NewHarnessProfile(core.HarnessKindCodex, home)}
	requireNoError(t, config.SaveTo(filepath.Join(w.aConfig, "config.toml")))
	db, err := store.OpenConnection(core.DataLayoutAt(w.aData).Database())
	requireNoError(t, err)
	defer transferDropDatabase(t, db)
	inspect := func(dest HelloAck) error {
		_, err := InspectPreflight(db, &config, w.aData, w.aConfig, w.aHome, dest.HomeDir, dest, "192.0.2.1", false, func(string) (bool, error) { return false, nil })
		return err
	}
	ack := HelloAck{DataDir: w.bData, ConfigDir: w.bConfig, HomeDir: w.bHome, SharedRoots: false, DestinationStatus: DestinationStatusEmpty{}, SessionwikiStatus: SessionWikiStatusAbsent}
	var legacy, current HelloAck
	transferWithoutMember(t, ack, &legacy, "shared_roots")
	transferWithoutMember(t, ack, &current)
	if err := inspect(legacy); err == nil || !strings.Contains(err.Error(), home) || !strings.Contains(err.Error(), "update") {
		t.Errorf("expected refusal naming %s and advising destination update, got %v", home, err)
	}
	requireNoError(t, inspect(current))

	config = core.DefaultConfig()
	id, err := core.NewMachineID("ssh")
	requireNoError(t, err)
	hosts := filepath.Join(w.aData, "ec2/known_hosts")
	config.Machines[id] = core.MachineSsh{SSH: core.SshConnection{Host: "remote", ExtraArgs: []string{"-o", "UserKnownHostsFile=" + hosts}}}
	requireErrorContains(t, inspect(legacy), hosts)
	requireNoError(t, inspect(current))
}
