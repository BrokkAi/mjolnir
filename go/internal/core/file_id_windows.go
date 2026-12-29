package core

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// WindowsFileID includes all 128 bits because ReFS can reuse the low 64 bits.
type WindowsFileID struct {
	Volume uint64
	ID     [16]byte
}

// WindowsFileIDOf identifies the file opened by handle.
func WindowsFileIDOf(handle windows.Handle) (WindowsFileID, error) {
	var id WindowsFileID
	err := windows.GetFileInformationByHandleEx(handle, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id)))
	return id, err
}
