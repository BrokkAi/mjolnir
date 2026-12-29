package checkpoint

import (
	"fmt"
	"io/fs"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// liveSyncIdentity identifies the opened file, so replacing its pathname cannot
// make an old append baseline apply to a different file. FileIdInfo carries
// all 128 bits, including on ReFS where a 64-bit file index can collide.
func liveSyncIdentity(input *os.File, _ fs.FileInfo) *string {
	info, err := core.WindowsFileIDOf(windows.Handle(input.Fd()))
	if err != nil {
		return nil
	}
	id := fmt.Sprintf("%d:%x", info.Volume, info.ID)
	return &id
}
