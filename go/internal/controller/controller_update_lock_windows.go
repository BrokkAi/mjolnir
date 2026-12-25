package controller

import (
	"io/fs"
	"os"
)

// shareUpdateLock does nothing: a new file inherits its access from the
// directory.
func shareUpdateLock(*os.File, fs.FileInfo, fs.FileMode) error { return nil }
