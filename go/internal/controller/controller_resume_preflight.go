// Port of mj-controller/src/controller/resume.rs (the repository-source preflight).

// Helpers of the resume repository-source preflight.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
)

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// Rust: `serde_json::from_reader(mj_checkpoint::mirror::open_published_file(..)?)`.
// The file is read to its recorded length and decoded as one JSON value.
func readPublishedMirrorJSON(ctx context.Context, sessionDir string, file *checkpoint.ManifestFile, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := checkpoint.OpenPublishedFile(sessionDir, file)
	if err != nil {
		return err
	}
	defer reader.Close()
	data, err := io.ReadAll(contextReader{ctx: ctx, reader: reader})
	if err != nil {
		return fmt.Errorf("read mirror file '%s': %w", file.Path, err)
	}
	return json.Unmarshal(data, value)
}
