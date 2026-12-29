package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func processUserSID() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return "", errors.New("cannot identify the process user SID")
	}
	return sid, nil
}

// Set the owner explicitly (an elevated token can default to Administrators).
// P blocks parent grants. OI and CI pass full access to ordinary files and
// subdirectories created by SQLite, log writers and harnesses.
func ownerSecurity(directory bool) (*windows.SecurityAttributes, error) {
	sid, err := processUserSID()
	if err != nil {
		return nil, err
	}
	inherit := ""
	if directory {
		inherit = "OICI"
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;" + inherit + ";FA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

// CreateOwnerOnlyFile creates a new private file for writing. Apply the DACL
// at CREATE_NEW, before another account can open the temporary file.
func CreateOwnerOnlyFile(path string) (*os.File, error) {
	security, err := ownerSecurity(false)
	if err != nil {
		return nil, err
	}
	file, err := openWindowsFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, security)
	if err != nil {
		return nil, err
	}
	if err := requirePersistentACLs(file); err != nil {
		return nil, errors.Join(err, file.Close(), os.Remove(path))
	}
	return file, nil
}

// Keep descriptor read and DACL write access together, including on a
// replacement handle that must also change the owner.
const privateFileACLAccess uint32 = windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.WRITE_DAC

// OpenOwnerOnlyFile opens or creates a private file without truncating it.
// OPEN_ALWAYS ignores the security descriptor for an existing file.
func OpenOwnerOnlyFile(path string) (*os.File, error) {
	security, err := ownerSecurity(false)
	if err != nil {
		return nil, err
	}
	file, err := openWindowsFile(path, windows.GENERIC_WRITE|privateFileACLAccess,
		windows.OPEN_ALWAYS, windows.FILE_FLAG_OPEN_REPARSE_POINT, security)
	if err != nil {
		return nil, err
	}
	if err := secureExisting(file, security, false); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("restrict %s: %w", path, err)
	}
	return file, nil
}

// CreateOwnerOnlyTempDir creates a new private directory without ever
// exposing an inherited DACL, including in the system temporary directory.
func CreateOwnerOnlyTempDir(parent, prefix string) (string, error) {
	if parent == "" {
		parent = os.TempDir()
	}
	path := filepath.Join(parent, prefix+rand.Text())
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return "", err
	}
	security, err := ownerSecurity(true)
	if err != nil {
		return "", err
	}
	if err := createPrivateDirectory(extended, security); err != nil {
		return "", &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return path, nil
}

func createPrivateDirectory(path string, security *windows.SecurityAttributes) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(name, security); err != nil {
		return err
	}
	file, err := OpenWindowsFile(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err == nil {
		err = errors.Join(requirePersistentACLs(file), file.Close())
	}
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// Win32 can silently ignore a creation descriptor, e.g. on FAT.
func requirePersistentACLs(file *os.File) error {
	defer runtime.KeepAlive(file)
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(file.Fd()), nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return fmt.Errorf("check filesystem permissions for %s: %w", file.Name(), err)
	}
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return fmt.Errorf("%s requires a filesystem with persistent access control lists", file.Name())
	}
	return nil
}

func createDirectories(path string, _ os.FileMode, restrictLeaf bool) error {
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return err
	}
	security, err := ownerSecurity(true)
	if err != nil {
		return err
	}
	return createDirectoryTree(extended, security, restrictLeaf)
}

// Existing ancestors can be shared, even when the leaf is a private root.
func createDirectoryTree(path string, security *windows.SecurityAttributes, restrictLeaf bool) error {
	if !restrictLeaf {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return nil
		}
	}
	err := createPrivateDirectory(path, security)
	if parent := filepath.Dir(path); err == windows.ERROR_PATH_NOT_FOUND && parent != path {
		if err := createDirectoryTree(parent, security, false); err != nil {
			return err
		}
		err = createPrivateDirectory(path, security)
	}
	if err != windows.ERROR_ALREADY_EXISTS {
		return err
	}
	if !restrictLeaf {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return windows.ERROR_DIRECTORY
		}
		return nil
	}
	return restrictExistingPath(path, security, true)
}

// RestrictExistingPrivateFile upgrades a managed file without replacing it.
// Missing files are left to the normal writer.
func RestrictExistingPrivateFile(path string) error {
	security, err := ownerSecurity(false)
	if err != nil {
		return err
	}
	err = restrictExistingPath(path, security, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("restrict %s: %w", path, err)
	}
	return nil
}

func restrictExistingPath(path string, security *windows.SecurityAttributes, directory bool) error {
	// SetSecurityInfo with MAXIMUM_ALLOWED does not propagate the new DACL
	// to pre-existing descendants. A worker root can contain hard links.
	access := privateFileACLAccess
	if directory {
		access = windows.MAXIMUM_ALLOWED
	}
	file, err := OpenWindowsFile(path, access, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // metadata handle only
	return secureExisting(file, security, directory)
}

const ownerAndDACL = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION

// Upgrade a managed root or database in place. Never propagate a DACL into
// a link target or walk the tree again on each startup.
func secureExisting(file *os.File, security *windows.SecurityAttributes, directory bool) error {
	defer runtime.KeepAlive(file)
	handle := windows.Handle(file.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		return errors.New("unexpected file type for private path")
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, ownerAndDACL)
	if err != nil {
		return err
	}
	if sd == nil {
		return errors.New("missing security descriptor")
	}
	if err := requirePersistentACLs(file); err != nil {
		return err
	}
	desired := security.SecurityDescriptor
	// Windows can retain the auto-inheritance bookkeeping flag after repair.
	if got := sd.String(); got != "" && strings.Replace(got, "D:PAI(", "D:P(", 1) == desired.String() {
		return nil
	}
	if directory && filepath.Dir(file.Name()) == file.Name() {
		return errors.New("cannot make a volume root private")
	}
	if !directory && info.NumberOfLinks != 1 {
		return errors.New("refusing to change permissions on a hard-linked file")
	}
	current, _, err := sd.Owner()
	if err != nil {
		return err
	}
	owner, _, err := desired.Owner()
	if err != nil {
		return err
	}
	flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if current == nil {
		return errors.New("missing owner on private path")
	}
	if current.Equals(owner) {
		owner = nil // An owner may change the DACL without WRITE_OWNER.
	} else if current.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		// Only an administrator-owned legacy file needs WRITE_OWNER. Request
		// metadata rights alone so live readers need not share deletion.
		if !directory {
			upgrade, err := OpenWindowsFile(file.Name(), privateFileACLAccess|windows.WRITE_OWNER,
				windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT)
			if err != nil {
				return err
			}
			defer upgrade.Close() //nolint:errcheck // metadata handle only
			original, err := file.Stat()
			if err != nil {
				return err
			}
			target, err := upgrade.Stat()
			if err != nil {
				return err
			}
			if !os.SameFile(original, target) {
				return errors.New("private file changed during permission repair")
			}
			handle = windows.Handle(upgrade.Fd())
		}
		flags |= windows.OWNER_SECURITY_INFORMATION
	} else {
		return fmt.Errorf("private path belongs to another user (%s)", current)
	}
	dacl, _, err := desired.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, flags, owner, nil, dacl, nil); err != nil {
		return fmt.Errorf("set private security descriptor: %w", err)
	}
	return nil
}

// CheckOwnerOnlyFile checks the same open file the caller will read, without
// changing the owner's permissions or reopening a potentially replaced path.
func CheckOwnerOnlyFile(file *os.File) error {
	defer runtime.KeepAlive(file)
	user, err := processUserSID()
	if err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, ownerAndDACL)
	if err != nil {
		return err
	}
	if sd == nil {
		return errors.New("missing file security descriptor")
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner == nil {
		return errors.New("missing file owner")
	}
	grants, err := grantedSIDs(sd)
	if err != nil {
		return err
	}
	return checkPrivateGrants(user, owner.String(), grants)
}

func grantedSIDs(sd *windows.SECURITY_DESCRIPTOR) ([]string, error) {
	dacl, _, err := sd.DACL()
	if err != nil {
		return nil, err
	}
	if dacl == nil {
		return nil, errors.New("null file DACL grants everyone access")
	}
	var grants []string
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if ace.Mask != 0 {
				sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
				grants = append(grants, sid.String())
			}
		default:
			return nil, fmt.Errorf("unsupported file access entry type %d", ace.Header.AceType)
		}
	}
	return grants, nil
}

// CheckOwnerOnlyPath checks that only the process user has access.
// Windows uses the same grant for private files and directories.
func CheckOwnerOnlyPath(path string, _ os.FileMode) error {
	user, err := processUserSID()
	if err != nil {
		return err
	}
	// SQLite's WAL and extracted files inherit their grants. Windows picks
	// the owner from the creator's token, independently of those grants.
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(extended, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("inspect DACL on %s: %w", path, err)
	}
	if sd == nil {
		return fmt.Errorf("missing security descriptor on %s", path)
	}
	grants, err := grantedSIDs(sd)
	if err != nil {
		return fmt.Errorf("inspect DACL on %s: %w", path, err)
	}
	if err := checkGrantSIDs(user, grants); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
