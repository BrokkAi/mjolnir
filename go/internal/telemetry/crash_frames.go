package telemetry

import (
	"crypto/sha256"
	"debug/gosym"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Go indents every continuation of a panic value (runtime.printindented).
// Require the actual separator and first running goroutine. Never search
// the panic text for something that looks like a stack.
var crashStackStart = regexp.MustCompile(`^(?:fatal error: [^\n]*\n|panic: [^\n]*\n(?:\t[^\n]*\n)*(\[signal [^\n]*\]\n)?)?\ngoroutine [0-9]+(?: gp=0x[0-9a-f]+ m=[0-9]+ mp=0x[0-9a-f]+)? \[running(?:, locked to thread)?\]:\n`)

func crashFrames(h CrashHeader, process string, body []byte, truncated bool, open func(CrashHeader) *os.File) *Stacktrace {
	if h.Executable == "" || h.Process != process {
		return nil
	}
	start := crashStackStart.FindSubmatchIndex(body)
	if start == nil {
		return nil
	}
	trace := string(body[start[1]:])
	// A second goroutine proves the crashing stack ended before the
	// sample limit. Without that boundary even a final newline can be a cut.
	if first, _, hasNext := strings.Cut(trace, "\n\ngoroutine "); hasNext {
		trace = first + "\n"
	} else if truncated || body[len(body)-1] != '\n' {
		return nil
	}
	image := open(h)
	if image == nil {
		return nil
	}
	defer image.Close() //nolint:errcheck // Read-only executable.
	// Verify the same open file we parse, even if the path has been replaced.
	hash := sha256.New()
	if _, err := io.Copy(hash, image); err != nil || core.LowerHex(hash.Sum(nil)) != h.Executable {
		return nil
	}
	table := crashSymbols(image, h.OS, h.Arch)
	if table == nil {
		return nil
	}

	var frames []CrashFrame
	trap := start[2] >= 0 // A signal interrupted the innermost instruction.
	inlined := false
	for trace != "" {
		call, rest, _ := strings.Cut(trace, "\n")
		location, tail, ok := strings.Cut(rest, "\n")
		if strings.HasPrefix(call, "created by ") && ok && strings.HasPrefix(location, "\t") && tail == "" {
			break
		}
		if !ok || !strings.HasPrefix(location, "\t") || !strings.HasSuffix(call, ")") {
			return nil
		}
		trace = tail
		if strings.HasSuffix(call, "(...)") && !strings.Contains(location, " +0x") {
			inlined = true
			continue
		}
		pcIsTrap := trap
		trap = strings.HasPrefix(call, "runtime.sigpanic(")
		if inlined {
			// Go prints the inline call site for the containing frame,
			// but gosym maps its PC to the innermost inlined function.
			inlined = false
			continue
		}
		// Go elides type arguments, so generic names are ambiguous.
		if !strings.HasPrefix(call, modulePrefix) || strings.Contains(call, "[...]") {
			continue
		}
		frame, ok := verifyCrashFrame(table, call, location[1:], pcIsTrap)
		if !ok {
			return nil
		}
		frames = append(frames, frame)
	}
	if inlined || len(frames) == 0 {
		return nil
	}
	slices.Reverse(frames)
	return &Stacktrace{Frames: frames}
}

func verifyCrashFrame(table *gosym.Table, call, location string, trap bool) (CrashFrame, bool) {
	// A pointer receiver contains parentheses before the argument list.
	args := strings.LastIndexByte(call, '(')
	if args <= 0 {
		return CrashFrame{}, false
	}
	fn := table.LookupFunc(call[:args])
	source, offset, _ := strings.Cut(location, " +0x")
	offset, _, _ = strings.Cut(offset, " fp=")
	off, err := strconv.ParseUint(offset, 16, 64)
	if fn == nil || err != nil || off == 0 || off >= fn.End-fn.Entry {
		return CrashFrame{}, false
	}
	pc := fn.Entry + off
	if !trap {
		pc-- // Go prints the return PC but looks up the call (runtime.unwinder.symPC).
	}
	file, line, resolved := table.PCToLine(pc)
	if resolved != fn || line <= 0 || source != file+":"+strconv.Itoa(line) {
		return CrashFrame{}, false
	}
	// All output comes from the binary. Derive the directory from the import
	// path, never from a checkout or a cross-platform absolute source path.
	pkg := strings.TrimPrefix(fn.PackageName(), modulePrefix)
	filename := path.Base(file)
	if pkg == "" || !strings.HasSuffix(filename, ".go") || strings.ContainsAny(filename, "\\:") {
		return CrashFrame{}, false
	}
	return CrashFrame{Function: strings.TrimPrefix(fn.Name, modulePrefix), Filename: pkg + "/" + filename, Line: line}, true
}
