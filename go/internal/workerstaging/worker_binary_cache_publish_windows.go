//go:build windows

package workerstaging

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// publishCacheArtifactNoReplace moves source to destination unless something
// already exists there; false when it does. MoveFileEx without
// MOVEFILE_REPLACE_EXISTING publishes the file atomically and never replaces
// an existing artifact.
func publishCacheArtifactNoReplace(source, destination string) (bool, error) {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return false, err
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return false, err
	}
	published := false
	if err := core.RetryWhileBusy(func() error {
		err := windows.MoveFileEx(from, to, 0)
		switch {
		case err == nil:
			published = true
			return nil
		case errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS):
			published = false
			return nil
		case (errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)) && isFile(destination):
			// Another publisher has already placed the artifact and a
			// concurrent verifier has it open, so Windows refuses the move.
			// The destination is the published artifact; its caller verifies it.
			published = false
			return nil
		default:
			return err
		}
	}); err != nil {
		return false, err
	}
	return published, nil
}
