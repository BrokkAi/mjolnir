package worker

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// windowsTerminalLine returns an empty line for a native executable, whose
// arguments must go straight to CreateProcess without cmd.exe parsing them.
func windowsTerminalLine(spawn *TerminalSpawn, direct *exec.Cmd) (string, error) {
	const shell = `cmd.exe /d /v:off /s /c "`
	if len(spawn.Args) == 0 {
		return shell + spawn.Command + `"`, nil
	}
	name := spawn.Command[strings.LastIndexAny(spawn.Command, `/\`)+1:]
	if strings.EqualFold(name, "cmd") || strings.EqualFold(name, "cmd.exe") {
		return explicitCmdLine(spawn.Args)
	}
	batch := func(path string) bool {
		ext := filepath.Ext(path)
		return strings.EqualFold(ext, ".bat") || strings.EqualFold(ext, ".cmd")
	}
	var program string
	switch {
	case batch(direct.Path) || batch(spawn.Command):
		program = direct.Path
	case direct.Err != nil && name == spawn.Command:
		// A built-in such as echo has no executable to find on PATH.
		program = spawn.Command
	default:
		return "", nil
	}
	line, err := core.WindowsShellCommandLine(slices.Concat([]string{program}, spawn.Args))
	if err != nil {
		return "", err
	}
	return shell + line + `"`, nil
}

// With /s, cmd strips exactly the outer quotes around the /c payload.
// A single script is already shell text. Separate words need quoting.
func explicitCmdLine(args []string) (string, error) {
	prefix := "cmd.exe"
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
