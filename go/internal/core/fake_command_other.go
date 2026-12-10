//go:build !windows

package core

import (
	"fmt"
	"os"
	"path/filepath"
)

// installFakeOnPath puts program on PATH in directory as a symlink to the
// checked-in dispatcher (InstallFakeCommand says why).
func installFakeOnPath(dispatcher, directory, program string) {
	installed := filepath.Join(directory, program)
	replaceFakeFile(installed, program)
	if err := os.Symlink(dispatcher, installed); err != nil {
		panic(fmt.Sprintf("link the %s stand-in: %v", program, err))
	}
}
