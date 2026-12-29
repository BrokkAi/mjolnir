package worker

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// pathIdentity names the file a path leads to: the volume's GUID name and the
// volume serial and full 128-bit file ID. os.SameFile compares only a 64-bit
// index, which can collide on ReFS, and a copy of a volume mounted beside it
// keeps both its serial and its file IDs, but not its GUID name.
type pathIdentity struct {
	volume string
	file   core.WindowsFileID
}

// volumeNameGUID is GetFinalPathNameByHandle's VOLUME_NAME_GUID flag, which
// x/sys/windows does not declare.
const volumeNameGUID = 0x1

func pathIdentityOf(path string) (pathIdentity, bool) {
	file, err := core.OpenWindowsFile(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return pathIdentity{}, false
	}
	handle := windows.Handle(file.Fd())
	id, idErr := core.WindowsFileIDOf(handle)
	final, finalErr := windowsFinalPath(handle, volumeNameGUID)
	closeErr := file.Close()
	if idErr != nil || finalErr != nil || closeErr != nil {
		return pathIdentity{}, false
	}
	// A volume without a GUID name (a network share, a shadow copy) has no
	// identity, so its paths compare by spelling only.
	volume, ok := windowsVolumeGUIDPrefix(final)
	return pathIdentity{volume: volume, file: id}, ok
}

// windowsFinalPath is GetFinalPathNameByHandle's path for handle, growing the
// buffer to the size the call asks for so a long path is never cut short.
func windowsFinalPath(handle windows.Handle, flags uint32) (string, error) {
	buffer := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), flags)
		if err != nil {
			return "", err
		}
		// A buffer that is too small gets the size needed, NUL included.
		if int(n) < len(buffer) {
			return windows.UTF16ToString(buffer[:n]), nil
		}
		buffer = make([]uint16, n)
	}
}

// File.Stat captures the identity now. With os.Stat, SameFile can reopen
// the original path later and report a failed long-path lookup as unequal.
// Existing writable roots must follow aliases to their destination.
func mbxPathInfo(path string) (os.FileInfo, error) {
	file, err := core.OpenWindowsFile(path, 0, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.Stat()
}

// mbxEntryInfo inspects the entry itself, including junctions. The reparse
// tag and the identity must both come from the same no-follow handle.
func mbxEntryInfo(path string) (os.FileInfo, uint32, error) {
	file, err := core.OpenWindowsFile(path, 0, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	var attr struct { // FILE_ATTRIBUTE_TAG_INFO
		attributes uint32
		tag        uint32
	}
	err = windows.GetFileInformationByHandleEx(windows.Handle(file.Fd()), windows.FileAttributeTagInfo,
		(*byte)(unsafe.Pointer(&attr)), uint32(unsafe.Sizeof(attr)))
	if err != nil {
		return nil, 0, err
	}
	if attr.attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		attr.tag = 0
	}
	info, err := file.Stat()
	return info, attr.tag, err
}

// FindFirstFile supplies the stored basename (including case and long names).
// Never let a wildcard select a sibling or a second resolver choose a new path.
func mbxStoredName(path string) (string, uint32, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", 0, err
	}
	var data windows.Win32finddata
	find, err := windows.FindFirstFile(name, &data)
	if err != nil {
		return "", 0, err
	}
	if err := windows.FindClose(find); err != nil {
		return "", 0, err
	}
	base := windows.UTF16ToString(data.FileName[:])
	if base == "" || base == "." || base == ".." {
		return "", 0, fs.ErrInvalid
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return base, 0, nil
	}
	return base, data.Reserved0, nil
}

// Only publish an ordinary name if Win32 will keep every stored component.
// FullPath alone can leave trailing dots and spaces on intermediate names.
func canDropVerbatimPrefix(ordinary string) bool {
	if len(utf16.Encode([]rune(ordinary)))+1 > windows.MAX_PATH {
		return false
	}
	for name := range strings.SplitSeq(ordinary, `\`) {
		if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
			return false
		}
	}
	// IsLocal checks reserved device names in every component.
	rest := strings.TrimLeft(ordinary[len(filepath.VolumeName(ordinary)):], `\`)
	if rest != "" && !filepath.IsLocal(rest) {
		return false
	}
	full, err := syscall.FullPath(ordinary)
	return err == nil && strings.EqualFold(full, ordinary)
}

// Compare and walk mbx inputs in the same namespace. Only ordinary input
// names undergo Win32 normalization. Stored link targets are already literal.
func mbxWindowsInput(raw string) (string, bool) {
	absolute, err := core.AbsolutePath(raw)
	if err != nil {
		return "", false
	}
	return mbxVerbatimPath(absolute)
}

func mbxVerbatimPath(absolute string) (string, bool) {
	path, err := core.VerbatimWindowsPath(absolute)
	return path, err == nil && core.IsWindowsVerbatimFilesystemPath(path)
}

// Windows removes parent steps before traversing links. Walk extended names
// throughout, keeping every consulted parent even when a link restarts the
// walk on a different volume. Only the final chain belongs in resolvedInfos.
func resolveMbxPathWithLookups(raw string, requireDir bool) hostMbxRootCandidate {
	candidate := hostMbxRootCandidate{raw: raw}
	path, ok := mbxWindowsInput(raw)
	if !ok {
		return candidate
	}
	verbatim := strings.HasPrefix(raw, `\\?\`)
	const maxLinks = 255 // Same bound as filepath.EvalSymlinks.
	links := 0
restart:
	volume := filepath.VolumeName(path)
	resolved := volume + `\`
	root, tag, err := mbxEntryInfo(resolved)
	if err != nil || !root.IsDir() || tag != 0 {
		return candidate
	}
	chain := []os.FileInfo{root}
	names := strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == '\\' })
	for index, name := range names {
		parent := chain[len(chain)-1]
		if !sameFileIn(candidate.consulted, parent) {
			candidate.consulted = append(candidate.consulted, parent)
		}
		if strings.ContainsAny(name, "*?") {
			return candidate
		}
		base, foundTag, err := mbxStoredName(filepath.Join(resolved, name))
		if err != nil {
			return candidate
		}
		entry := filepath.Join(resolved, base)
		info, tag, err := mbxEntryInfo(entry)
		if err != nil || tag != foundTag {
			return candidate
		}
		if tag == windows.IO_REPARSE_TAG_SYMLINK || tag == windows.IO_REPARSE_TAG_MOUNT_POINT {
			if links++; links > maxLinks {
				return candidate
			}
			target, err := os.Readlink(entry)
			if err != nil {
				return candidate
			}
			if !filepath.IsAbs(target) {
				if tag == windows.IO_REPARSE_TAG_MOUNT_POINT || filepath.VolumeName(target) != "" {
					return candidate
				}
				if strings.HasPrefix(target, `\`) || strings.HasPrefix(target, "/") {
					resolved = volume + `\`
				}
				target = filepath.Join(resolved, target)
			}
			path, ok = mbxVerbatimPath(target)
			if !ok {
				return candidate
			}
			if index+1 < len(names) {
				path = strings.TrimSuffix(path, `\`) + `\` + strings.Join(names[index+1:], `\`)
			}
			goto restart
		}
		if index+1 < len(names) && !info.IsDir() {
			return candidate
		}
		chain = append(chain, info)
		resolved = entry
	}
	info := chain[len(chain)-1]
	if requireDir && !info.IsDir() {
		return candidate
	}
	if !verbatim {
		ordinary := core.WindowsPathWithoutVerbatimPrefix(resolved)
		if canDropVerbatimPrefix(ordinary) {
			resolved = ordinary
			if core.IsWindowsAbsolute(resolved) {
				resolved = strings.ToUpper(resolved[:2]) + resolved[2:]
			}
		}
	}
	candidate.canonical = resolved
	candidate.info = info
	candidate.resolvedInfos = chain
	candidate.ok = true
	return candidate
}

// Windows removes .. as text before traversing a path. Compare volumes by
// Windows rules and leave directory aliases to the filesystem identity check.
func rawLexicallyEnters(parentRaw, childRaw string) bool {
	parent, ok := mbxWindowsInput(parentRaw)
	if !ok {
		return false
	}
	child, ok := mbxWindowsInput(childRaw)
	if !ok {
		return false
	}
	rest, ok := workerRuntimeStripPrefix(child, parent)
	return ok && rest != ""
}
