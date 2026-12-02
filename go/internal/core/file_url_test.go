package core

import (
	"runtime"
	"testing"
)

// The URL parser trims C0 controls and spaces at both ends and drops tabs
// and newlines before it reads a URL, so an untrimmed workspace value from
// an Antigravity log names the same directory as in Rust.
func TestFileURLPathCleansItsInputAsTheURLParserDoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file URL paths are drive paths on Windows")
	}
	for text, want := range map[string]string{
		"file:///x ":                  "/x",
		"file:///work/app\x00\x1f \n": "/work/app",
		"file:///wo\trk/a\npp\r":      "/work/app",
		"file:///work/my%20app":       "/work/my app",
	} {
		if got, ok := FileURLPath(text); !ok || got != want {
			t.Errorf("FileURLPath(%q) = %q, %v; want %q", text, got, ok, want)
		}
	}
}
