package sessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/core"

// The store parks a read-only connection for reuse after each read unless the
// test process opted into the shared fixtures. Windows cannot remove a
// temporary directory that holds an open database, so the tests opt in.
func init() { core.EnableTestFixtures() }
