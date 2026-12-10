// Port of mj-chat/src/chat/pasted_paths.rs.

// Files named by pasted or dropped text.
//
// A terminal delivers a dropped file, and Explorer's "Copy as path", as text.
// A container or remote session cannot open a path on this machine, so a
// paste made only of file paths becomes attachments instead. The files are
// read later, on the attachment task.

package chat

import (
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var imageExtensions = [4]string{"png", "jpg", "jpeg", "webp"}

// PastedPath is a path as it was pasted, before it is resolved on this
// machine.
//
//sumtype:decl
type PastedPath interface {
	isPastedPath()
	// resolve returns the file to read. Under WSL a Windows path is
	// translated by running `wslpath -u`, so call this on the attachment
	// task, never on the event loop.
	resolve() (string, error)
}

// PastedPathLocal is a path this platform opens as written.
type PastedPathLocal struct {
	Path string
}

// PastedPathWindows is a Windows drive or UNC path on a Unix client, which
// only WSL can open.
type PastedPathWindows struct {
	Path string
}

func (PastedPathLocal) isPastedPath()   {}
func (PastedPathWindows) isPastedPath() {}

func (p PastedPathLocal) resolve() (string, error) { return p.Path, nil }

func (p PastedPathWindows) resolve() (string, error) { return windowsPathOnThisHost(p.Path) }

// PastedFilePath is one file path in pasted text. byteRange (Rust's
// `range`, a Go keyword) covers it as pasted, quotes and escapes included,
// so a failed read can put back exactly what was pasted.
type PastedFilePath struct {
	byteRange ByteRange
	path      PastedPath
	isImage   bool
}

// filePaths returns the file paths pasted consists of, or false when it
// holds anything else. Every non-blank line must be one or more absolute
// file paths: quoted, backslash-escaped as macOS terminals drop them,
// `file://` URLs, or Windows drive and UNC paths.
func filePaths(pasted string) ([]PastedFilePath, bool) {
	var found []PastedFilePath
	lineOffset := 0
	for _, line := range strings.Split(pasted, "\n") {
		offset := lineOffset
		lineOffset += len(line) + 1
		paths, ok := lineFilePaths(line)
		if !ok {
			// An unquoted path with spaces, as a Windows path is often
			// pasted, only parses as the whole line.
			trimmed := strings.TrimSpace(line)
			start := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
			if !isWindowsPath(trimmed) || strings.HasPrefix(trimmed, "\"") || strings.HasPrefix(trimmed, "'") {
				return nil, false
			}
			path := filePath(trimmed, false)
			if path == nil {
				return nil, false
			}
			paths = []PastedFilePath{{byteRange: ByteRange{Start: start, End: start + len(trimmed)}, path: path}}
		}
		for _, path := range paths {
			found = append(found, PastedFilePath{
				byteRange: ByteRange{Start: path.byteRange.Start + offset, End: path.byteRange.End + offset},
				path:      path.path,
				isImage:   pastedPathIsImageExtension(path.path),
			})
		}
	}
	if len(found) == 0 {
		return nil, false
	}
	return found, true
}

// lineFilePaths is every token of line as a file path, or false when the
// line does not tokenize or one of its tokens is not a file path.
func lineFilePaths(line string) ([]PastedFilePath, bool) {
	tokens, ok := lineTokens(line)
	if !ok {
		return nil, false
	}
	paths := make([]PastedFilePath, 0, len(tokens))
	for _, token := range tokens {
		pasted := line[token.byteRange.Start:token.byteRange.End]
		quoted := strings.HasPrefix(pasted, "\"") || strings.HasPrefix(pasted, "'")
		path := filePath(token.text, quoted)
		if path == nil {
			return nil, false
		}
		paths = append(paths, PastedFilePath{byteRange: token.byteRange, path: path})
	}
	return paths, true
}

// pathArgument is the path `/attach` names: one quoted, escaped, `file://` or
// Windows path, or else the argument exactly as typed.
func pathArgument(argument string) PastedPath {
	argument = strings.TrimSpace(argument)
	if tokens, ok := lineTokens(argument); ok && len(tokens) == 1 {
		if path := pathFrom(tokens[0].text); path != nil {
			return path
		}
		return PastedPathLocal{Path: tokens[0].text}
	}
	if path := pathFrom(argument); path != nil {
		return path
	}
	return PastedPathLocal{Path: argument}
}

// pastedPathFilename is the path's file name: for a local path Rust's
// Path::file_name on this platform, for a Windows path the text after its
// last separator. False when there is none or it is not valid UTF-8.
func pastedPathFilename(path PastedPath) (string, bool) {
	switch path := path.(type) {
	case PastedPathLocal:
		name, ok := pastedPathFileName(path.Path)
		if !ok || !utf8.ValidString(name) {
			return "", false
		}
		return name, true
	case PastedPathWindows:
		name := path.Path[strings.LastIndexAny(path.Path, "/\\")+1:]
		return name, name != ""
	}
	return "", false
}

// pastedPathDisplayFilename is the sanitized file name a marker shows.
func pastedPathDisplayFilename(path PastedPath) string {
	name, _ := pastedPathFilename(path)
	return core.SanitizeFilename(name)
}

// pastedPathIsImageExtension reports a PNG, JPEG or WebP file name.
func pastedPathIsImageExtension(path PastedPath) bool {
	name, ok := pastedPathFilename(path)
	if !ok {
		return false
	}
	extension, ok := pastedPathExtension(name)
	if !ok {
		return false
	}
	for _, image := range imageExtensions {
		if pastedEqualFold(extension, image) {
			return true
		}
	}
	return false
}

// filePath is the file text names, or nil. A directory-shaped path (ending
// in a separator, `.` or `..`), a UNC path short of a file, and an unquoted
// absolute path of a single component (a slash command such as `/clear`)
// name no file.
func filePath(text string, quoted bool) PastedPath {
	path := pathFrom(text)
	if path == nil {
		return nil
	}
	filename, ok := pastedPathFilename(path)
	if !ok {
		return nil
	}
	if filename == "." || filename == ".." || strings.HasSuffix(text, "/") ||
		(isWindowsPath(text) && strings.HasSuffix(text, "\\")) {
		return nil
	}
	if unc, isUNC := strings.CutPrefix(text, "\\\\"); isUNC {
		parts := 0
		for _, part := range strings.FieldsFunc(unc, func(r rune) bool { return r == '/' || r == '\\' }) {
			if part != "" {
				parts++
			}
		}
		if parts < 3 {
			return nil
		}
	} else if strings.HasPrefix(text, "/") && !quoted && pastedNormalComponents(text) < 2 {
		return nil
	}
	return path
}

// pastedNormalComponents counts the normal components of a path on this
// platform, as Rust's Path::components filtered to Component::Normal.
func pastedNormalComponents(path string) int {
	isSeparator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	count := 0
	for _, part := range strings.FieldsFunc(path, isSeparator) {
		if part != "." && part != ".." {
			count++
		}
	}
	return count
}

// pastedPathFileName is Rust's Path::file_name on this platform: the last
// component, where trailing separators and a trailing `.` do not count;
// false for `..`, `.` or a root. Separators are this platform's, so a
// Windows path on Unix is one name.
func pastedPathFileName(path string) (string, bool) {
	isSeparator := func(b byte) bool { return b == '/' || (runtime.GOOS == "windows" && b == '\\') }
	end := len(path)
	for {
		for end > 0 && isSeparator(path[end-1]) {
			end--
		}
		// A `.` after the first component is no component of its own.
		if end > 1 && path[end-1] == '.' && isSeparator(path[end-2]) {
			end--
			continue
		}
		break
	}
	start := end
	for start > 0 && !isSeparator(path[start-1]) {
		start--
	}
	name := path[start:end]
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	return name, true
}

// pastedPathExtension is Rust's Path::extension on this platform: the text
// after the last dot of the file name, where a leading dot does not count.
func pastedPathExtension(path string) (string, bool) {
	name, ok := pastedPathFileName(path)
	if !ok {
		return "", false
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return "", false
	}
	return name[dot+1:], true
}

// pastedEqualFold is Rust's eq_ignore_ascii_case: Unicode folding would
// accept look-alike letters.
func pastedEqualFold(left, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := 0; index < len(left); index++ {
		a, b := left[index], right[index]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// pathFrom is an absolute path named by one token, or nil.
func pathFrom(text string) PastedPath {
	if len(text) >= 7 && pastedEqualFold(text[:7], "file://") {
		path, ok := core.FileURLPath(text)
		if !ok {
			return nil
		}
		if isWindowsPath(path) && runtime.GOOS != "windows" {
			return PastedPathWindows{Path: path}
		}
		return PastedPathLocal{Path: path}
	}
	if isWindowsPath(text) {
		if runtime.GOOS == "windows" {
			return PastedPathLocal{Path: text}
		}
		return PastedPathWindows{Path: text}
	}
	if filepath.IsAbs(text) {
		return PastedPathLocal{Path: text}
	}
	return nil
}

// isWindowsPath reports a drive path such as `C:\…` or `C:/…`, or a UNC path
// such as `\\server\…`.
func isWindowsPath(text string) bool {
	if len(text) >= 2 && text[0] == '\\' && text[1] == '\\' {
		return true
	}
	if len(text) < 3 {
		return false
	}
	first := text[0]
	return (first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z') &&
		text[1] == ':' && (text[2] == '\\' || text[2] == '/')
}

// pastedToken is one whitespace-separated token of a pasted line and the
// byte range it covered.
type pastedToken struct {
	byteRange ByteRange
	text      string
}

// lineTokens splits one line into whitespace-separated tokens with their
// byte ranges. A token is quoted with `"` or `'`, or bare with backslash
// escapes. A Windows path keeps its backslashes, and so does every token on
// Windows. False when a quote is left open or is followed by more text.
func lineTokens(line string) ([]pastedToken, bool) {
	var tokens []pastedToken
	index := 0
	for index < len(line) {
		first, size := utf8.DecodeRuneInString(line[index:])
		if unicode.IsSpace(first) {
			index += size
			continue
		}
		start := index
		end := start
		var text strings.Builder
		if first == '"' || first == '\'' {
			index += size
			closed := false
			for index < len(line) {
				character, size := utf8.DecodeRuneInString(line[index:])
				if character == first {
					index += size
					end = index
					closed = true
					break
				}
				text.WriteString(line[index : index+size])
				index += size
			}
			if !closed {
				return nil, false
			}
			if index < len(line) {
				if next, _ := utf8.DecodeRuneInString(line[index:]); !unicode.IsSpace(next) {
					return nil, false
				}
			}
		} else {
			escapes := runtime.GOOS != "windows" && !isWindowsPath(line[start:])
			for index < len(line) {
				character, size := utf8.DecodeRuneInString(line[index:])
				if unicode.IsSpace(character) {
					break
				}
				index += size
				end = index
				if escapes && character == '\\' && index < len(line) {
					_, escapedSize := utf8.DecodeRuneInString(line[index:])
					text.WriteString(line[index : index+escapedSize])
					index += escapedSize
					end = index
					continue
				}
				text.WriteString(line[end-size : end])
			}
		}
		tokens = append(tokens, pastedToken{byteRange: ByteRange{Start: start, End: end}, text: text.String()})
	}
	return tokens, true
}
