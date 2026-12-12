//go:build windows

package harnessinstall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

// publishWaitMessage is logged once when a publish rename waits for another
// process to close the files it holds in the staging tree.
const publishWaitMessage = "waiting for another process to close files in a staged install before publishing it"

// The first and the longest pause between rename attempts while another
// process holds a staged file. They set how soon a release is noticed, not
// how long the wait may last: that ends when the holder closes its files,
// when the holder is this process or cannot be named, or on cancellation.
const (
	publishWaitFirstPause   = 10 * time.Millisecond
	publishWaitLongestPause = 500 * time.Millisecond
)

// fileHolder is a process that has a file open.
type fileHolder struct {
	name    string
	pid     uint32
	service string
}

func (h fileHolder) ours() bool {
	return int(h.pid) == os.Getpid()
}

func (h fileHolder) String() string { //l10n:ignore names a process for an error and a log line
	text := fmt.Sprintf("%s (pid %d", h.name, h.pid)
	if h.service != "" {
		text += ", service " + h.service
	}
	if h.ours() {
		text += ", this process"
	}
	return text + ")"
}

// renameWhenReleased renames source to destination. When Windows refuses
// because another process has a file of source open, it waits until that
// process closes it and renames then; a destination that exists is the
// caller's to judge, and is not waited for. A refusal it does not wait out
// comes back with a description of who holds the files.
func renameWhenReleased(ctx context.Context, source, destination string) (holders string, err error) {
	renameErr := os.Rename(source, destination)
	if renameErr == nil || !refusedForAnOpenFile(renameErr) {
		return "", renameErr
	}
	if _, err := os.Lstat(destination); !errors.Is(err, fs.ErrNotExist) {
		return describeHolders(treeFiles(source, destination)), renameErr
	}
	session, err := openRestartManagerSession(treeFiles(source))
	if err != nil {
		return fmt.Sprintf("could not ask Restart Manager which processes hold its files: %v", err), renameErr
	}
	defer session.close()

	cancellation := core.PreparationCancellation(ctx)
	started := time.Now()
	pause := publishWaitFirstPause
	waited := false
	for {
		current, err := session.holders()
		if err != nil {
			return fmt.Sprintf("could not ask Restart Manager which processes hold its files: %v", err), renameErr
		}
		if len(current) == 0 || holdersInclude(current, fileHolder.ours) {
			// Nothing to wait for: an unseen handle, or this process's own.
			return holderSentence(current), renameErr
		}
		if !waited {
			waited = true
			slog.Warn(publishWaitMessage, "path", source, "holders", joinHolders(current))
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return "", ctx.Err()
		case <-cancellation.Done():
			return "", core.PreparationCancelled{}
		}
		pause = min(pause*2, publishWaitLongestPause)
		renameErr = os.Rename(source, destination)
		if renameErr == nil {
			slog.Info("published a staged install once another process closed its files",
				"path", destination, "elapsed_ms", time.Since(started).Milliseconds())
			return "", nil
		}
		if !refusedForAnOpenFile(renameErr) {
			return "", renameErr
		}
		if _, err := os.Lstat(destination); !errors.Is(err, fs.ErrNotExist) {
			return "", renameErr
		}
	}
}

// refusedForAnOpenFile is whether err is Windows refusing a rename the way it
// does while a file in the folder is open.
func refusedForAnOpenFile(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// treeFiles lists the regular files under roots; a root that does not exist
// contributes none.
func treeFiles(roots ...string) []string {
	var files []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				files = append(files, path)
			}
			return nil
		})
	}
	return files
}

// describeHolders is the sentence naming the processes that have one of
// files open.
func describeHolders(files []string) string {
	session, err := openRestartManagerSession(files)
	if err != nil {
		return fmt.Sprintf("could not ask Restart Manager which processes hold its files: %v", err)
	}
	defer session.close()
	holders, err := session.holders()
	if err != nil {
		return fmt.Sprintf("could not ask Restart Manager which processes hold its files: %v", err)
	}
	return holderSentence(holders)
}

func holderSentence(holders []fileHolder) string {
	if len(holders) == 0 {
		return "Restart Manager reports no process with a file of either tree open, so the handle is on a folder or is not a process's"
	}
	return "files held open by " + joinHolders(holders)
}

func joinHolders(holders []fileHolder) string {
	names := make([]string, 0, len(holders))
	for _, holder := range holders {
		names = append(names, holder.String())
	}
	return strings.Join(names, ", ")
}

func holdersInclude(holders []fileHolder, match func(fileHolder) bool) bool {
	for _, holder := range holders {
		if match(holder) {
			return true
		}
	}
	return false
}

// restartManagerSession is a Restart Manager session with a fixed set of
// files registered; each holders call asks who has them open now.
type restartManagerSession struct {
	handle uint32
	empty  bool
}

func openRestartManagerSession(files []string) (*restartManagerSession, error) {
	if len(files) == 0 {
		return &restartManagerSession{empty: true}, nil
	}
	var handle uint32
	key := make([]uint16, rmSessionKeyLength)
	if code, _, _ := procRmStartSession.Call(uintptr(unsafe.Pointer(&handle)), 0, uintptr(unsafe.Pointer(&key[0]))); code != 0 {
		return nil, fmt.Errorf("RmStartSession: %w", windows.Errno(code))
	}
	session := &restartManagerSession{handle: handle}
	names := make([]*uint16, 0, len(files))
	for _, file := range files {
		name, err := windows.UTF16PtrFromString(file)
		if err != nil {
			session.close()
			return nil, fmt.Errorf("file name %q: %w", file, err)
		}
		names = append(names, name)
	}
	code, _, _ := procRmRegisterResources.Call(uintptr(handle), uintptr(len(names)), uintptr(unsafe.Pointer(&names[0])), 0, 0, 0, 0)
	runtime.KeepAlive(names)
	if code != 0 {
		session.close()
		return nil, fmt.Errorf("RmRegisterResources: %w", windows.Errno(code))
	}
	return session, nil
}

func (s *restartManagerSession) close() {
	if !s.empty {
		procRmEndSession.Call(uintptr(s.handle)) //nolint:errcheck // the session's end has nothing to report back
	}
}

func (s *restartManagerSession) holders() ([]fileHolder, error) {
	if s.empty {
		return nil, nil
	}
	// The first call reports how many entries the list needs; a list that
	// grows before the next call answers ERROR_MORE_DATA again with the new
	// size.
	var infos []rmProcessInfo
	for {
		var needed, reasons uint32
		count := uint32(len(infos))
		var first *rmProcessInfo
		if len(infos) > 0 {
			first = &infos[0]
		}
		code, _, _ := procRmGetList.Call(uintptr(s.handle), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(first)), uintptr(unsafe.Pointer(&reasons)))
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
	holders := make([]fileHolder, 0, len(infos))
	for i := range infos {
		info := &infos[i]
		holders = append(holders, fileHolder{
			name:    windows.UTF16ToString(info.AppName[:]),
			pid:     info.ProcessID,
			service: windows.UTF16ToString(info.ServiceShortName[:]),
		})
	}
	return holders, nil
}
