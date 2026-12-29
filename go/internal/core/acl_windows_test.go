//go:build windows

package core

import (
	"errors"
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
	temp, err := CreateOwnerOnlyTempDir(parent, "private-")
	must(t, err)
	aclTestPrivate(t, temp, true)

	existing := filepath.Join(parent, "existing")
	must(t, os.Mkdir(existing, 0o700))
	before := aclTestDescriptor(t, existing)
	if !strings.Contains(before, "ID;FA;;;WD)") {
		t.Fatalf("expected inherited Everyone access, got %s", before)
	}
	junction := filepath.Join(parent, "junction")
	must(t, InstallDirectoryLink(existing, junction))
	// Read the junction itself independently of its target.
	junctionACL := func() string {
		t.Helper()
		file, err := OpenWindowsFile(junction, windows.READ_CONTROL, windows.OPEN_EXISTING,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
		must(t, err)
		defer func() { must(t, file.Close()) }()
		sd, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, ownerAndDACL)
		must(t, err)
		return sd.String()
	}
	linkBefore := junctionACL()
	for _, dir := range []string{existing, junction} {
		must(t, CreateOwnerOnlyDirectory(dir))
		leaf := filepath.Join(dir, filepath.Base(dir), "b", "c")
		must(t, CreateOwnerOnlyDirectory(leaf))
		for path := leaf; path != dir; path = filepath.Dir(path) {
			aclTestPrivate(t, path, true)
		}
		if got := aclTestDescriptor(t, existing); got != before {
			t.Fatalf("via %s changed existing directory from %s to %s", dir, before, got)
		}
		if got := junctionACL(); got != linkBefore {
			t.Fatalf("changed junction from %s to %s", linkBefore, got)
		}
	}
}

func TestWindowsACLRepairWithModifyAccess(t *testing.T) {
	// Modify includes read, write, execute and delete. The owner can update
	// the DACL but this grant does not permit changing the owner.
	modify := "(A;;0x1301bf;;;" + aclTestUser(t) + ")"
	db := filepath.Join(aclTestShared(t), "state.db")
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

// These tests replace a package variable, so they are not parallel.
func aclTestVolume(t *testing.T, query func(*os.File) (uint32, error)) {
	original := volumeFlagsByHandle
	volumeFlagsByHandle = query
	t.Cleanup(func() { volumeFlagsByHandle = original })
}

func aclTestWider(t *testing.T, parent string) string {
	t.Helper()
	path := filepath.Join(parent, "wider")
	must(t, os.WriteFile(path, []byte("existing"), 0o600))
	if sd := aclTestDescriptor(t, path); !strings.Contains(sd, "ID;FA;;;WD)") {
		t.Fatalf("expected inherited Everyone access, got %s", sd)
	}
	return path
}

func TestWindowsACLVolumeAllowsPrivateCreationAndRepair(t *testing.T) {
	for name, result := range map[string]error{"persistent": nil, "not supported": windows.ERROR_NOT_SUPPORTED} {
		t.Run(name, func(t *testing.T) {
			aclTestVolume(t, func(*os.File) (uint32, error) {
				if result != nil {
					return 0, result
				}
				return windows.FILE_PERSISTENT_ACLS, nil
			})
			parent := aclTestShared(t)
			dir := filepath.Join(parent, "dir")
			must(t, CreateOwnerOnlyDirectory(dir))
			aclTestPrivate(t, dir, true)
			created, err := CreateOwnerOnlyFile(filepath.Join(parent, "created"))
			must(t, err)
			must(t, created.Close())
			aclTestPrivate(t, created.Name(), false)
			wider := aclTestWider(t, parent)
			for range 2 { // Repair the file, then reopen the exact match.
				file, err := OpenOwnerOnlyFile(wider)
				must(t, err)
				must(t, file.Close())
				aclTestPrivate(t, wider, false)
			}
		})
	}
}

// A successful query reporting no persistent ACLs is authoritative, even for a
// private descriptor on NTFS.
func TestWindowsACLVolumeWithoutPersistentACLsRejected(t *testing.T) {
	aclTestVolume(t, func(*os.File) (uint32, error) { return 0, nil })
	parent := aclTestShared(t)
	dir, created := filepath.Join(parent, "dir"), filepath.Join(parent, "created")
	_, fileErr := CreateOwnerOnlyFile(created)
	wider := aclTestWider(t, parent)
	before := aclTestDescriptor(t, wider)
	_, openErr := OpenOwnerOnlyFile(wider)
	for _, err := range []error{CreateOwnerOnlyDirectory(dir), fileErr, openErr} {
		if err == nil || !strings.Contains(err.Error(), "persistent access control lists") {
			t.Fatalf("unexpected error %v", err)
		}
	}
	for _, path := range []string{dir, created} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s was left behind: %v", path, err)
		}
	}
	if got := aclTestDescriptor(t, wider); got != before {
		t.Fatalf("repaired %s from %s to %s", wider, before, got)
	}
}

// If the query fails and the server ignored the creation descriptor, creation
// must fail closed and report both causes.
func TestWindowsACLVolumeQueryFailureWithWiderACLFailsClosed(t *testing.T) {
	queryFailed := errors.New("volume query failed")
	aclTestVolume(t, func(file *os.File) (uint32, error) {
		aclTestSet(t, file.Name(), "(A;;FA;;;WD)")
		return 0, queryFailed
	})
	path := filepath.Join(aclTestShared(t), "created")
	_, err := CreateOwnerOnlyFile(path)
	if !errors.Is(err, queryFailed) || !strings.Contains(err.Error(), "another SID") {
		t.Fatalf("unexpected error %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s was left behind: %v", path, err)
	}
}

func TestWindowsACLVolumeDirectoryInheritance(t *testing.T) {
	user := aclTestUser(t)
	grant := "(A;OICI;FA;;;" + user + ")"
	security, err := ownerSecurity(true)
	must(t, err)
	for _, control := range []string{"D:P", "D:PAI"} {
		sd, err := windows.SecurityDescriptorFromString("O:" + user + control + grant)
		must(t, err)
		if !securityDescriptorMatches(sd, security.SecurityDescriptor) {
			t.Fatalf("rejected private descriptor %s", sd)
		}
	}
	for name, entries := range map[string]string{
		"everyone":     "(A;;FA;;;WD)",
		"children":     grant + "(A;OICIIO;FA;;;WD)",
		"no inherit":   "(A;;FA;;;" + user + ")",
		"no propagate": "(A;OICINP;FA;;;" + user + ")",
	} {
		t.Run(name, func(t *testing.T) {
			aclTestVolume(t, func(file *os.File) (uint32, error) {
				aclTestSet(t, file.Name(), entries)
				return 0, windows.ERROR_NOT_SUPPORTED
			})
			path := filepath.Join(aclTestShared(t), "dir")
			err := CreateOwnerOnlyDirectory(path)
			if !errors.Is(err, windows.ERROR_NOT_SUPPORTED) || !errors.Is(err, errPrivateDirectoryACL) {
				t.Fatalf("expected volume and directory ACL errors, got %v", err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("%s was left behind: %v", path, err)
			}
		})
	}
}

// Exercise the read-back after a successful SetSecurityInfo. Request a
// deliberately shared DACL to model a share that kept an extra grant.
func TestWindowsACLVolumeRejectsSharedRepair(t *testing.T) {
	aclTestVolume(t, func(*os.File) (uint32, error) { return 0, windows.ERROR_NOT_SUPPORTED })
	path := filepath.Join(aclTestShared(t), "existing")
	file, err := OpenOwnerOnlyFile(path)
	must(t, err)
	defer func() { must(t, file.Close()) }()
	sd, err := windows.SecurityDescriptorFromString("O:" + aclTestUser(t) + "D:P(A;;FA;;;WD)")
	must(t, err)
	err = secureExisting(file, &windows.SecurityAttributes{SecurityDescriptor: sd})
	if !errors.Is(err, windows.ERROR_NOT_SUPPORTED) || !strings.Contains(err.Error(), "another SID") {
		t.Fatalf("accepted shared repair or lost the cause: %v", err)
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

// An ordinary replacement of a private file must restore inherited sharing.
// Publishing private state over the same path must remove it again.
func TestWindowsACLAtomicReplacement(t *testing.T) {
	parent := aclTestShared(t)
	dir, err := ConfinedDirOpenRoot(parent)
	must(t, err)
	defer func() { must(t, dir.Close()) }()
	confined := func(write func(string, []byte, Publish) PublishError) func(string, []byte) error {
		return func(path string, body []byte) error {
			return write(filepath.Base(path), body, PublishReplace)
		}
	}
	for _, tc := range []struct {
		name              string
		private, ordinary func(string, []byte) error
	}{
		{"atomic", AtomicWriteExisting, AtomicWriteOrdinaryExisting},
		{"confined", confined(dir.WriteAtomically), confined(dir.WriteOrdinaryAtomically)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(parent, tc.name)
			must(t, tc.private(path, []byte("old")))
			aclTestPrivate(t, path, false)
			must(t, tc.ordinary(path, []byte("metadata")))
			if sd := aclTestDescriptor(t, path); !strings.Contains(sd, "ID;FA;;;WD)") {
				t.Fatalf("expected inherited Everyone access, got %s", sd)
			}
			body, err := os.ReadFile(path)
			must(t, err)
			if string(body) != "metadata" {
				t.Fatalf("unexpected metadata %q", body)
			}
			must(t, tc.private(path, []byte("private")))
			aclTestPrivate(t, path, false)
		})
	}
}

func TestWindowsACLDatabaseRecoveryFilesKeepTheirContents(t *testing.T) {
	parent := aclTestShared(t)
	fresh := filepath.Join(parent, "fresh.db")
	must(t, PreparePrivateDatabase(fresh))
	aclTestPrivate(t, fresh, false)
	path := filepath.Join(parent, "state.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		must(t, os.WriteFile(path+suffix, []byte("pending"), 0o600))
	}
	must(t, PreparePrivateDatabase(path))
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

func shareSecretForTest(t *testing.T, path string) {
	t.Helper()
	aclTestSet(t, path, "(A;;FA;;;"+aclTestUser(t)+")(A;;FR;;;BU)")
}
