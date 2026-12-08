// Port of mj-controller/src/controller/resume.rs (the repository-source preflight).

// Helpers of the resume repository-source preflight.

package controller

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
)

// Rust: `serde_json::from_reader(mj_checkpoint::mirror::open_published_file(..)?)`.
// The file is read to its recorded length and decoded as one JSON value.
func readPublishedMirrorJSON(sessionDir string, file *checkpoint.ManifestFile, value any) error {
	reader, err := checkpoint.OpenPublishedFile(sessionDir, file)
	if err != nil {
		return err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("read mirror file '%s': %w", file.Path, err)
	}
	return json.Unmarshal(data, value)
}
