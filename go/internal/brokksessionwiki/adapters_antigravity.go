// Port of brokk-sessionwiki 0.34.30 src/adapters/antigravity.rs.

package brokksessionwiki

// Antigravity reads Antigravity IDE or CLI conversations.
type Antigravity struct {
	unportedAdapter
}

// AntigravityCLIInHome is the Antigravity CLI conversations under one home.
func AntigravityCLIInHome(home string) *Antigravity {
	panic("unported: brokk-sessionwiki src/adapters/antigravity.rs Antigravity::cli_in_home")
}

// AntigravityIDE is `Antigravity::ide()`: the IDE conversations at their
// stock location.
func AntigravityIDE() *Antigravity {
	panic("unported: brokk-sessionwiki src/adapters/antigravity.rs Antigravity::ide")
}

// AntigravityCLI is `Antigravity::cli()`: the CLI conversations at their
// stock location.
func AntigravityCLI() *Antigravity {
	panic("unported: brokk-sessionwiki src/adapters/antigravity.rs Antigravity::cli")
}
