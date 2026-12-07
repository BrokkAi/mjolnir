// Port of mj-controller/src/readline.rs.

// Readline-backed input for standalone terminal prompts.

package controller

type LineReader struct {
	editor *Reedline
}

// Rust: `Default::default` for `LineReader`.
func DefaultLineReader() LineReader {
	panic("unported: mj-controller/src/readline.rs LineReader::default")
}

// Read an editable line. `None` represents Ctrl-D; Ctrl-C returns an
// empty answer so callers retain their existing default/cancel behavior.
func (l *LineReader) ReadLine(label string) (string, bool, error) {
	panic("unported: mj-controller/src/readline.rs LineReader::read_line")
}

// Reedline stands for the `reedline` crate's line editor, the one library
// type this crate's declarations name. No Go library is chosen yet: the body
// of LineReader.ReadLine picks the line-editing package and replaces this.
type Reedline struct{}
