// Port of mj-github-relevance/src/lib.rs.

// Package githubrelevance is local Wolf Defender Jev Guardian inference and
// ONNX Runtime preparation. It is the Go port of the mj-github-relevance
// crate (`brokk-mj-github-relevance`, library `mj_github_relevance`).
//
// Library replacements: the ort crate (ONNX Runtime, load-dynamic, API 23)
// becomes the small binding in onnxruntime.go, and the tokenizers crate the
// tokenizer in hf_tokenizer.go; reqwest is net/http, tokio's
// CancellationToken a context.Context with its CancelFunc, and tokio's Notify
// an async.WatchCell or a one-slot channel.
//
// Rust's test-only items (`enable_test_fixtures_on_startup!` and the
// `signing_key` re-export from mj-targets) belong to this package's tests.
package githubrelevance
