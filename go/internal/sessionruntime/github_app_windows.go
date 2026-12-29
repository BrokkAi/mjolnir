package sessionruntime

import (
	"fmt"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func checkPrivateKeyFile(file *os.File) error {
	if err := core.CheckOwnerOnlyFile(file); err != nil {
		return fmt.Errorf("GitHub App private key %s: %w. In Advanced Security Settings, set the daemon account as owner, disable inheritance and remove permissions for all other accounts and groups", file.Name(), err)
	}
	return nil
}
