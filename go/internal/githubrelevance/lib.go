// Port of mj-github-relevance/src/lib.rs.

// Package githubrelevance is local Wolf Defender Jev Guardian inference and
// ONNX Runtime preparation. It is the Go port of the mj-github-relevance
// crate (`brokk-mj-github-relevance`, library `mj_github_relevance`).
//
// Library replacements: the ort crate (ONNX Runtime, load-dynamic, API 23)
// becomes the small binding in onnxruntime.go, and the tokenizers crate the
// tokenizer in hf_tokenizer.go; reqwest is net/http, tokio's
// CancellationToken a context.Context with its CancelFunc, and tokio's Notify
// a core.Watch or a one-slot channel.
//
// Rust's test-only items (`enable_test_fixtures_on_startup!` and the
// `signing_key` re-export from mj-targets) belong to this package's tests.
package githubrelevance

import (
	"encoding/json"
	"fmt"
)

// requireFields is serde's missing-field check for required members of a
// JSON object.
func requireFields(data []byte, names ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	return nil
}
