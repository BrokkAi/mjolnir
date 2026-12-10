package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

var templateDir string
var currentTemplateOnce, legacyTemplateOnce sync.Once
var currentTemplateErr, legacyTemplateErr error

func TestMain(m *testing.M) {
	var err error
	templateDir, err = os.MkdirTemp("", "mj-store-templates-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(templateDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

// makeStoreTemplate creates a standalone snapshot, with no live WAL shared by copies.
func makeStoreTemplate(name string, legacy bool) error {
	source := filepath.Join(templateDir, name+"-source")
	dest := filepath.Join(templateDir, name)
	var c *Connection
	var err error
	if legacy {
		c, err = OpenConnection(source)
	} else {
		c, err = openWriter(source)
	}
	if err != nil {
		return err
	}
	if legacy {
		err = createLegacyBaselineSchema(c)
	}
	if err == nil {
		_, err = c.Exec("VACUUM INTO ?", dest)
	}
	closeErr := c.Close()
	if err == nil {
		err = closeErr
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if removeErr := os.Remove(source + suffix); removeErr != nil && !os.IsNotExist(removeErr) && err == nil {
			err = removeErr
		}
	}
	return err
}

func copyStoreTemplate(t testing.TB, dest string, legacy bool) string {
	t.Helper()
	name := "current"
	if legacy {
		name = "legacy"
		legacyTemplateOnce.Do(func() { legacyTemplateErr = makeStoreTemplate(name, true) })
		if legacyTemplateErr != nil {
			t.Fatal(legacyTemplateErr)
		}
	} else {
		currentTemplateOnce.Do(func() { currentTemplateErr = makeStoreTemplate(name, false) })
		if currentTemplateErr != nil {
			t.Fatal(currentTemplateErr)
		}
	}
	data, err := os.ReadFile(filepath.Join(templateDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(dest, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { discardIdleReaders(dest) })
	return dest
}

func dtSeededDatabase(t testing.TB, name string) string {
	t.Helper()
	return copyStoreTemplate(t, dtDatabase(t, name), false)
}
