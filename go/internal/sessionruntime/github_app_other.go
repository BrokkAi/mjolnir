// Port of the non-Unix half of mj-session-runtime/src/github_app.rs.

//go:build !unix

package sessionruntime

import (
	"fmt"
	"os"
)

// readPrivateKeyFile reads the App private key file. Only the Unix reader
// checks the file's owner and mode.
func readPrivateKeyFile(path string) ([]byte, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read GitHub App private key %s: %w", path, err)
	}
	return contents, nil
}
