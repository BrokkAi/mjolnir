//go:build !linux && !darwin && !windows

package workerstaging

import (
	"errors"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// publishCacheArtifactNoReplace links source at destination unless something
// already exists there; false when it does.
func publishCacheArtifactNoReplace(source, destination string) (bool, error) {
	if err := os.Link(source, destination); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	core.RemoveLeftover(source, core.LeftoverScratch)
	return true, nil
}
