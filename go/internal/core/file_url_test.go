package core

import (
	"testing"
)

// The URL parser trims C0 controls and spaces at both ends and drops tabs
// and newlines before it reads a URL, so an untrimmed workspace value from
// an Antigravity log names the same directory as in Rust. A recorded URL can
// come from a harness on any platform, so its shape decides the spelling on
// every host: a drive URL is a Windows path, any other a POSIX path.
func TestFileURLPathCleansItsInputAsTheURLParserDoes(t *testing.T) {
	for text, want := range map[string]string{
		"file:///x ":                  "/x",
		"file:///work/app\x00\x1f \n": "/work/app",
		"file:///wo\trk/a\npp\r":      "/work/app",
		"file:///work/my%20app":       "/work/my app",
		"file:///C:/work/a%20b":       `C:\work\a b`,
		"file:///c%3A/Users/me/app":   `c:\Users\me\app`,
		"file://C:/work/app":          `C:\work\app`,
		"file:///C|/work/app":         `C:\work\app`,
		"file:///C:/work/../..":       `C:\`,
		"file:///C:":                  `C:\`,
	} {
		if got, ok := FileURLPath(text); !ok || got != want {
			t.Errorf("FileURLPath(%q) = %q, %v; want %q", text, got, ok, want)
		}
	}
}
