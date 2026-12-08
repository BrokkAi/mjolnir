// Port of the registry tests of brokk-sessionwiki 0.34.30 tests/parse.rs:
// missing_file_errors_without_panicking and every_adapter_is_addressable_by_name.
//
// The second lists every adapter the crate registers; this package ports only
// the ones Mjolnir uses (Gemini, the Cline family, gajae-code, Continue, gptme
// and aider are not ported), so it resolves those and still checks that an
// unknown name resolves to nothing.

package brokksessionwiki

import (
	"path/filepath"
	"testing"
)

func TestMissingFileErrorsWithoutPanicking(t *testing.T) {
	adapter := ByName("codex")
	if adapter == nil {
		t.Fatal("codex adapter missing")
	}
	if _, err := adapter.Parse(filepath.Join("testdata", "fixtures", "codex", "does-not-exist.jsonl")); err == nil {
		t.Fatal("parsing a missing file must fail")
	}
}

func TestEveryAdapterIsAddressableByName(t *testing.T) {
	for _, tool := range []string{"claude-code", "codex", "opencode"} {
		if ByName(tool) == nil {
			t.Fatalf("%s should resolve", tool)
		}
	}
	if ByName("nonexistent") != nil {
		t.Fatal("nonexistent should not resolve")
	}
}
