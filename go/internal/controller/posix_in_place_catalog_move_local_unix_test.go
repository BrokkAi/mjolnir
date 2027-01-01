//go:build unix

package controller

import "testing"

// The private pin of a local bare session is a file of its worker root. A
// Windows machine pins its worker under its own rules.
func TestLocalBareInPlaceCatalogMoveRunsThePrivatePinNotTheInstalledWorker(t *testing.T) {
	posixCatalogMove(t, posixLocalBarePinned)
}
