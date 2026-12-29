package core

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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
	return createOwnerOnlyFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_ATTRIBUTE_NORMAL)
}

// CreateOwnerOnlySpool creates a private Windows transfer file whose lifetime
// is tied to its open handles, including when the process exits unexpectedly.
func CreateOwnerOnlySpool(directory, prefix string) (*os.File, error) {
	for {
		var nonce [8]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		path := filepath.Join(directory, fmt.Sprintf("%s%x", prefix, nonce))
		file, err := createOwnerOnlyFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE)
		if !errors.Is(err, os.ErrExist) {
			return file, err
		}
	}
}

func createOwnerOnlyFile(path string, access, flags uint32) (*os.File, error) {
	security, err := ownerSecurity(false)
	if err != nil {
		return nil, err
	}
	file, err := openWindowsFile(path, access, windows.CREATE_NEW, flags, security)
	if err != nil {
		return nil, err
	}
	if err := requirePersistentACLs(file); err != nil {
		err = errors.Join(err, file.Close())
		if flags&windows.FILE_FLAG_DELETE_ON_CLOSE == 0 {
			err = errors.Join(err, os.Remove(path))
		}
		return nil, err
	}
	return file, nil
}

// Keep descriptor read and DACL write access together, including on a
// replacement handle that must also change the owner.
const privateFileACLAccess uint32 = windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.WRITE_DAC

// OpenOwnerOnlyFile opens or creates a private file without truncating it.
// OPEN_ALWAYS ignores the security descriptor for an existing file.
func OpenOwnerOnlyFile(path string) (*os.File, error) {
	return openOwnerOnlyFile(path, windows.GENERIC_WRITE, windows.OPEN_ALWAYS)
}

// ReadOwnerOnlyFile reads a managed credential through the same handle
// whose ACL we secured, even if another process replaces the path.
func ReadOwnerOnlyFile(path string) ([]byte, error) {
	file, err := openOwnerOnlyFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING)
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	return io.ReadAll(file)
}

// OpenOwnerOnlyAppend reports whether this writer created the file, so only
// one writer emits a header. Without FILE_WRITE_DATA, writes always append.
func OpenOwnerOnlyAppend(path string) (*os.File, bool, error) {
	const appendAccess = windows.FILE_GENERIC_WRITE &^ windows.FILE_WRITE_DATA
	file, err := createOwnerOnlyFile(path, appendAccess|windows.FILE_READ_ATTRIBUTES, windows.FILE_ATTRIBUTE_NORMAL)
	if !errors.Is(err, os.ErrExist) {
		return file, err == nil, err
	}
	file, err = openOwnerOnlyFile(path, appendAccess, windows.OPEN_EXISTING)
	return file, false, err
}

func openOwnerOnlyFile(path string, access, disposition uint32) (*os.File, error) {
	security, err := ownerSecurity(false)
	if err != nil {
		return nil, err
	}
	file, err := openWindowsFile(path, access|privateFileACLAccess,
		disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, security)
	if err != nil {
		return nil, err
	}
	if err := secureExisting(file, security); err != nil {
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
	// Keep MkdirTemp's decimal suffix for the secret staging sweeper.
	for {
		var nonce [4]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		path := filepath.Join(parent, fmt.Sprintf("%s%d", prefix, binary.LittleEndian.Uint32(nonce[:])))
		err := createOwnerOnlyDirectoryExclusive(path)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return path, nil
	}
}

func createOwnerOnlyDirectoryExclusive(path string) error {
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return err
	}
	security, err := ownerSecurity(true)
	if err != nil {
		return err
	}
	if err := createPrivateDirectory(extended, security); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

func createPrivateDirectory(path string, security *windows.SecurityAttributes) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(name, security); err != nil {
		return err
	}
	file, err := OpenWindowsFile(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err == nil {
		err = errors.Join(requirePersistentDirectoryACLs(file, security.SecurityDescriptor), file.Close())
	}
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

var volumeFlagsByHandle = func(file *os.File) (uint32, error) {
	defer runtime.KeepAlive(file)
	var flags uint32
	err := windows.GetVolumeInformationByHandle(windows.Handle(file.Fd()), nil, 0, nil, nil, &flags, nil, 0)
	return flags, err
}

func requirePersistentACLs(file *os.File) error {
	flags, err := volumeFlagsByHandle(file)
	if err != nil {
		return verifyPrivateACL(file, err)
	}
	return requireACLFlag(file, flags)
}

var errPrivateDirectoryACL = errors.New("directory owner or inheritable DACL differs from the requested descriptor")

// An effective grant on the directory alone says nothing about grants that
// SQLite files and other children will inherit. Require the requested OICI ACL.
func requirePersistentDirectoryACLs(file *os.File, desired *windows.SECURITY_DESCRIPTOR) error {
	flags, volumeErr := volumeFlagsByHandle(file)
	if volumeErr == nil {
		return requireACLFlag(file, flags)
	}
	defer runtime.KeepAlive(file)
	sd, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, ownerAndDACL)
	if err == nil && !securityDescriptorMatches(sd, desired) {
		err = errPrivateDirectoryACL
	}
	if err != nil {
		return fmt.Errorf("query volume for %s: %w, verify directory owner and DACL: %w", file.Name(), volumeErr, err)
	}
	return nil
}

func securityDescriptorMatches(sd, desired *windows.SECURITY_DESCRIPTOR) bool {
	if sd == nil || desired == nil {
		return false
	}
	want := desired.String()
	got := sd.String()
	// Windows can retain the auto-inheritance bookkeeping flag after creation or repair.
	return want != "" && got != "" && strings.Replace(got, "D:PAI(", "D:P(", 1) == want
}

// FAT can silently ignore a creation descriptor. A successful volume
// query reporting no persistent ACL support is authoritative.
func requireACLFlag(file *os.File, flags uint32) error {
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return fmt.Errorf("%s requires a filesystem with persistent access control lists", file.Name())
	}
	return nil
}

// SMB can enforce ACLs without supporting volume queries. Check what the
// server applied to the same handle before letting the caller write.
func verifyPrivateACL(file *os.File, volumeErr error) error {
	if err := CheckOwnerOnlyFile(file); err != nil {
		return fmt.Errorf("query volume for %s: %w, verify owner and DACL: %w", file.Name(), volumeErr, err)
	}
	return nil
}

func createDirectories(path string, _ os.FileMode) error {
	extended, err := ExtendedLengthPath(path)
	if err != nil {
		return err
	}
	security, err := ownerSecurity(true)
	if err != nil {
		return err
	}
	return createDirectoryTree(extended, security)
}

// Like os.MkdirAll, accept existing directories (including junctions)
// without changing their permissions. Only new components are private.
func createDirectoryTree(path string, security *windows.SecurityAttributes) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil
	}
	err := createPrivateDirectory(path, security)
	if parent := filepath.Dir(path); err == windows.ERROR_PATH_NOT_FOUND && parent != path {
		if err := createDirectoryTree(parent, security); err != nil {
			return err
		}
		err = createPrivateDirectory(path, security)
	}
	if err != windows.ERROR_ALREADY_EXISTS {
		return err
	}
	// Another writer may have created this component.
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return windows.ERROR_DIRECTORY
	}
	return nil
}

// RestrictExistingPrivateFile upgrades a managed file without replacing it.
// Missing files are left to the normal writer.
func RestrictExistingPrivateFile(path string) error {
	file, err := OpenWindowsFile(path, privateFileACLAccess, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // metadata handle only
	security, err := ownerSecurity(false)
	if err != nil {
		return err
	}
	if err := secureExisting(file, security); err != nil {
		return fmt.Errorf("restrict %s: %w", path, err)
	}
	return nil
}

const ownerAndDACL = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION

// Repair a managed file in place without following a reparse point.
func secureExisting(file *os.File, security *windows.SecurityAttributes) error {
	defer runtime.KeepAlive(file)
	handle := windows.Handle(file.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return errors.New("unexpected file type for private path")
	}
	volumeFlags, volumeErr := volumeFlagsByHandle(file)
	if volumeErr == nil {
		if err := requireACLFlag(file, volumeFlags); err != nil {
			return err
		}
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, ownerAndDACL)
	if err != nil {
		return err
	}
	if sd == nil {
		return errors.New("missing security descriptor")
	}
	desired := security.SecurityDescriptor
	if securityDescriptorMatches(sd, desired) {
		return nil
	}
	if info.NumberOfLinks != 1 {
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
	if volumeErr != nil {
		return verifyPrivateACL(file, volumeErr)
	}
	return nil
}

// SecretsPermissionProblem reports unsafe permissions without repairing the file.
func SecretsPermissionProblem(path string) (string, bool, error) {
	file, err := OpenForReading(path)
	if err != nil {
		return "", false, fmt.Errorf("inspect %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	return secretsPermissionProblem(file)
}

func secretsPermissionProblem(file *os.File) (string, bool, error) {
	if err := CheckOwnerOnlyFile(file); err != nil {
		var errno windows.Errno
		if errors.As(err, &errno) {
			return "", false, fmt.Errorf("inspect %s: %w", file.Name(), err)
		}
		return fmt.Sprintf("%s: %v", file.Name(), err), true, nil
	}
	return "", false, nil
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
