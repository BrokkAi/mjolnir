package checkpoint

import "testing"

// Hard-won: #1942: a restore recorded a Windows workspace as
// `file://C:%5C…`, which agy refuses, so the restored conversation ran no turn.
//
// The expected spellings were captured from agy 1.5.30 on Windows 11, which
// was given each directory as an ACP session's cwd.
func TestAWindowsWorkspaceIsRecordedAsAgySpellsIt(t *testing.T) {
	t.Parallel()
	for directory, want := range map[string]string{
		`C:\a b\app`:          "file:///C:/a%20b/app",
		`c:/a b/app\`:         "file:///c:/a%20b/app",
		`\\?\C:\a b\app`:      "file:///C:/a%20b/app",
		`\\host\c$\app`:       "file://host/c$/app",
		`\\?\UNC\host\c$\app`: "file://host/c$/app",
	} {
		got, err := workspaceURI(directory)
		if err != nil || got != want {
			t.Errorf("workspaceURI(%q) = %q, %v; want %q", directory, got, err, want)
		}
	}
}
