package core

import (
	"testing"
	"time"
)

func TestHistoryFiltersNormalizePlatformPathsAndDayBounds(t *testing.T) {
	for input, want := range map[string]string{
		`/home/me/CaseSensitive/../CaseSensitive/`: `/home/me/CaseSensitive`,
		`c:\work\repo\`:           `C:/work/repo`,
		`C:\work\scratch\..\repo`: `C:/work/repo`,
		`c:/a/./b/../c/`:          `C:/a/c`,
		`C:\..\..\repo`:           `C:/repo`,
		`D:/one/./two//`:          `D:/one/two`,
	} {
		if got := NormalizeProjectPath(input); got != want {
			t.Errorf("NormalizeProjectPath(%q) = %q, want %q", input, got, want)
		}
	}
	if got := ProjectBasename(`c:\work\Repo\`); got != "Repo" {
		t.Fatalf("ProjectBasename = %q", got)
	}
	for _, root := range []string{"C:/", "/"} {
		if got := ProjectBasename(root); got != "" {
			t.Errorf("ProjectBasename(%q) = %q", root, got)
		}
	}
	lower, err := ParseHistoryTimeBound("2026-12-14", false)
	if err != nil || lower.Format(time.RFC3339Nano) != "2026-12-14T00:00:00Z" {
		t.Fatalf("lower = %s, %v", lower.Format(time.RFC3339Nano), err)
	}
	upper, err := ParseHistoryTimeBound("2026-12-14", true)
	if err != nil || upper.Format(time.RFC3339Nano) != "2026-12-14T23:59:59.999999999Z" {
		t.Fatalf("upper = %s, %v", upper.Format(time.RFC3339Nano), err)
	}
	offset, err := ParseHistoryTimeBound("2026-12-14T10:11:12.123456789+02:30", false)
	if err != nil || offset.Format(time.RFC3339Nano) != "2026-12-14T10:11:12.123456789+02:30" {
		t.Fatalf("offset = %s, %v", offset.Format(time.RFC3339Nano), err)
	}
}
