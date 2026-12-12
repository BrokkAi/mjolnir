//go:build windows

package harnessinstall

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Restart Manager answers which processes have a file open, the question a
// refused rename leaves open: Windows will not rename a folder while any file
// in it is open, and its error does not say whose handle that is.
var (
	restartManager          = windows.NewLazySystemDLL("rstrtmgr.dll")
	procRmStartSession      = restartManager.NewProc("RmStartSession")
	procRmRegisterResources = restartManager.NewProc("RmRegisterResources")
	procRmGetList           = restartManager.NewProc("RmGetList")
	procRmEndSession        = restartManager.NewProc("RmEndSession")
)

// The sizes of RM_PROCESS_INFO's name fields and of a session key, from
// RestartManager.h (CCH_RM_MAX_APP_NAME, CCH_RM_MAX_SVC_NAME,
// CCH_RM_SESSION_KEY), each with its terminating NUL.
const (
	rmAppNameLength     = 255 + 1
	rmServiceNameLength = 63 + 1
	rmSessionKeyLength  = 32 + 1
)

// rmProcessInfo is RM_PROCESS_INFO.
type rmProcessInfo struct {
	ProcessID        uint32
	ProcessStartTime windows.Filetime
	AppName          [rmAppNameLength]uint16
	ServiceShortName [rmServiceNameLength]uint16
	ApplicationType  uint32
	AppStatus        uint32
	TSSessionID      uint32
	Restartable      int32
}

// publishRefusalHolders names the processes that have a file of the source
// or destination tree open, for the error of a refused publish rename.
func publishRefusalHolders(source, destination string) string {
	var files []string
	for _, root := range []string{source, destination} {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				files = append(files, path)
			}
			return nil
		})
	}
	if len(files) == 0 {
		return "neither tree has a file to ask about"
	}
	holders, err := processesHoldingFiles(files)
	if err != nil {
		return fmt.Sprintf("could not ask Restart Manager which processes hold its files: %v", err)
	}
	if len(holders) == 0 {
		return "Restart Manager reports no process with a file of either tree open, so the handle is on a folder or is not a process's"
	}
	return "files held open by " + strings.Join(holders, ", ")
}

// processesHoldingFiles lists the processes that have one of files open,
// each as "name (pid N)", with its service when it is one.
func processesHoldingFiles(files []string) ([]string, error) {
	var session uint32
	key := make([]uint16, rmSessionKeyLength)
	if code, _, _ := procRmStartSession.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); code != 0 {
		return nil, fmt.Errorf("RmStartSession: %w", windows.Errno(code))
	}
	defer procRmEndSession.Call(uintptr(session)) //nolint:errcheck // the session's end has nothing to report back

	names := make([]*uint16, 0, len(files))
	for _, file := range files {
		name, err := windows.UTF16PtrFromString(file)
		if err != nil {
			return nil, fmt.Errorf("file name %q: %w", file, err)
		}
		names = append(names, name)
	}
	code, _, _ := procRmRegisterResources.Call(uintptr(session), uintptr(len(names)), uintptr(unsafe.Pointer(&names[0])), 0, 0, 0, 0)
	runtime.KeepAlive(names)
	if code != 0 {
		return nil, fmt.Errorf("RmRegisterResources: %w", windows.Errno(code))
	}

	// The first call reports how many entries the list needs; a list that
	// grows before the next call answers ERROR_MORE_DATA again with the new
	// size.
	var infos []rmProcessInfo
	for {
		var needed, count uint32
		count = uint32(len(infos))
		var first *rmProcessInfo
		if len(infos) > 0 {
			first = &infos[0]
		}
		var reasons uint32
		code, _, _ := procRmGetList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(first)), uintptr(unsafe.Pointer(&reasons)))
		if errors.Is(windows.Errno(code), windows.ERROR_MORE_DATA) {
			infos = make([]rmProcessInfo, needed)
			continue
		}
		if code != 0 {
			return nil, fmt.Errorf("RmGetList: %w", windows.Errno(code))
		}
		infos = infos[:count]
		break
	}

	holders := make([]string, 0, len(infos))
	for i := range infos {
		info := &infos[i]
		holder := fmt.Sprintf("%s (pid %d", windows.UTF16ToString(info.AppName[:]), info.ProcessID)
		if service := windows.UTF16ToString(info.ServiceShortName[:]); service != "" {
			holder += ", service " + service
		}
		if int(info.ProcessID) == os.Getpid() {
			holder += ", this process"
		}
		holders = append(holders, holder+")")
	}
	return holders, nil
}
