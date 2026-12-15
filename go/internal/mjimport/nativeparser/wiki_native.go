package nativeparser

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ResolveWikiNative returns the key used by the dialog's native scan. The
// daemon supplies path; a client receiving a row supplies its encoded native ID.
func ResolveWikiNative(tool, path string, nativeID, harness *string) (core.HarnessKind, string, bool) {
	var kind core.HarnessKind
	switch tool {
	case "dsh":
		kind = core.HarnessKindDsh
	case "muse":
		kind = core.HarnessKindMuse
	case "claude-code":
		kind = core.HarnessKindClaude
	case "codex":
		kind = core.HarnessKindCodex
	case "opencode":
		kind = core.HarnessKindOpenCode
	case "grok-build":
		kind = core.HarnessKindGrok
	case "kimi-code":
		kind = core.HarnessKindKimi
	case "antigravity":
		kind = core.HarnessKindAntigravity
	default:
		if harness == nil {
			return "", "", false
		}
		var err error
		kind, err = core.ParseHarnessKind(*harness)
		if err != nil {
			return "", "", false
		}
	}
	kind = core.NativeIdentityKey(kind, "").Harness
	if nativeID != nil && *nativeID != "" {
		return kind, *nativeID, true
	}
	switch kind {
	case core.HarnessKindGrok:
		id, ok := (&GrokBuild{}).NativeID(path)
		return kind, id, ok
	case core.HarnessKindKimi:
		id, ok := (&KimiCode{}).NativeID(path)
		return kind, id, ok
	case core.HarnessKindAntigravity:
		id, ok := (&Antigravity{}).NativeID(path)
		return kind, id, ok
	case core.HarnessKindOpenCode:
		_, id, ok := strings.Cut(path, "\x1f")
		return kind, id, ok && id != ""
	default:
		name, ok := fileNameOf(path)
		if !ok {
			return kind, "", false
		}
		id, ok := findUUIDLiteral(name)
		return kind, id, ok
	}
}
func NativeIDOf(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok {
		return "", false
	}
	return findUUID(name)
}

// findUUID is the first canonical UUID (8-4-4-4-12 hex with dashes) appearing
// in s, lowercased. False when there is no such substring.
func findUUID(s string) (string, bool) {
	id, ok := findUUIDLiteral(s)
	return asciiLowercase(id), ok
}

func findUUIDLiteral(s string) (string, bool) {
	for start := 0; start+36 <= len(s); start++ {
		if isUUIDBytes(s[start : start+36]) {
			return s[start : start+36], true
		}
	}
	return "", false
}

// isUUIDBytes is whether a 36-byte window is a canonical UUID: hex everywhere
// except dashes at positions 8, 13, 18, 23.
func isUUIDBytes(b string) bool {
	if len(b) != 36 {
		return false
	}
	for i := 0; i < len(b); i++ {
		switch i {
		case 8, 13, 18, 23:
			if b[i] != '-' {
				return false
			}
		default:
			if !isASCIIHexDigit(b[i]) {
				return false
			}
		}
	}
	return true
}

func isASCIIHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// asciiLowercase is str::to_ascii_lowercase.
func asciiLowercase(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}
