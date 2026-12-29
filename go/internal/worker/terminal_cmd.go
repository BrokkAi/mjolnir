package worker

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A built-in can be absent from PATH. An explicit path or an error such
// as exec.ErrDot must not cause a second lookup by the shell.
func windowsTerminalLookupMiss(program string, err error) bool {
	return !strings.ContainsAny(program, `:/\`) && errors.Is(err, exec.ErrNotFound)
}

func windowsTerminalBatch(path string) bool {
	ext := filepath.Ext(path)
	return strings.EqualFold(ext, ".bat") || strings.EqualFold(ext, ".cmd")
}

// With /s, cmd strips exactly the outer quotes around the /c payload.
// A single script is already shell text. Separate words need quoting.
func explicitCmdLine(prefix string, args []string) (string, error) {
	hasS := false
	for i, arg := range args {
		if strings.EqualFold(arg, "/c") && i+1 < len(args) {
			if !hasS {
				prefix += " /s"
			}
			script := args[i+1]
			if i+2 < len(args) {
				var err error
				script, err = core.WindowsShellCommandLine(args[i+1:])
				if err != nil {
					return "", err
				}
			}
			return prefix + ` /c "` + script + `"`, nil
		}
		if !strings.HasPrefix(arg, "/") || strings.ContainsAny(arg, `"&|<>^%`) ||
			strings.IndexFunc(arg, unicode.IsSpace) >= 0 || strings.IndexFunc(arg, unicode.IsControl) >= 0 {
			break
		}
		hasS = hasS || strings.EqualFold(arg, "/s")
		prefix += " " + arg
	}
	return "", nil
}
