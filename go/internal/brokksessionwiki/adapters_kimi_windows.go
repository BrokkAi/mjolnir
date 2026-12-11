// The Windows counterpart of the Unix `IndexStamp::identity` of
// brokk-sessionwiki 0.34.30 src/adapters/kimi.rs.

//go:build windows

package brokksessionwiki

import (
	"encoding/binary"
	"os"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// kimiFileIdentity is (volume, the two halves of the file ID, change time),
// Windows' counterparts of a Unix device, inode and ctime: an atomic
// replacement of the index changes it even when the length and mtime are
// preserved. FileIdInfo carries all 128 bits of the ID, which ReFS needs. It
// is zero when the file cannot be asked, so the next lookup that can ask
// rereads the index.
func kimiFileIdentity(path string, _ os.FileInfo) [4]int64 {
	extended, err := core.ExtendedLengthPath(path)
	if err != nil {
		return [4]int64{}
	}
	name, err := windows.UTF16PtrFromString(extended)
	if err != nil {
		return [4]int64{}
	}
	// Share deletion too, so Kimi can replace the index while it is asked.
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return [4]int64{}
	}
	defer func() {
		// The handle only read attributes; closing it has nothing to report.
		_ = windows.CloseHandle(handle)
	}()
	var id struct {
		Volume uint64
		ID     [16]byte
	}
	if windows.GetFileInformationByHandleEx(handle, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))) != nil {
		return [4]int64{}
	}
	// FILE_BASIC_INFO, which x/sys/windows does not declare.
	var basic struct {
		CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
		FileAttributes                                          uint32
		_                                                       uint32
	}
	if windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) != nil {
		return [4]int64{}
	}
	return [4]int64{
		int64(id.Volume),
		int64(binary.LittleEndian.Uint64(id.ID[:8])),
		int64(binary.LittleEndian.Uint64(id.ID[8:])),
		basic.ChangeTime,
	}
}
