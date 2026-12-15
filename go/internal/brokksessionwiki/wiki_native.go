package brokksessionwiki

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"strings"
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
