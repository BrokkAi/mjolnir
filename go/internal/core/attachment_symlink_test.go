// Port of the symlink tests in mj-core/src/attachment.rs. They run wherever
// the account may create symbolic links.

package core

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFileAttachmentMaterializationRejectsSymlinksAtEachLevel(t *testing.T) {
	store := AttachmentStoreWorker(t.TempDir())
	outside := t.TempDir()
	reference, err := NewFileAttachmentRef([]byte("abc"), "input.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InstallFile(&reference, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.Root(), "files")
	for _, component := range []string{reference.Sha256[:16], reference.Filename} {
		if err := InstallDirectoryLink(outside, path); err != nil {
			t.Fatal(err)
		}
		if _, err := store.MaterializeFile(&reference); err == nil {
			t.Fatalf("materialized through a symlink at %s", path)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o777); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(path, component)
	}
	externalFile := filepath.Join(outside, "external")
	if err := os.WriteFile(externalFile, []byte("abc"), 0o666); err != nil {
		t.Fatal(err)
	}
	refusable, err := InstallFileLink(externalFile, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MaterializeFile(&reference); refusable && err == nil {
		t.Fatal("materialized over a symlinked file")
	}
	if external, err := os.ReadFile(externalFile); err != nil || !bytes.Equal(external, []byte("abc")) {
		t.Fatalf("the external file changed: %q, %v", external, err)
	}
}
