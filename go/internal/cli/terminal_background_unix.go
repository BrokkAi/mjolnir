//go:build unix

// Port of mj-cli/src/terminal_background.rs, module `unix`.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

// terminalBackgroundAnswerTimeout is as long as crossterm waits for its own
// keyboard query.
const terminalBackgroundAnswerTimeout = 2 * time.Second

// terminalBackgroundQuery asks for the background (OSC 11) and then for the
// primary device attributes (DA1).
const terminalBackgroundQuery = "\x1b]11;?\x1b\\\x1b[c"

// askTerminalBackground writes the query to the console's output and reads
// the replies from the descriptor the input reader uses, which is standard
// input in the dashboard. The bytes are not logged: keys typed while mj
// starts arrive here too.
func askTerminalBackground(console uv.Console) (*chat.Rgb, error) {
	input, err := consoleInput(console)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(console.Writer(), terminalBackgroundQuery); err != nil { //l10n:ignore control sequence the terminal answers, not text
		return nil, err
	}
	asked := time.Now()
	replies, err := readTerminalReplies(input, asked.Add(terminalBackgroundAnswerTimeout))
	if err != nil {
		return nil, err
	}
	background := backgroundReply(replies)
	unread, _ := unix.IoctlGetInt(input, terminalFionread)
	_, attributes := attributesReplyEnd(replies)
	slog.Debug("asked the terminal for its background color",
		"waited_ms", time.Since(asked).Milliseconds(),
		"received_bytes", len(replies),
		"unread_bytes", unread,
		"attributes_reply", attributes,
		"reported", background != nil,
	)
	return background, nil
}

// consoleInput is the descriptor console's input is read from.
func consoleInput(console uv.Console) (int, error) {
	file, ok := console.Reader().(interface{ Fd() uintptr })
	if !ok {
		return 0, fmt.Errorf("the terminal input %T has no file descriptor", console.Reader()) //l10n:ignore only logged (slog.Warn in queryTerminalBackground and supportsKeyboardEnhancement)
	}
	return int(file.Fd()), nil
}

// readTerminalReplies reads one byte at a time from input, so nothing after
// the DA1 reply is taken from the input reader. A background that arrived
// is used even when DA1 never does.
//
// The deadline bounds the wait for bytes that have not arrived. Bytes
// already here are read whatever the time, so a process that was held up
// after it asked, on a machine that is paging for instance, still finds the
// answer the terminal gave in time.
func readTerminalReplies(input int, deadline time.Time) ([]byte, error) {
	replies := []byte{}
	for {
		if _, done := attributesReplyEnd(replies); done {
			return replies, nil
		}
		remaining := max(time.Until(deadline), 0)
		// Zero once the deadline has passed, which asks only for what is
		// already here.
		wait := (remaining.Microseconds() + 999) / 1000
		if wait > math.MaxInt32 {
			wait = math.MaxInt32
		}
		poll := []unix.PollFd{{Fd: int32(input), Events: unix.POLLIN}}
		ready, err := unix.Poll(poll, int(wait))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil, err
		}
		if ready == 0 {
			if remaining == 0 {
				return replies, nil
			}
			continue
		}
		var buffer [1]byte
		read, err := unix.Read(input, buffer[:])
		switch {
		case err == nil && read == 1:
			replies = append(replies, buffer[0])
		case err == nil:
			return replies, nil
		case errors.Is(err, unix.EINTR):
			continue
		// Readiness without a byte: wait again while there is time, and
		// stop once there is none.
		case errors.Is(err, unix.EAGAIN) && remaining == 0:
			return replies, nil
		case errors.Is(err, unix.EAGAIN):
			continue
		default:
			return nil, err
		}
	}
}

// attributesReplyEnd is where a DA1 reply (`ESC [ ? <digits and ;> c`) ends
// in replies; false when there is none.
func attributesReplyEnd(replies []byte) (int, bool) {
	search := 0
	for {
		offset := findSequence(replies[search:], []byte("\x1b[?"))
		if offset < 0 {
			return 0, false
		}
		start := search + offset + 3
		parameters := 0
		for _, b := range replies[start:] {
			if (b < '0' || b > '9') && b != ';' {
				break
			}
			parameters++
		}
		if end := start + parameters; end < len(replies) && replies[end] == 'c' {
			return end + 1, true
		}
		search = start
	}
}

// backgroundReply is the color in an OSC 11 reply in replies:
// `ESC ] 11 ; rgb:R/G/B` or `rgba:R/G/B/A`, each channel one to four hex
// digits, ended by BEL or `ESC \`.
func backgroundReply(replies []byte) *chat.Rgb {
	start := findSequence(replies, []byte("\x1b]11;"))
	if start < 0 {
		return nil
	}
	body := replies[start+5:]
	end := bytes.IndexAny(body, "\x07\x1b")
	if end < 0 || !utf8.Valid(body[:end]) {
		return nil
	}
	spec := string(body[:end])
	var channels string
	if rest, ok := strings.CutPrefix(spec, "rgb:"); ok {
		channels = rest
	} else if rest, ok := strings.CutPrefix(spec, "rgba:"); ok {
		channels = rest
	} else {
		return nil
	}
	parts := strings.Split(channels, "/")
	if len(parts) < 3 {
		return nil
	}
	var rgb [3]uint8
	for i := range rgb {
		value, ok := colorChannel(parts[i])
		if !ok {
			return nil
		}
		rgb[i] = value
	}
	return &chat.Rgb{R: rgb[0], G: rgb[1], B: rgb[2]}
}

// colorChannel is a one-to-four-digit hex channel scaled to eight bits
// (Rust's `channel`). Like u32::from_str_radix, it takes one leading '+'.
func colorChannel(digits string) (uint8, bool) {
	if len(digits) < 1 || len(digits) > 4 {
		return 0, false
	}
	hex := strings.TrimPrefix(digits, "+")
	if hex == "" || strings.HasPrefix(hex, "+") || strings.HasPrefix(hex, "-") {
		return 0, false
	}
	value, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, false
	}
	maximum := uint64(1)<<(4*len(digits)) - 1
	scaled := (value*255 + maximum/2) / maximum
	if scaled > 255 {
		return 0, false
	}
	return uint8(scaled), true
}

// findSequence is where needle first starts in haystack, or -1 (Rust's
// `find`).
func findSequence(haystack, needle []byte) int {
	return bytes.Index(haystack, needle)
}
