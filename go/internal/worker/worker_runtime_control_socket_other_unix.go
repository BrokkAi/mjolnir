//go:build unix && !linux

package worker

import "github.com/BrokkAi/mjolnir/go/internal/core"

func probeLongControlSocket(path string) (bool, error) {
	alias := makePeerSocketAlias(path, "mjs")
	if alias.tempDir != "" {
		defer core.RemoveAllLeftover(alias.tempDir, core.LeftoverScratch)
	}
	if alias.err != nil {
		return false, alias.err
	}
	return dialLegacyControlSocket(alias.socket)
}
