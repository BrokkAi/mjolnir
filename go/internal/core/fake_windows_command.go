package core

import (
	"fmt"
	"strings"
)

// FakeWindowsCommandLine is what a fake Windows SSH host runs for a remote
// line: the words of each command, in order. It covers the part of `cmd.exe /c`
// that the builders in targets_windows_ssh.go rely on: `%NAME%` expansion from
// variables, then quotes, carets, `&` and `&&`, then the program's own argument
// parsing. Syntax outside that is an error. For tests only.
func FakeWindowsCommandLine(line string, variables map[string]string) ([][]string, error) {
	// This fake models a nonempty installed program. Check that the guard tests
	// exactly the path the else branch runs before parsing that branch.
	const home = `cd /d "%USERPROFILE%" && `
	if prefix, guarded, ok := strings.Cut(line, home+"if not exist "); ok {
		program, direct, found := strings.Cut(guarded, windowsMissingBranch)
		if path, digest, ok := strings.Cut(guarded, windowsDigestBranch); !found && ok {
			_, direct, found = strings.Cut(digest, ") else ")
			if !found || !strings.HasPrefix(digest, path+") do @if ") || !strings.HasSuffix(direct, " -hashfile "+path+" SHA256") {
				return nil, fmt.Errorf("invalid Windows digest guard: %s", line)
			}
		} else if !found || (direct != program && !strings.HasPrefix(direct, program+" ")) {
			return nil, fmt.Errorf("invalid Windows launch guard: %s", line)
		}
		line = prefix + home + direct
	}
	commands := []string{""}
	quoted := false
	text := fakeWindowsExpand(line, variables)
	for index := 0; index < len(text); index++ {
		last := &commands[len(commands)-1]
		switch character := text[index]; {
		case character == '"':
			quoted = !quoted
			*last += `"`
		case quoted:
			*last += text[index : index+1]
		case character == '^' && index+1 < len(text):
			index++
			*last += text[index : index+1]
		case character == '&':
			if index+1 < len(text) && text[index+1] == '&' {
				index++
			}
			commands = append(commands, "")
		case strings.IndexByte(`|<>()^`, character) >= 0:
			return nil, fmt.Errorf("unquoted %q at %d in Windows command line %s", character, index, text)
		default:
			*last += text[index : index+1]
		}
	}
	if quoted {
		return nil, fmt.Errorf("unbalanced quotes in Windows command line %s", text)
	}
	words := make([][]string, 0, len(commands))
	for _, command := range commands {
		words = append(words, fakeWindowsArguments(command))
	}
	return words, nil
}

// fakeWindowsExpand replaces `%NAME%`, quoted or not, and keeps the text of a
// variable that is not set, as a command line does.
func fakeWindowsExpand(line string, variables map[string]string) string {
	var expanded strings.Builder
	for {
		start := strings.IndexByte(line, '%')
		if start < 0 {
			break
		}
		expanded.WriteString(line[:start])
		line = line[start+1:]
		end := strings.IndexByte(line, '%')
		found := false
		if end >= 0 {
			// `%NAME:~0,5%` and `%NAME:a=b%` edit the value; any expansion is
			// wrong for an argument, so the whole value stands for both.
			name, _, _ := strings.Cut(line[:end], ":")
			for variable, value := range variables {
				if strings.EqualFold(variable, name) {
					expanded.WriteString(value)
					line = line[end+1:]
					found = true
					break
				}
			}
		}
		if !found {
			expanded.WriteByte('%')
		}
	}
	return expanded.String() + line
}

// fakeWindowsArguments splits one command as a Windows program does: a run of
// backslashes before a `"` counts double, and an odd one escapes it.
func fakeWindowsArguments(command string) []string {
	arguments := []string{}
	var argument strings.Builder
	started, quoted := false, false
	for index := 0; index < len(command); index++ {
		character := command[index]
		if !quoted && (character == ' ' || character == '\t') {
			if started {
				arguments = append(arguments, argument.String())
				argument.Reset()
				started = false
			}
			continue
		}
		started = true
		switch character {
		case '\\':
			run := len(command[index:]) - len(strings.TrimLeft(command[index:], `\`))
			index += run - 1
			if index+1 < len(command) && command[index+1] == '"' {
				argument.WriteString(strings.Repeat(`\`, run/2))
				if run%2 == 1 {
					argument.WriteByte('"')
					index++
				}
			} else {
				argument.WriteString(strings.Repeat(`\`, run))
			}
		case '"':
			if quoted && index+1 < len(command) && command[index+1] == '"' {
				argument.WriteByte('"')
				index++
			}
			quoted = !quoted
		default:
			argument.WriteByte(character)
		}
	}
	if started {
		arguments = append(arguments, argument.String())
	}
	return arguments
}
