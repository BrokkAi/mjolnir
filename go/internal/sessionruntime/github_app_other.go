//go:build !unix && !windows

package sessionruntime

import "os"

func checkPrivateKeyFile(*os.File) error { return nil }
