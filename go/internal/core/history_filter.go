package core

import (
	"fmt"
	"strings"
	"time"
)

// NormalizeProjectPath returns a lexical, separator-normalized project key.
// Windows drive letters are case-normalized; every other path component keeps
// its case, including on Windows.
func NormalizeProjectPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	windows := windowsPathIsAbsolute(raw) || windowsVolumeNameLen(raw) != 0 && strings.Contains(raw, `\`)
	if !windows {
		normalized := Normalize(raw)
		if len(normalized) > 1 {
			normalized = strings.TrimRight(normalized, "/")
		}
		return normalized
	}
	var components []pathComponent
	for _, component := range pathComponentsForOS(raw, true) {
		switch component.kind {
		case pathComponentCurDir:
		case pathComponentParentDir:
			if len(components) > 0 && components[len(components)-1].kind == pathComponentNormal {
				components = components[:len(components)-1]
			}
		default:
			components = append(components, component)
		}
	}
	var normalized strings.Builder
	for _, component := range components {
		text := component.text
		switch component.kind {
		case pathComponentPrefix:
			text = strings.ReplaceAll(text, `\`, "/")
			if len(text) == 2 && text[1] == ':' && text[0] >= 'a' && text[0] <= 'z' {
				text = strings.ToUpper(text[:1]) + ":"
			}
			normalized.WriteString(text)
		case pathComponentRootDir:
			if normalized.Len() == 0 || !strings.HasSuffix(normalized.String(), "/") {
				normalized.WriteByte('/')
			}
		default:
			if normalized.Len() > 0 && !strings.HasSuffix(normalized.String(), "/") {
				normalized.WriteByte('/')
			}
			normalized.WriteString(text)
		}
	}
	result := normalized.String()
	if result == "" {
		return raw
	}
	if len(result) > 1 && !(len(result) == 3 && result[1] == ':') {
		result = strings.TrimRight(result, "/")
	}
	return result
}

// ProjectBasename is the final normal component of a project path.
func ProjectBasename(raw string) string {
	name, _ := ProjectFileName(NormalizeProjectPath(raw))
	return name
}

func managedProjectParent(normalized string) (string, bool) {
	i := strings.Index(normalized, "/.mj/clones/")
	if i < 0 {
		return "", false
	}
	return normalized[:i], true
}

// IsManagedProjectCheckout reports whether a project path names a managed checkout.
func IsManagedProjectCheckout(path string) bool {
	_, ok := managedProjectParent(NormalizeProjectPath(path))
	return ok
}

// ProjectPathMatches compares a stored checkout with a project path or name.
// Managed checkouts also match their parent project, but not sibling checkouts.
func ProjectPathMatches(stored, query string) bool {
	stored = NormalizeProjectPath(stored)
	query = NormalizeProjectPath(query)
	if stored == "" || query == "" {
		return false
	}
	if stored == query {
		return true
	}
	if parent, ok := managedProjectParent(stored); ok {
		stored = parent
	}
	return stored == query || (!strings.Contains(query, "/") && ProjectBasename(stored) == query)
}

// ParseHistoryTimeBound parses an RFC3339 timestamp or a UTC calendar date.
// Date-only upper bounds include the whole day.
func ParseHistoryTimeBound(raw string, isUpper bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("history time bound is empty")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, nil
	}
	date, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid history time bound %q: use RFC3339 or YYYY-MM-DD", raw)
	}
	if isUpper {
		return date.Add(24*time.Hour - time.Nanosecond), nil
	}
	return date, nil
}
