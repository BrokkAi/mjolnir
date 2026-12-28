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
	for _, name := range []string{"shared-to-separate", "config-alias", "same-scope-alias", "parent-alias", "separate-to-separate"} {
		t.Run(name, func(t *testing.T) {
			w := newTransferWorld(t)
			prefs := "projects/preferences.json"
			prefsLink := prefs
			shared := name != "separate-to-separate"
			switch name {
			case "config-alias", "same-scope-alias", "parent-alias":
				w.aConfig = filepath.Join(filepath.Dir(w.aData), "config")
				requireNoError(t, os.Symlink("data", w.aConfig))
				if name == "same-scope-alias" {
					prefs = "preferences.json"
					requireNoError(t, os.Symlink(prefs, filepath.Join(w.aConfig, "local.json")))
				}
				prefsLink = "../data/" + prefs
				if name == "parent-alias" {
					requireNoError(t, os.Symlink(".", filepath.Join(filepath.Dir(w.aData), "alias")))
					prefsLink = "../alias/data/" + prefs
				}
			case "shared-to-separate":
				w.aConfig = w.aData
			}
			if shared {
				requireNoError(t, os.Symlink("mj.sqlite3", filepath.Join(w.aConfig, "store.db")))
			}
			transferWrite(t, filepath.Join(w.aConfig, prefs), []byte("{}"))
			requireNoError(t, os.Symlink(prefsLink, filepath.Join(w.aConfig, "go.json")))
			transferWrite(t, filepath.Join(w.aConfig, "other-keys/token"), []byte("credential"))
			dir := "keys-dir"
			target := "other-keys"
			config := core.DefaultConfig()
			if shared {
				dir = "projects/x/keys-dir"
				target = "../../other-keys"
				// The scan contains the directory link but no entries below it.
				requireNoError(t, os.Symlink(dir+"/token", filepath.Join(w.aConfig, "token-link")))
			} else {
				key := filepath.Join(w.aConfig, dir, "token")
				config.Github.SessionTokenPath = &key
			}
			requireNoError(t, os.Symlink(target, filepath.Join(w.aConfig, dir)))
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

			check := func(link, original, leaf, actual, shadow, want string) {
				t.Helper()
				target, err := os.Readlink(link)
				if err != nil {
					t.Errorf("readlink %s: %v", link, err)
				} else if original != "" && filepath.IsAbs(target) != shared {
					t.Errorf("symlink at %s = %q (%v), want absolute = %t", link, target, err, shared)
				}
				if original != "" && !shared && target != original {
					t.Errorf("link %s changed from %q to %q", link, original, target)
				}
				via, err := os.Stat(filepath.Join(link, leaf))
				file, fileErr := os.Lstat(actual)
				if err != nil || fileErr != nil || !file.Mode().IsRegular() || !os.SameFile(via, file) {
					t.Errorf("%s (%v) should resolve to %s (%v)", link, err, actual, fileErr)
				}
				if want != "" {
					if data, err := os.ReadFile(actual); err != nil || string(data) != want {
						t.Errorf("%s: got %q (%v), want %q", actual, data, err, want)
					}
				}
				if _, err := os.Lstat(shadow); !os.IsNotExist(err) {
					t.Errorf("expected no copy at %s, got %v", shadow, err)
				}
			}
			root, other := w.bConfig, w.bData
			if shared {
				root, other = other, root
				check(filepath.Join(w.bConfig, "store.db"), "mj.sqlite3", "", core.DataLayoutAt(w.bData).Database(), filepath.Join(w.bConfig, "mj.sqlite3"), "")
				alias, err := os.Readlink(filepath.Join(w.bConfig, "token-link"))
				if err != nil || alias != filepath.Join(w.bData, dir, "token") {
					t.Errorf("link through directory alias = %q (%v)", alias, err)
				}
			}
			if name == "same-scope-alias" {
				actual, shadow := filepath.Join(w.bConfig, prefs), filepath.Join(w.bData, prefs)
				check(filepath.Join(w.bConfig, "go.json"), "", "", actual, shadow, "{}")
				local := filepath.Join(w.bConfig, "local.json")
				check(local, "", "", actual, shadow, "{}")
				if got, err := os.Readlink(local); err != nil || got != prefs {
					t.Errorf("local link = %q (%v), want %q", got, err, prefs)
				}
			} else {
				check(filepath.Join(w.bConfig, "go.json"), prefsLink, "", filepath.Join(root, prefs), filepath.Join(other, prefs), "{}")
			}
			check(filepath.Join(root, dir), target, "token", filepath.Join(w.bConfig, "other-keys/token"), filepath.Join(w.bData, "other-keys/token"), "credential")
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

func TestMigrationLegacyProfileAlias(t *testing.T) {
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
}
