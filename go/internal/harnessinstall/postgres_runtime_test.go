package harnessinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// After an update, a computer that cannot reach the new programs goes on with
// the ones it has.
func TestAnEarlierPostgresServesWhenThePinnedOneCannotBeFetched(t *testing.T) {
	// A download through this proxy fails at once.
	environment := map[string]string{"HOME": t.TempDir(), "PATH": "", "HTTPS_PROXY": "http://127.0.0.1:1", "HTTP_PROXY": "http://127.0.0.1:1"}
	environment["LOCALAPPDATA"], environment["USERPROFILE"] = environment["HOME"], environment["HOME"]
	root, err := core.PostgresRuntimeCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(root, environment["HOME"]) {
		t.Skip("this user's programs are in the system's cache")
	}
	release, err := pinnedPostgresRelease(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := release.Platforms[harnessPlatformKey()]; !ok {
		t.Skip("nothing is pinned for this platform")
	}
	major, err := release.major()
	if err != nil {
		t.Fatal(err)
	}
	earlier := filepath.Join(root, strings.SplitN(filepath.Base("postgresql-"+release.Version), ".", 2)[0]+".0.0-earlier")
	programs := PostgresPrograms{Bin: filepath.Join(earlier, "bin")}
	if err := os.MkdirAll(programs.Bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{programs.Program("postgres"), programs.Program("initdb"), programs.Program("pg_ctl"), filepath.Join(earlier, core.LeaseFile)} {
		if err := os.WriteFile(path, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	found, err := EnsurePostgresPrograms(t.Context(), environment, major, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer found.Release()
	if found.Bin != programs.Bin || found.lease == nil {
		t.Fatalf("got %+v, want %s leased", found, programs.Bin)
	}
}
