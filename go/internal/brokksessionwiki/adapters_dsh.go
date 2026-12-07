// Port of brokk-sessionwiki 0.34.30 src/adapters/dsh.rs.

package brokksessionwiki

// Dsh reads DSH histories.
type Dsh struct {
	unportedAdapter
}

// DshInHome is the histories under one DSH home.
func DshInHome(home string) *Dsh {
	panic("unported: brokk-sessionwiki src/adapters/dsh.rs Dsh::in_home")
}

// DshDefault is `Dsh::default()`: the histories at their stock location.
func DshDefault() *Dsh {
	panic("unported: brokk-sessionwiki src/adapters/dsh.rs Dsh::default")
}

// DshACPDefault is `Dsh::acp_default()`: the ACP histories at their stock
// location.
func DshACPDefault() *Dsh {
	panic("unported: brokk-sessionwiki src/adapters/dsh.rs Dsh::acp_default")
}
