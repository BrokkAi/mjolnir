package workerbin

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// writePrivateFile consumes the complete input before replacing the destination.
func writePrivateFile(path, sizeText string, input io.Reader) (result error) {
	expected, err := strconv.ParseInt(sizeText, 10, 64)
	if err != nil || expected < 0 {
		return errors.New("invalid private file size")
	}
	f, err := core.CreateOwnerOnlyTemp(filepath.Dir(path), ".mj-private")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}()
	n, copyErr := io.Copy(f, input)
	if copyErr == nil && n != expected {
		copyErr = fmt.Errorf("private file input length %d, expected %d", n, expected)
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	copyErr = errors.Join(copyErr, f.Close())
	if copyErr != nil {
		return copyErr
	}
	return os.Rename(name, path)
}
