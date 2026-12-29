//go:build windows

package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// An ordinary session file inherits its folder's sharing. Private state
// written afterwards in the same folder stays owner-only.
func TestWindowsSessionFileInheritsSharingAndPrivateWriteStaysPrivate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(root, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	inheritsEveryone := func(path string) {
		t.Helper()
		got, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got.String(), "ID;FA;;;WD)") {
			t.Fatalf("%s does not inherit Everyone access: %s", path, got)
		}
	}
	write := func(body string, overwrite bool) error {
		_, err := WriteSessionFileFromReader(root, "data.bin", strings.NewReader(body), nil, overwrite)
		return err
	}
	path := filepath.Join(root, "data.bin")

	if err := write("first", false); err != nil {
		t.Fatal(err)
	}
	inheritsEveryone(path)
	if err := write("second", false); err == nil {
		t.Fatal("a second create replaced the file")
	}
	if got := archiveReadFile(t, path); string(got) != "first" {
		t.Fatalf("refused create left %q", got)
	}
	if err := write("second", true); err != nil {
		t.Fatal(err)
	}
	inheritsEveryone(path)
	if got := archiveReadFile(t, path); string(got) != "second" {
		t.Fatalf("overwrite left %q", got)
	}

	dir, err := core.ConfinedDirOpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := dir.WriteAtomically("state", []byte("secret"), core.PublishCreateNew); err != nil {
		t.Fatal(err)
	}
	if err := core.CheckOwnerOnlyPath(filepath.Join(root, "state"), 0o600); err != nil {
		t.Fatalf("private write is shared: %v", err)
	}
}
