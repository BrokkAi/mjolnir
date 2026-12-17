package store

import "testing"

// dtSeededDatabase is the path of a migrated, empty store.
func dtSeededDatabase(t testing.TB, name string) string {
	t.Helper()
	path := dtDatabase(t, name)
	dtOK(t, dtMust(openWritable(path)).Close())
	return path
}
