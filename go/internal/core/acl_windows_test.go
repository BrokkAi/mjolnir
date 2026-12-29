//go:build windows

package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func aclTestUser(t *testing.T) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	return user.User.Sid.String()
}

func aclTestDescriptor(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	must(t, err)
	return sd.String()
}

// Set the owner too, since elevated processes may default to Administrators.
// An empty list here requests a NULL DACL.
func aclTestSet(t *testing.T, path, entries string) {
	t.Helper()
	user := aclTestUser(t)
	owner, err := windows.StringToSid(user)
	must(t, err)
	var acl *windows.ACL
	if entries != "" {
		sd, err := windows.SecurityDescriptorFromString("D:P" + entries)
		must(t, err)
		acl, _, err = sd.DACL()
		must(t, err)
	}
	must(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, acl, nil))
}

func aclTestShared(t *testing.T) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "shared")
	must(t, os.Mkdir(parent, 0o700))
	aclTestSet(t, parent, "(A;OICI;FA;;;WD)")
	before := aclTestDescriptor(t, parent)
	t.Cleanup(func() {
		if after := aclTestDescriptor(t, parent); after != before {
			t.Errorf("shared parent changed from %s to %s", before, after)
		}
		must(t, os.RemoveAll(parent))
	})
	return parent
}

func aclTestPrivate(t *testing.T, path string, directory bool) {
	t.Helper()
	user := aclTestUser(t)
	flags := ""
	if directory {
		flags = "OICI"
	}
	want, err := windows.SecurityDescriptorFromString("O:" + user + "D:P(A;" + flags + ";FA;;;" + user + ")")
	must(t, err)
	// Windows can retain the auto-inheritance bookkeeping flag after repair.
	got := strings.Replace(aclTestDescriptor(t, path), "D:PAI(", "D:P(", 1)
	if got != want.String() {
		t.Fatalf("%s has %s, want %s", path, got, want)
	}
}

func TestWindowsACLDirectories(t *testing.T) {
	parent := aclTestShared(t)
	leaf := filepath.Join(parent, "a", "b", "c")
	must(t, CreateOwnerOnlyDirectory(leaf))
	for dir := leaf; dir != parent; dir = filepath.Dir(dir) {
		aclTestPrivate(t, dir, true)
	}

	existing := filepath.Join(parent, "existing")
	must(t, os.Mkdir(existing, 0o700))
	if sd := aclTestDescriptor(t, existing); !strings.Contains(sd, "ID;FA;;;WD)") {
		t.Fatalf("expected inherited Everyone access, got %s", sd)
	}
	old := filepath.Join(existing, "previous")
	must(t, os.WriteFile(old, nil, 0o600))
	before := aclTestDescriptor(t, old)
	must(t, CreateOwnerOnlyDirectory(existing))
	aclTestPrivate(t, existing, true)
	if got := aclTestDescriptor(t, old); got != before {
		t.Fatalf("changed an existing descendant from %s to %s", before, got)
	}
	fresh := filepath.Join(existing, "fresh")
	must(t, os.WriteFile(fresh, nil, 0o600))
	if err := CheckOwnerOnlyPath(fresh, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsACLRepairWithModifyAccess(t *testing.T) {
	// Modify includes read, write, execute and delete. The owner can update
	// the DACL but this grant does not permit changing the owner.
	modify := "(A;;0x1301bf;;;" + aclTestUser(t) + ")"
	parent := aclTestShared(t)
	root := filepath.Join(parent, "root")
	must(t, os.Mkdir(root, 0o700))
	aclTestSet(t, root, modify)
	must(t, CreateOwnerOnlyDirectory(root))
	aclTestPrivate(t, root, true)

	db := filepath.Join(root, "state.db")
	must(t, os.WriteFile(db, []byte("existing"), 0o600))
	aclTestSet(t, db, modify)
	file, err := OpenOwnerOnlyFile(db)
	must(t, err)
	must(t, file.Close())
	aclTestPrivate(t, db, false)
	body, err := os.ReadFile(db)
	must(t, err)
	if string(body) != "existing" {
		t.Fatalf("database contents changed to %q", body)
	}
}

func TestWindowsACLSecretsAndCredentials(t *testing.T) {
	for _, name := range []string{"shared", "missing"} {
		t.Run(name, func(t *testing.T) {
			parent := aclTestShared(t)
			for _, filename := range []string{"secrets.toml", "credentials.json"} {
				dir := parent
				if name == "missing" {
					dir = filepath.Join(parent, filename+".home", "config")
				}
				path := filepath.Join(dir, filename)
				if filename == "secrets.toml" {
					must(t, SaveSecrets(path, map[string]string{"A": "1"}))
					must(t, SaveSecrets(path, map[string]string{"B": "2"}))
					values, err := LoadSecrets(path)
					must(t, err)
					if values["A"] != "1" || values["B"] != "2" {
						t.Fatalf("unexpected secrets %v", values)
					}
				} else {
					must(t, WriteCredentialFile(HarnessKindKimi, path, kimiCredentials(t, 1)))
				}
				aclTestPrivate(t, path, false)
				for ; dir != parent; dir = filepath.Dir(dir) {
					aclTestPrivate(t, dir, true)
				}
			}
		})
	}
}

func TestWindowsACLWriters(t *testing.T) {
	parent := aclTestShared(t)
	missing := filepath.Join(parent, "gone")
	body := []byte("state")
	if err := AtomicWriteExisting(filepath.Join(missing, "state"), body); err == nil {
		t.Fatal("expected an error for a missing parent")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing parent was created: %v", err)
	}

	launch := workerLaunchMustDecode(t, workerLaunchJSON())
	for name, write := range map[string]func(string) error{
		"atomic":      func(path string) error { return AtomicWrite(path, body) },
		"existing":    func(path string) error { return AtomicWriteExisting(path, body) },
		"launch.json": launch.Write,
		"daemon.sock": func(path string) error {
			listener, _, err := BindOwnedLocalListener(path)
			if err != nil {
				return err
			}
			return listener.Close()
		},
		"staged": func(path string) error {
			tmp, err := stageReplacement(path, body, LeftoverScratch)
			must(t, err)
			aclTestPrivate(t, tmp, false)
			renamed := filepath.Join(parent, "renamed.tmp")
			must(t, os.Rename(tmp, renamed))
			aclTestPrivate(t, renamed, false)
			return replaceFile(renamed, path)
		},
	} {
		path := filepath.Join(parent, name)
		must(t, os.WriteFile(path, []byte("old"), 0o600))
		must(t, write(path))
		aclTestPrivate(t, path, false)
		must(t, os.Remove(path))
	}
	entries, err := os.ReadDir(parent)
	must(t, err)
	if len(entries) != 0 {
		t.Fatalf("leftover files: %v", entries)
	}
}

func TestWindowsACLCheckOwnerOnlyFile(t *testing.T) {
	owner := "(A;;FA;;;" + aclTestUser(t) + ")"
	for name, entries := range map[string]string{
		"owner":          owner,
		"inherited":      "",
		"SYSTEM":         owner + "(A;;FA;;;SY)",
		"Administrators": owner + "(A;;FA;;;BA)",
		"null":           "",
	} {
		t.Run(name, func(t *testing.T) {
			parent := aclTestShared(t)
			path := filepath.Join(parent, "key")
			must(t, os.WriteFile(path, []byte("key"), 0o600))
			if name != "inherited" {
				aclTestSet(t, path, entries)
			} else {
				user, err := windows.StringToSid(aclTestUser(t))
				must(t, err)
				must(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
					windows.OWNER_SECURITY_INFORMATION, user, nil, nil, nil))
				if sd := aclTestDescriptor(t, path); !strings.Contains(sd, "ID;FA;;;WD)") {
					t.Fatalf("expected inherited Everyone access, got %s", sd)
				}
			}
			file, err := OpenForReading(path)
			must(t, err)
			defer func() { must(t, file.Close()) }()
			if name == "owner" {
				shared := filepath.Join(parent, "replacement")
				must(t, os.WriteFile(shared, []byte("public"), 0o600))
				must(t, replaceFile(shared, path))
				must(t, CheckOwnerOnlyFile(file))
			} else if err := CheckOwnerOnlyFile(file); err == nil {
				t.Fatalf("accepted %s", aclTestDescriptor(t, path))
			}
		})
	}
}

func TestWindowsACLDatabaseRecoveryFilesKeepTheirContents(t *testing.T) {
	parent := aclTestShared(t)
	path := filepath.Join(parent, "state.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		must(t, os.WriteFile(path+suffix, []byte("pending"), 0o600))
	}
	must(t, RestrictExistingDatabase(path))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		aclTestPrivate(t, path+suffix, false)
		data, err := os.ReadFile(path + suffix)
		must(t, err)
		if string(data) != "pending" {
			t.Fatalf("%s changed to %q", path+suffix, data)
		}
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("created a missing journal: %v", err)
	}
}
