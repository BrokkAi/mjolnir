// Port of mj-controller/src/readline.rs.

// Readline-backed input for standalone terminal prompts.
//
// Rust uses the `reedline` crate, which puts the terminal in raw mode and
// edits the line itself. The Go port keeps the choice `go/internal/cli` made
// for its own prompts (`choiceAsk`): the terminal's line editing is enough
// for a one-line answer, plain reading needs nothing from the terminal (no
// cursor-position reply), and the prompt goes to stdout. Ctrl-D ends the
// input (`None`) and Ctrl-C is caught here, so it ends the prompt with an
// empty answer, as Rust's does. A terminal, a pipe and a file are read the
// same way, which is what Rust's non-terminal branch does.

package controller

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
)

type LineReader struct {
	editor *lineEditor
}

// lineEditor is the one reader of standard input. Its buffer is shared by
// every LineReader, as Rust's global `Stdin` is, so a line read past by one
// prompt stays for the next. Only one read of a line is outstanding at a
// time: a prompt that stops waiting (Ctrl-C) leaves its read pending, and
// the next prompt takes that read's answer instead of starting a second
// reader that would race it for the input.
type lineEditor struct {
	mutex   sync.Mutex
	input   *bufio.Reader
	pending chan lineRead
}

// lineRead is one line read from standard input.
type lineRead struct {
	text string
	read bool
	err  error
}

var standardLineEditor = sync.OnceValue(func() *lineEditor {
	return &lineEditor{input: bufio.NewReader(os.Stdin)}
})

// Rust: `Default::default` for `LineReader`.
func DefaultLineReader() LineReader {
	return LineReader{editor: standardLineEditor()}
}

// startRead is the outstanding read of a line, or a new one.
func (e *lineEditor) startRead() <-chan lineRead {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.pending != nil {
		return e.pending
	}
	pending := make(chan lineRead, 1)
	e.pending = pending
	go func() {
		text, err := e.input.ReadString('\n')
		var result lineRead
		switch {
		case err == nil:
			result = lineRead{text: text, read: true}
		case errors.Is(err, io.EOF):
			result = lineRead{text: text, read: text != ""}
		default:
			result = lineRead{err: fmt.Errorf("read terminal response: %w", err)}
		}
		// The channel holds one answer, so this never waits for a reader.
		pending <- result
	}()
	return pending
}

// finishRead ends the outstanding read once its answer is taken.
func (e *lineEditor) finishRead(read <-chan lineRead) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.pending == read {
		e.pending = nil
	}
}

// Read an editable line. `None` represents Ctrl-D; Ctrl-C returns an
// empty answer so callers retain their existing default/cancel behavior.
func (l *LineReader) ReadLine(label string) (string, bool, error) {
	// The listener is registered before the prompt is on screen, so a Ctrl-C
	// typed as soon as the prompt appears is kept.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	// os.Stdout is unbuffered, so the label is on screen without the flush
	// Rust's line-buffered stdout needs.
	if _, err := fmt.Fprint(os.Stdout, label); err != nil {
		return "", false, err
	}
	read := l.editor.startRead()
	select {
	case line := <-read:
		l.editor.finishRead(read)
		if line.err != nil {
			return "", false, line.err
		}
		if !line.read {
			return "", false, nil
		}
		return strings.TrimSpace(line.text), true, nil
	case <-interrupts:
		return "", true, nil
	}
}
