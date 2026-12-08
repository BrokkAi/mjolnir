// Port of the tests in mj-build-cache/src/cache_host.rs.

package buildcache

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// windowsHomeHost is a host that answers every command with fixed output and
// keeps the command lines it was sent.
type windowsHomeHost struct {
	funcExecutor
	seen []core.CommandSpec
}

func newHomeHost(t *testing.T, stdout string, os core.SshHostOs) *windowsHomeHost {
	host := &windowsHomeHost{}
	host.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		// Whatever reaches the host must be one it accepts.
		if err := command.RefuseUnsupportedHost(os); err != nil {
			return core.CommandOutput{}, err
		}
		host.seen = append(host.seen, *command)
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}
	return host
}

func testSSHHost(destination string, os core.SshHostOs) CacheHost {
	return CacheHost{SSH: &core.SshTarget{Destination: destination, SSHArgs: nil, Os: os}}
}

// A Windows login home is asked in PowerShell, as raw UTF-8, and expands `~`
// paths the way the worker's relative paths resolve.
func TestAWindowsHostsHomeIsReadAsUTF8AndExpandsTildePaths(t *testing.T) {
	const windowsHome = `C:\Users\Jörg`
	host := newHomeHost(t, windowsHome, core.SshHostOsWindows)
	cacheHost := testSSHHost("win-home-test", core.SshHostOsWindows)
	home, err := cacheHost.Home(host)
	if err != nil {
		t.Fatal(err)
	}
	if home != windowsHome {
		t.Fatalf("home = %q", home)
	}
	last := host.seen[0].Args[len(host.seen[0].Args)-1]
	script, err := core.DecodePowershellCommand(last)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "$env:USERPROFILE") || !strings.Contains(script, "OpenStandardOutput()") {
		t.Fatal(script)
	}
	// Cached: a second ask runs nothing.
	again, err := cacheHost.Home(host)
	if err != nil || again != home {
		t.Fatalf("%q %v", again, err)
	}
	if len(host.seen) != 1 {
		t.Fatalf("%d commands ran", len(host.seen))
	}
	// A POSIX host of the same name is another host.
	if homeCacheKeyOf(cacheHost.SSH) == homeCacheKeyOf(testSSHHost("win-home-test", core.SshHostOsPosix).SSH) {
		t.Fatal("a POSIX host shares the key of a Windows host")
	}
	if _, err := parseHomeOutput(&core.CommandOutput{Status: 0, Stdout: []byte(`C:\Users\x`), Stderr: []byte{}}, core.SshHostOsPosix); err == nil {
		t.Fatal("a POSIX host's home was a Windows path")
	}
	if _, err := parseHomeOutput(&core.CommandOutput{Status: 0, Stdout: []byte("/home/x"), Stderr: []byte{}}, core.SshHostOsWindows); err == nil {
		t.Fatal("a Windows host's home was a POSIX path")
	}
	// `~` paths resolve through it, as `ResolveTargetInputPath` does.
	expanded, err := core.ExpandHome("~/dir/repo", &home)
	if err != nil {
		t.Fatal(err)
	}
	if want := `C:\Users\Jörg\dir\repo`; expanded != want {
		t.Fatalf("%q != %q", expanded, want)
	}
	// The platform of a Windows host is known without a POSIX probe.
	platform, answered, homeErr, err := cacheHost.PlatformAndHome(host)
	if err != nil || homeErr != nil {
		t.Fatal(err, homeErr)
	}
	if platform != HostPlatformWindows || answered != home {
		t.Fatalf("%v %q", platform, answered)
	}
}

// The same destination reached on another port (or with another identity or
// option) is another account: it never shares a cached home.
func TestTheSameDestinationWithOtherSSHArgumentsHasItsOwnHome(t *testing.T) {
	onPort := func(port string, os core.SshHostOs) CacheHost {
		return CacheHost{SSH: &core.SshTarget{
			Destination: "same-name-home-test",
			SSHArgs:     []string{"-p", port},
			Os:          os,
		}}
	}
	for _, check := range []struct {
		os            core.SshHostOs
		first, second string
	}{
		{core.SshHostOsWindows, `C:\Users\one`, `C:\Users\two`},
		{core.SshHostOsPosix, "/home/one", "/home/two"},
	} {
		one, two := newHomeHost(t, check.first, check.os), newHomeHost(t, check.second, check.os)
		a := onPort("2222", check.os)
		b := onPort("2223", check.os)
		expect := func(host CacheHost, executor core.CommandExecutor, want string) {
			t.Helper()
			got, err := host.Home(executor)
			if err != nil || got != want {
				t.Fatalf("%q %v, want %q (%q)", got, err, want, check.os)
			}
		}
		expect(a, one, check.first)
		expect(b, two, check.second)
		// Each is asked once and then answered from its own entry.
		expect(a, two, check.first)
		expect(b, one, check.second)
		if len(one.seen) != 1 || len(two.seen) != 1 {
			t.Fatalf("%d %d", len(one.seen), len(two.seen))
		}
	}
}
