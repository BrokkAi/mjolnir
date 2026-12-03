// Port of the tests in mj-build-cache/src/mbx/configuration.rs.

package buildcache

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func configurationRecorded(targetRoot *string) *core.SessionBuildCache {
	return &core.SessionBuildCache{Host: "local", Directory: "/cache", TargetRoot: targetRoot}
}

func configurationTable(t *testing.T, text string) map[string]any {
	t.Helper()
	table, err := core.TOMLTableFromStr(text)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

func configurationReconciled(t *testing.T, text string, cache *core.SessionBuildCache) string {
	t.Helper()
	reconciled, err := configurationReconcileContainerConfig(text, cache)
	if err != nil {
		t.Fatal(err)
	}
	return reconciled
}

// configurationString is `value.as_str()`: the string, or false.
func configurationString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

func configurationMember(t *testing.T, table map[string]any, name string) map[string]any {
	t.Helper()
	member, ok := table[name].(map[string]any)
	if !ok {
		t.Fatalf("%s is not a table: %#v", name, table[name])
	}
	return member
}

func TestAConfigurationThatAgreesWithTheRecordPassesThroughByteForByte(t *testing.T) {
	text := "# keep me\ncache_dir = \"/cache\"\n[gc]\nmax_total_size = \"1GB\"\n"
	for _, targetRoot := range []*string{nil, stringPointer("/cache/targets")} {
		if got := configurationReconciled(t, text, configurationRecorded(targetRoot)); got != text {
			t.Fatalf("%q", got)
		}
	}
}

func TestARecordedTargetRootWinsOverAHostConfigurationChangedSince(t *testing.T) {
	host := "cache_dir = \"/elsewhere\"\n[target]\nroot = \"/mnt/new\"\n[gc]\nmax_total_size = \"1GB\"\n"
	for _, row := range []struct{ record, root string }{
		{"/cache/views", "/cache/views"},
		{"/mnt/slow/targets", "/mnt/slow/targets"},
		{"/cache/targets", "/cache/targets"},
	} {
		out := configurationTable(t, configurationReconciled(t, host, configurationRecorded(stringPointer(row.record))))
		if got, ok := configurationString(out["cache_dir"]); !ok || got != "/cache" {
			t.Fatalf("cache_dir = %#v", out["cache_dir"])
		}
		if got, ok := configurationString(configurationMember(t, out, "target")["root"]); !ok || got != row.root {
			t.Fatalf("root = %#v, want %s", configurationMember(t, out, "target")["root"], row.root)
		}
		if got, ok := configurationString(configurationMember(t, out, "gc")["max_total_size"]); !ok || got != "1GB" {
			t.Fatalf("max_total_size = %#v", configurationMember(t, out, "gc")["max_total_size"])
		}
	}
	// A host that has since gained a root where the session recorded the
	// default is pinned back to what was mounted.
	out := configurationTable(t, configurationReconciled(t, "[target]\nroot = \"/mnt/new\"\n",
		configurationRecorded(stringPointer("/cache/targets"))))
	if got, ok := configurationString(configurationMember(t, out, "target")["root"]); !ok || got != "/cache/targets" {
		t.Fatalf("root = %#v", configurationMember(t, out, "target")["root"])
	}
}

func TestARecordWithoutATargetRootDropsAnUnmountedRootButKeepsOneInTheCache(t *testing.T) {
	for _, outside := range []string{"/mnt/new", "../outside", "/cache/../outside"} {
		host := "[target]\nroot = \"" + outside + "\"\nmax_age = \"30d\"\n"
		out := configurationTable(t, configurationReconciled(t, host, configurationRecorded(nil)))
		target := configurationMember(t, out, "target")
		if _, ok := target["root"]; ok {
			t.Fatal(outside)
		}
		if got, ok := configurationString(target["max_age"]); !ok || got != "30d" {
			t.Fatalf("max_age = %#v", target["max_age"])
		}
	}
	inside := "[target]\nroot = \"views\"\n"
	if got := configurationReconciled(t, inside, configurationRecorded(nil)); got != inside {
		t.Fatalf("%q", got)
	}
}

func TestAMalformedConfigurationIsRefusedWithoutQuotingIt(t *testing.T) {
	secret := "token = \"s3cr3t-value\"\n["
	_, err := configurationReconcileContainerConfig(secret, configurationRecorded(nil))
	if err == nil {
		t.Fatal("a malformed configuration was accepted")
	}
	message := alternate(err)
	if !strings.Contains(message, "not valid TOML (line ") {
		t.Fatal(message)
	}
	if strings.Contains(message, "s3cr3t") {
		t.Fatal(message)
	}
}

// No Rust counterpart: Rust reads the host configuration with toml 0.8,
// which implements TOML 1.0 and refuses the syntax TOML 1.1 added; the Go
// decoder must refuse it as well instead of rewriting the document.
func TestTOML11SyntaxInTheHostConfigurationIsRefusedAsToml08RefusesIt(t *testing.T) {
	for _, text := range []string{
		"cache_dir = \"/cache\"\nwhen = 07:32\n",
		"cache_dir = \"/cache\"\nwhen = 1979-05-27T07:32Z\n",
		"cache_dir = \"/cache\"\ntarget = {root = \"views\",}\n",
		"cache_dir = \"/cache\"\nname = \"\\e\"\n",
		"cache_dir = \"/cache\"\nname = \"\\xff\"\n",
	} {
		_, err := configurationReconcileContainerConfig(text, configurationRecorded(nil))
		if err == nil {
			t.Fatalf("%q was accepted", text)
		}
		if message := alternate(err); message != "the host mbx configuration is not valid TOML (line 2)" {
			t.Fatalf("%q: %s", text, message)
		}
	}
}
