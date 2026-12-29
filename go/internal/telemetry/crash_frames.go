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
	calls := parseCrashCalls(trace, start[2] >= 0)
	if len(calls) == 0 {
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
	for _, c := range slices.Backward(calls) {
		// Go prints the inline call site for the containing frame, but
		// gosym maps its PC to the innermost inlined function. Generic
		// names are also ambiguous because Go elides type arguments.
		if c.inlined || !strings.HasPrefix(c.call, modulePrefix) || strings.Contains(c.call, "[...]") {
			continue
		}
		frame, ok := verifyCrashFrame(table, c.call, c.location, c.trap)
		if !ok {
			return nil
		}
		frames = append(frames, frame)
	}
	if len(frames) == 0 {
		return nil
	}
	return &Stacktrace{Frames: frames}
}

type crashCall struct {
	call, location string
	inlined, trap  bool
}

// Find the interrupted instruction before filtering any physical frames.
// System traces show runtime.sigpanic immediately before each fault. With
// runtime frames hidden, re-panicking defers precede the last panic call.
func parseCrashCalls(trace string, hasSignal bool) []crashCall {
	var calls []crashCall
	var afterPanic, afterSigpanic int
	inlined := false
	for trace != "" {
		call, rest, _ := strings.Cut(trace, "\n")
		location, tail, ok := strings.Cut(rest, "\n")
		if strings.HasPrefix(call, "created by ") && ok && strings.HasPrefix(location, "\t") && tail == "" {
			break
		}
		if !ok || !strings.HasPrefix(location, "\t") || !strings.HasSuffix(call, ")") || strings.HasPrefix(call, "\t") || strings.HasPrefix(call, " ") {
			return nil
		}
		trace = tail
		isPanic := strings.HasPrefix(call, "panic(")
		isSigpanic := strings.HasPrefix(call, "runtime.sigpanic(")
		if isPanic || isSigpanic {
			if _, _, ok := crashLocation(location); !ok {
				return nil
			}
		} else if strings.HasSuffix(call, "(...)") && !strings.Contains(location, " +0x") {
			inlined = true
			continue
		}
		trap := afterSigpanic != 0 && afterSigpanic == len(calls)
		calls = append(calls, crashCall{call: call, location: location[1:], inlined: inlined, trap: trap})
		inlined = false
		if isSigpanic {
			afterSigpanic = len(calls)
		} else if isPanic {
			afterPanic = len(calls)
		}
	}
	if inlined || max(afterPanic, afterSigpanic) == len(calls) {
		return nil
	}
	if hasSignal && afterSigpanic == 0 {
		calls[afterPanic].trap = true // Index zero for a direct fault.
	}
	return calls
}

func crashLocation(location string) (string, uint64, bool) {
	source, offset, _ := strings.Cut(location, " +0x")
	offset, _, _ = strings.Cut(offset, " fp=")
	off, err := strconv.ParseUint(offset, 16, 64)
	return source, off, err == nil && off != 0
}

func verifyCrashFrame(table *gosym.Table, call, location string, trap bool) (CrashFrame, bool) {
	// A pointer receiver contains parentheses before the argument list.
	args := strings.LastIndexByte(call, '(')
	if args <= 0 {
		return CrashFrame{}, false
	}
	fn := table.LookupFunc(call[:args])
	source, off, ok := crashLocation(location)
	if fn == nil || !ok || off >= fn.End-fn.Entry {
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
