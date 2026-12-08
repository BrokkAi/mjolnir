// Declaration of mj-cli/src/go.rs resolve_recipe, which the dashboard's
// fast-start launch (dashboard/actions.rs) calls. go.go holds the rest of go.rs;
// its owner moves this declaration there with the body.

package cli

import "github.com/BrokkAi/mjolnir/go/internal/core"

// resolveGoRecipe is go.rs's resolve_recipe: a saved fast-start recipe made
// ready to launch from directory. Blocking.
func resolveGoRecipe(config *core.Config, directory string, recipe core.GoRecipe) (core.GoRecipe, error) {
	panic("unported: mj-cli/src/go.rs resolve_recipe")
}
