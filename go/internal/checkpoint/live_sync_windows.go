package checkpoint

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// liveSyncIdentity identifies the opened file, so replacing its pathname cannot
// make an old append baseline apply to a different file.
func liveSyncIdentity(input *os.File, _ fs.FileInfo) *string {
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(input.Fd()), &info) != nil {
		return nil
	}
	id := fmt.Sprintf("%d:%d:%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
	return &id
}
