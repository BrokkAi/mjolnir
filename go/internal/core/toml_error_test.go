// Port of toml_edit 0.20.2 tests/invalid.rs (the `.stderr` fixtures live in
// testdata/toml_error/invalid, byte for byte as the crate ships them, next to
// the toml-test-data 1.3.1 invalid documents they were written for).

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRustTOMLParseMatchesTomlEditInvalidFixtures runs every invalid
// toml-test document through the port and compares the text with what
// toml_edit 0.20.2 prints for it. A document the grammar accepts compares as
// the empty text, as in the crate's test. The crate compares with snapbox,
// which reads "\r\n" and a lone "\r" as "\n" on both sides; so does this test.
func TestRustTOMLParseMatchesTomlEditInvalidFixtures(t *testing.T) {
	root := filepath.Join("testdata", "toml_error", "invalid")
	var inputs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".toml") {
			inputs = append(inputs, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 259 {
		t.Fatalf("%d invalid documents; toml-test-data 1.3.1 holds 259", len(inputs))
	}
	for _, input := range inputs {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(input), filepath.ToSlash(root)+"/"), ".toml")
		t.Run(name, func(t *testing.T) {
			document, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := os.ReadFile(strings.TrimSuffix(input, ".toml") + ".stderr")
			if err != nil {
				t.Fatal(err)
			}
			message, offset, refused := rustTOMLParse(string(document))
			if !refused {
				message = ""
			}
			if snapboxLines(message) != snapboxLines(string(expected)) {
				t.Fatalf("offset %d\n--- got\n%s\n--- want\n%s", offset, message, expected)
			}
		})
	}
}

// snapboxLines is snapbox's `NormalizeNewlines`.
func snapboxLines(text string) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
}

// No Rust counterpart: BurntSushi/toml decides that a document is invalid and
// the grammar port words the error. When the port reads a document the
// decoder refused, the error names the disagreement and quotes the decoder,
// and keeps the decoder's offset; a text that is not UTF-8 never reaches toml.
func TestTOMLDocumentErrorNamesADisagreementBetweenTheParsers(t *testing.T) {
	err := TOMLDocumentError("a = 1\n", errors.New("synthetic decoder refusal"))
	if err == nil || !strings.Contains(err.Error(), "the TOML parsers disagree") ||
		!strings.Contains(err.Error(), `"synthetic decoder refusal"`) {
		t.Fatalf("%v", err)
	}
	if _, ok := TOMLErrorOffset(err); ok {
		t.Fatalf("an error that is not a ParseError has no offset: %v", err)
	}

	err = TOMLDocumentError("a = \"\xff\"\n", errors.New("synthetic decoder refusal"))
	if err == nil || err.Error() != "TOML parse error: invalid utf-8 sequence of 1 bytes from index 5" {
		t.Fatalf("%v", err)
	}

	err = TOMLDocumentError("model_provider = [unterminated\n", errors.New("synthetic decoder refusal"))
	if offset, ok := TOMLErrorOffset(err); !ok || offset != 18 {
		t.Fatalf("%v: offset %d %v", err, offset, ok)
	}
}
