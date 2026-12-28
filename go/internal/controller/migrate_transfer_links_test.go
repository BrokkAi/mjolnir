//go:build unix

package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMigrationLayoutLinks(t *testing.T) {
	for _, name := range []string{"shared-to-separate", "separate-to-separate"} {
		t.Run(name, func(t *testing.T) {
			w := newTransferWorld(t)
			shared := name == "shared-to-separate"
			if shared {
				w.aConfig = w.aData
			}
			const prefs = "projects/preferences.json"
			transferWrite(t, filepath.Join(w.aConfig, prefs), []byte("{}"))
			requireNoError(t, os.Symlink(prefs, filepath.Join(w.aConfig, "go.json")))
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
				if err != nil || filepath.IsAbs(target) != shared {
					t.Errorf("symlink at %s = %q (%v), want absolute = %t", link, target, err, shared)
				}
				if !shared && target != original {
					t.Errorf("link %s changed from %q to %q", link, original, target)
				}
				via, err := os.Stat(filepath.Join(link, leaf))
				file, fileErr := os.Lstat(actual)
				if err != nil || fileErr != nil || !file.Mode().IsRegular() || !os.SameFile(via, file) {
					t.Errorf("%s (%v) should resolve to %s (%v)", link, err, actual, fileErr)
				}
				if data, err := os.ReadFile(actual); err != nil || string(data) != want {
					t.Errorf("%s: got %q (%v), want %q", actual, data, err, want)
				}
				if _, err := os.Lstat(shadow); !os.IsNotExist(err) {
					t.Errorf("expected no copy at %s, got %v", shadow, err)
				}
			}
			root, other := w.bConfig, w.bData
			if shared {
				root, other = other, root
				alias, err := os.Readlink(filepath.Join(w.bConfig, "token-link"))
				if err != nil || alias != filepath.Join(w.bData, dir, "token") {
					t.Errorf("link through directory alias = %q (%v)", alias, err)
				}
			}
			check(filepath.Join(w.bConfig, "go.json"), prefs, "", filepath.Join(root, prefs), filepath.Join(other, prefs), "{}")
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
