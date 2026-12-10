package checkpoint

import (
	"fmt"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// liveSyncIdentity identifies the opened file, so replacing its pathname cannot
// make an old append baseline apply to a different file. FileIdInfo carries
// all 128 bits, including on ReFS where a 64-bit file index can collide.
func liveSyncIdentity(input *os.File, _ fs.FileInfo) *string {
	var info struct {
		Volume uint64
		ID     [16]byte
	}
	if windows.GetFileInformationByHandleEx(windows.Handle(input.Fd()), windows.FileIdInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))) != nil {
		return nil
	}
	id := fmt.Sprintf("%d:%x", info.Volume, info.ID)
	return &id
}
