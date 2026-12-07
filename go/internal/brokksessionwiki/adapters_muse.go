// Port of brokk-sessionwiki 0.34.30 src/adapters/muse.rs.

package brokksessionwiki

// Muse reads Muse sessions.
type Muse struct {
	unportedAdapter
}

// MuseInHome is the sessions under one Muse home: the XDG data directory
// the home's `.config` resolves to, or the home's own `.data/muse/sessions`.
// Added by the wiki-mj unit: Muse::in_home was missing from the
// declarations, and mj-sessionwiki's native tests use it.
func MuseInHome(home string) *Muse {
	panic("unported: brokk-sessionwiki src/adapters/muse.rs Muse::in_home")
}

// MuseInSessionsRoot is the sessions under one Muse sessions root.
func MuseInSessionsRoot(root string) *Muse {
	panic("unported: brokk-sessionwiki src/adapters/muse.rs Muse::in_sessions_root")
}

// KeepConfiguredPaths keys sessions by the configured root spelling,
// including symlinks, instead of the canonical path.
func (a *Muse) KeepConfiguredPaths() *Muse {
	panic("unported: brokk-sessionwiki src/adapters/muse.rs Muse::keep_configured_paths")
}

// MuseDefault is `Muse::default()`: the sessions at their stock location.
func MuseDefault() *Muse {
	panic("unported: brokk-sessionwiki src/adapters/muse.rs Muse::default")
}
