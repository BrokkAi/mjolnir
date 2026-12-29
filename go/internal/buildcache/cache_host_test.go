// Port of the tests in mj-build-cache/src/cache_host.rs.

package buildcache

import (
	"encoding/binary"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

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
		data := []byte(stdout)
		if os.IsWindows() {
			data = nil
			for _, u := range utf16.Encode([]rune("USERPROFILE=" + stdout + "\r\n")) {
				data = binary.LittleEndian.AppendUint16(data, u)
			}
		}
		return core.CommandOutput{Status: 0, Stdout: data, Stderr: []byte{}}, nil
	}
	return host
}

func testSSHHost(destination string, os core.SshHostOs) CacheHost {
	return CacheHost{SSH: &core.SshTarget{Destination: destination, SSHArgs: nil, Os: os}}
}

// A Windows login home is read as UTF-16LE, and expands `~`
// paths the way the worker's relative paths resolve.
func TestAWindowsHostsHomeIsReadAsUTF16AndExpandsTildePaths(t *testing.T) {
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
	if last != `cmd /d /u /c "set USERPROFILE"` {
		t.Fatal(last)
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

func TestWindowsCmdHomeOutputPreservesUnicode(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows cmd")
	}
	command := exec.Command("cmd", "/d", "/u", "/c", "set USERPROFILE")
	command.Env = append(os.Environ(), `USERPROFILE=C:\Users\Jörg & ^ (test)`)
	output, err := core.RunCapturingStdout(command)
	if err != nil {
		t.Fatal(err)
	}
	home, err := parseHomeOutput(&core.CommandOutput{Status: 0, Stdout: output.Stdout}, core.SshHostOsWindows)
	if err != nil || home != `C:\Users\Jörg & ^ (test)` {
		t.Fatalf("home = %q, err = %v", home, err)
	}
}

func TestWindowsHomeSelectsExactVariable(t *testing.T) {
	encode := func(s string) []byte {
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			b = binary.LittleEndian.AppendUint16(b, u)
		}
		return b
	}
	for _, test := range []struct {
		input, want string
		missing     bool
	}{
		{"autorun junk\nUSERPROFILE_EXTRA=wrong\r\nuserprofile=C:\\Users\\right\r\n", `C:\Users\right`, false},
		{"USERPROFILE_EXTRA=wrong\r\n", "", true},
	} {
		home, err := parseHomeOutput(&core.CommandOutput{Stdout: encode(test.input)}, core.SshHostOsWindows)
		if (err != nil) != test.missing || home != test.want {
			t.Fatalf("%q: %q %v", test.input, home, err)
		}
	}
}

func TestWindowsHomeIgnoresAutoRunBytesAndDecodesErrors(t *testing.T) {
	encode := func(s string) []byte {
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			b = binary.LittleEndian.AppendUint16(b, u)
		}
		return b
	}
	stdout := append([]byte("autorun!\n"), encode("USERPROFILE=C:\\Users\\Zoë\r\n")...)
	home, err := parseHomeOutput(&core.CommandOutput{Stdout: stdout}, core.SshHostOsWindows)
	if err != nil || home != `C:\Users\Zoë` {
		t.Fatalf("%q %v", home, err)
	}
	_, err = parseHomeOutput(&core.CommandOutput{Status: 1, Stderr: encode("missing Zoë\r\n")}, core.SshHostOsWindows)
	if err == nil || !strings.Contains(err.Error(), "missing Zoë") {
		t.Fatal(err)
	}
}

// A path without `~` never depends on the connection: an identity file this
// machine cannot expand fails only a path that needs the host's home. `~`
// follows the host's separators, whatever this controller is.
func TestInputPathsReadHomeByTheHostBeforePreparingItsConnection(t *testing.T) {
	identity := "~other/key"
	unused := &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		t.Fatalf("ran %q", command.Args)
		return core.CommandOutput{}, nil
	}}
	windows := core.SshConnection{Host: "win-identity.test", IdentityFile: &identity, Os: core.SshHostOsWindows}
	posix := core.SshConnection{Host: "posix-identity.test", IdentityFile: &identity, Os: core.SshHostOsPosix}
	bare := func(ssh core.SshConnection) core.TargetTemplate {
		return core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian}
	}
	for _, test := range []struct {
		ssh  core.SshConnection
		path string
	}{{windows, `C:\x`}, {posix, "/srv/x"}} {
		if got, err := ResolveTargetInputPath(bare(test.ssh), test.path, unused); err != nil || got != test.path {
			t.Errorf("target %q: %q, %v", test.path, got, err)
		}
		if got, err := ResolveMachineInputPath(core.MachineSsh{SSH: test.ssh}, test.path, unused); err != nil || got != test.path {
			t.Errorf("machine %q: %q, %v", test.path, got, err)
		}
	}
	// On a POSIX host `~\repo` names a user; on a Windows host it needs the
	// home, so the identity file must be read and its error is reported.
	for _, ssh := range []core.SshConnection{posix, windows} {
		if _, err := ResolveTargetInputPath(bare(ssh), `~\repo`, unused); err == nil {
			t.Errorf("%s resolved ~\\repo", ssh.Os)
		}
	}
	plain := core.SshConnection{Host: "win-resolve.test", Os: core.SshHostOsWindows}
	host := newHomeHost(t, `C:\Users\Jörg`, core.SshHostOsWindows)
	got, err := ResolveTargetInputPath(bare(plain), `~\dir\repo`, host)
	if want := `C:\Users\Jörg\dir\repo`; err != nil || got != want {
		t.Fatalf("resolved = %q, %v; want %q", got, err, want)
	}
}
