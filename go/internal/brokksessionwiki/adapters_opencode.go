// Port of brokk-sessionwiki 0.34.30 src/adapters/opencode.rs.

package brokksessionwiki

// OpenCode reads OpenCode sessions from its SQLite database. Mjolnir selects
// it through All and ByName("opencode").
type OpenCode struct {
	unportedAdapter
}

// OpenCodeDefault is `OpenCode::default()`: the database at its stock
// location.
func OpenCodeDefault() *OpenCode {
	panic("unported: brokk-sessionwiki src/adapters/opencode.rs OpenCode::default")
}
