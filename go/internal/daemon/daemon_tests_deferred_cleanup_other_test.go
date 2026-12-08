//go:build !unix

package daemon

import "errors"

// existenceProbe has no meaning where the Rust test does not run: the test
// skips itself first.
func existenceProbe(uint32) error {
	return errors.ErrUnsupported
}
