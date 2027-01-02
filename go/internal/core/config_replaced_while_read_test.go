package core

import (
	"path/filepath"
	"sync"
	"testing"
)

// Hard-won: 97b72f678d: a reader that does not take the config lock met a save
// on Windows and failed with "being used by another process".
func TestConfigurationFilesAreReadAndReplacedAtTheSameTime(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	secrets := SecretsPathBeside(path)
	config := DefaultConfig()
	save := func() error {
		if err := config.SaveTo(path); err != nil {
			return err
		}
		return AtomicWrite(secrets, []byte("KEY = \"value\"\n"))
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := ConfigLoadFrom(path); err != nil {
					t.Errorf("read the config while it is replaced: %v", err)
					return
				}
				if _, err := DaemonConfigLoadPlacement(path); err != nil {
					t.Errorf("read the placement while it is replaced: %v", err)
					return
				}
				if _, err := LoadSecrets(secrets); err != nil {
					t.Errorf("read the secrets while they are replaced: %v", err)
					return
				}
			}
		})
	}
	for attempt := range 200 {
		if err := save(); err != nil {
			t.Errorf("save %d while the files are read: %v", attempt, err)
			break
		}
	}
	close(stop)
	readers.Wait()
}
