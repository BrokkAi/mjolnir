// Go-only: the url crate's reading of a `file://` URL as a local path
// (Url::parse followed by Url::to_file_path), shared by the chat's pasted
// paths (mj-chat/src/chat/pasted_paths.rs) and the import of Antigravity
// conversations (mj-import/src/import/antigravity.rs).

package core

import (
	"runtime"
	"strings"
	"unicode/utf8"
)

// FileURLPath is the local file a `file://` URL names (text starts with
// `file://` in any case), as the url crate's
// Url::parse and Url::to_file_path find it: the query and fragment are
// dropped, `.` and `..` segments are resolved, and each segment is
// percent-decoded (an invalid escape stays literal). A host other than
// `localhost` names another machine, which only Windows opens, as a UNC
// path. As the URL parser does first, leading and trailing C0 controls and
// spaces are trimmed and every ASCII tab and newline is removed.
func FileURLPath(text string) (string, bool) {
	text = strings.TrimFunc(text, func(r rune) bool { return r <= ' ' })
	text = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, text)
	rest := text[len("file://"):]
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		rest = rest[:end]
	}
	// A file URL is a special URL, where a backslash separates segments too.
	rest = strings.ReplaceAll(rest, `\`, "/")
	host, path := rest, ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		host, path = rest[:slash], rest[slash:]
	}
	if fileURLIsDriveLetter(host) {
		// `file://C:/…` names a drive, not a host.
		host, path = "", "/"+rest
	}
	if fileURLEqualFold(host, "localhost") {
		host = ""
	}
	if strings.ContainsRune(host, ':') {
		// A file URL has no port.
		return "", false
	}
	var segments []string
	if path != "" {
		raw := strings.Split(path[1:], "/")
		for index, segment := range raw {
			last := index == len(raw)-1
			switch {
			case fileURLIsSingleDot(segment):
				if last {
					segments = append(segments, "")
				}
			case fileURLIsDoubleDot(segment):
				if len(segments) > 0 {
					segments = segments[:len(segments)-1]
				}
				if last {
					segments = append(segments, "")
				}
			default:
				segments = append(segments, segment)
			}
		}
	}
	if len(segments) == 0 {
		segments = []string{""}
	}
	if runtime.GOOS == "windows" {
		return fileURLWindowsPath(host, segments)
	}
	if host != "" {
		return "", false
	}
	var bytes []byte
	for _, segment := range segments {
		bytes = append(bytes, '/')
		bytes = append(bytes, fileURLPercentDecode(segment)...)
	}
	// A windows drive letter must end with a slash.
	if n := len(bytes); n > 2 && fileURLIsAlpha(bytes[n-2]) && (bytes[n-1] == ':' || bytes[n-1] == '|') {
		bytes = append(bytes, '/')
	}
	return string(bytes), true
}

// fileURLWindowsPath is to_file_path on Windows: a drive path, or a UNC path
// when the URL has a host.
func fileURLWindowsPath(host string, segments []string) (string, bool) {
	var path strings.Builder
	if host != "" {
		path.WriteString(`\\` + host)
	} else {
		first := segments[0]
		segments = segments[1:]
		switch {
		case len(first) == 2 && fileURLIsAlpha(first[0]) && first[1] == ':':
			path.WriteString(first)
		case len(first) == 4 && fileURLIsAlpha(first[0]) && first[1] == '%' && first[2] == '3' && (first[3] == 'a' || first[3] == 'A'):
			path.WriteString(first[:1] + ":")
		default:
			return "", false
		}
	}
	for _, segment := range segments {
		decoded := fileURLPercentDecode(segment)
		if !utf8.Valid(decoded) {
			return "", false
		}
		path.WriteByte('\\')
		path.Write(decoded)
	}
	return path.String(), true
}

func fileURLIsDriveLetter(text string) bool {
	return len(text) == 2 && fileURLIsAlpha(text[0]) && (text[1] == ':' || text[1] == '|')
}

func fileURLIsSingleDot(segment string) bool {
	return segment == "." || fileURLEqualFold(segment, "%2e")
}

func fileURLIsDoubleDot(segment string) bool {
	switch len(segment) {
	case 2:
		return segment == ".."
	case 4:
		return fileURLEqualFold(segment, ".%2e") || fileURLEqualFold(segment, "%2e.")
	case 6:
		return fileURLEqualFold(segment, "%2e%2e")
	}
	return false
}

func fileURLIsAlpha(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// fileURLPercentDecode decodes `%XY` escapes, leaving any other `%` as it is.
func fileURLPercentDecode(segment string) []byte {
	decoded := make([]byte, 0, len(segment))
	for index := 0; index < len(segment); index++ {
		if segment[index] == '%' && index+2 < len(segment) && fileURLIsHexDigit(segment[index+1]) && fileURLIsHexDigit(segment[index+2]) {
			decoded = append(decoded, fileURLHexValue(segment[index+1])<<4|fileURLHexValue(segment[index+2]))
			index += 2
			continue
		}
		decoded = append(decoded, segment[index])
	}
	return decoded
}

func fileURLIsHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

func fileURLHexValue(b byte) byte {
	switch {
	case '0' <= b && b <= '9':
		return b - '0'
	case 'a' <= b && b <= 'f':
		return b - 'a' + 10
	default:
		return b - 'A' + 10
	}
}

// fileURLEqualFold is Rust's eq_ignore_ascii_case: Unicode folding would
// accept look-alike letters.
func fileURLEqualFold(left, right string) bool {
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
