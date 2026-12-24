package worker

import (
	"maps"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A Windows directory may hold a semicolon, and PATH then quotes it. Adding
// the session's launcher directory refused such a PATH.
func TestTheGithubCLIPathKeepsAWindowsDirectoryThatHoldsASemicolon(t *testing.T) {
	environment := map[string]string{"PATH": "unused", "Path": `"C:\tools;x";C:\session\bin;C:\y`}
	if err := prependGithubCLIPath(`C:\session\bin`, environment, core.SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"Path": `C:\session\bin;"C:\tools;x";C:\y`}; !maps.Equal(environment, want) {
		t.Fatalf("environment = %q, want %q", environment, want)
	}
}
