// Port of the tests of mj-worker-staging/src/worker_binary/windows.rs.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// windowsTestHost is a Windows host that answers each command from a script
// of statuses and keeps what the daemon sent: the decoded script (or command
// line) and the stdin bytes.
type windowsTestHost struct {
	mu           sync.Mutex
	linkStatuses []int
	// checkStatuses is what the check of the published entry answers, in
	// order; a build nobody published meanwhile (75) after that.
	checkStatuses []int
	seen          []windowsSeen
}

type windowsSeen struct {
	script string
	input  []byte
}

func newWindowsTestHost(linkStatuses []int, checkStatuses ...int) *windowsTestHost {
	return &windowsTestHost{linkStatuses: linkStatuses, checkStatuses: checkStatuses}
}

func (h *windowsTestHost) executor() core.CommandExecutor {
	run := func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		// Every command this install makes must be one a Windows host accepts.
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			return core.CommandOutput{}, err
		}
		bytes, err := io.ReadAll(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		line := ""
		if len(command.Args) > 0 {
			line = command.Args[len(command.Args)-1]
		}
		script, err := core.DecodePowershellCommand(line)
		if err != nil {
			script = line
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		status := 0
		if strings.Contains(script, "HardLink") {
			status = h.linkStatuses[0]
			h.linkStatuses = h.linkStatuses[1:]
		} else if strings.Contains(script, "Get-FileHash") && !strings.Contains(script, "& $tar") {
			if len(h.checkStatuses) == 0 {
				status = 75
			} else {
				status = h.checkStatuses[0]
				h.checkStatuses = h.checkStatuses[1:]
			}
		}
		h.seen = append(h.seen, windowsSeen{script, bytes})
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return &workerTestExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			return run(command, strings.NewReader(""))
		},
		executeWithStdin: run,
	}
}

func windowsTestLocator() core.TargetsTargetLocator {
	return core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorSshBare,
		SSH: &core.SshTarget{
			Destination: "dev@win.test",
			SSHArgs:     []string{},
			Os:          core.SshHostOsWindows,
		},
		Workspace: `.local\share\hel\workspaces\0123456789abcdef`,
	}
}

const windowsTestSession = "0123456789abcdef"

// commandLineLength is the characters of the `powershell.exe
// -EncodedCommand` line a script becomes: the preferences it is given, in
// UTF-16 base64.
func windowsCommandLineLength(script string) int {
	text := "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; " + script
	return len("powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand ") +
		len(utf16.Encode([]rune(text)))*2*4/3
}

// The worker is 300 KiB, well over a 64 KiB pipe buffer, so the gzip stream
// is only complete if it is fed and drained concurrently.
func TestABuildMissingFromTheWindowsStoreIsUploadedOnceVerifiedAndLinked(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "mj-worker.exe")
	payload := make([]byte, 300*1024)
	for index := range payload {
		payload[index] = byte(index * 31 % 251)
	}
	if err := os.WriteFile(source, payload, 0o666); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	destination := fmt.Sprintf(`.local\share\hel\workers\%s\hel.exe`, windowsTestSession)
	locator := windowsTestLocator()
	ssh := WindowsHost(&locator)
	if ssh == nil {
		t.Fatal("not a Windows host")
	}

	// Cache miss, then published: link (missing), recheck under the gate
	// (still missing), upload, link.
	host := newWindowsTestHost([]int{75, 0})
	if err := installWindowsWorkerBinary(host.executor(), ssh, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	seen := host.seen
	if len(seen) != 4 {
		t.Fatalf("%d commands", len(seen))
	}
	upload := seen[2]
	// `tar.exe` of the system directory reads the stream; PowerShell never
	// reads its own stdin.
	if !strings.Contains(upload.script, "[Environment]::SystemDirectory") ||
		!strings.Contains(upload.script, "& $tar -xzf - -C $up") ||
		!strings.Contains(upload.script, digest) {
		t.Fatal(upload.script)
	}
	if strings.Contains(upload.script, "OpenStandardInput") {
		t.Fatal(upload.script)
	}
	// Another daemon may publish the same build to the same login: the check
	// and the move happen under a lock file no one else can open, waited for
	// only while it is held, and released on every exit.
	at := func(needle string) int {
		index := strings.Index(upload.script, needle)
		if index < 0 {
			t.Fatalf("%s: %s", needle, upload.script)
		}
		return index
	}
	for _, needle := range []string{
		"[IO.FileShare]::None",
		"($e.HResult -band 0xFFFF) -notin 32, 33",
		"$_.Exception.InnerException", // PowerShell 5.1 wraps it
		"{ throw }",                   // other errors do not spin
	} {
		if !strings.Contains(upload.script, needle) {
			t.Fatalf("missing %s: %s", needle, upload.script)
		}
	}
	if strings.Contains(upload.script, "Remove-Item -LiteralPath $lf") {
		t.Fatal("the lock file stays")
	}
	lock := at("[IO.File]::Open($lf")
	recheck := at("(Sha256Of $pf) -eq $dg")
	replace := at("Remove-Item -LiteralPath $pub")
	rename := at("[IO.Directory]::Move($up, $pub)")
	release := at("$lk.Dispose()")
	if !(lock < recheck && recheck < replace && replace < rename && rename < release) {
		t.Fatal(upload.script)
	}
	// The line, with the start marker added, must fit cmd.exe's limit.
	if windowsCommandLineLength(upload.script)+1500 >= 8191 {
		t.Fatal("command line too long")
	}
	reader, err := gzip.NewReader(bytes.NewReader(upload.input))
	if err != nil {
		t.Fatal(err)
	}
	entries := tar.NewReader(reader)
	header, err := entries.Next()
	if err != nil {
		t.Fatal(err)
	}
	if header.Name != "hel.exe" {
		t.Fatal(header.Name)
	}
	decoded, err := io.ReadAll(entries)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, payload) {
		t.Fatal("the uploaded bytes differ")
	}
	for _, entry := range []windowsSeen{seen[0], seen[3]} {
		if !strings.Contains(entry.script, fmt.Sprintf(`.local\share\hel\worker-binaries\%s\hel.exe`, digest)) {
			t.Fatal(entry.script)
		}
		if !strings.Contains(entry.script, digest) || !strings.Contains(entry.script, destination) {
			t.Fatal(entry.script)
		}
	}

	// Another transfer published the build while this one waited for the
	// gate: nothing is archived or sent, and the build still links.
	raced := newWindowsTestHost([]int{75, 0}, 0)
	if err := installWindowsWorkerBinary(raced.executor(), ssh, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	if len(raced.seen) != 3 {
		t.Fatalf("link, recheck, link: %d", len(raced.seen))
	}
	for _, entry := range raced.seen {
		if len(entry.input) != 0 || strings.Contains(entry.script, "-xzf") {
			t.Fatal(entry.script)
		}
	}
	if !strings.Contains(raced.seen[2].script, "HardLink") {
		t.Fatal(raced.seen[2].script)
	}

	// A published build links without any upload.
	hit := newWindowsTestHost([]int{0})
	if err := installWindowsWorkerBinary(hit.executor(), ssh, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	if len(hit.seen) != 1 {
		t.Fatalf("%d commands", len(hit.seen))
	}

	// A store entry that never verifies is reported, not retried forever.
	corrupt := newWindowsTestHost([]int{77, 77, 77})
	err = installWindowsWorkerBinary(corrupt.executor(), ssh, &locator, windowsTestSession, source, destination)
	if err == nil || !strings.Contains(err.Error(), "repeatedly failed verification") {
		t.Fatalf("got %v", err)
	}
}

func TestAWindowsSessionGetsItsPrivateFilesAndProfileWithoutAPosixCommand(t *testing.T) {
	directory := t.TempDir()
	launch := filepath.Join(directory, "launch.json")
	ownership := filepath.Join(directory, "ownership.json")
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	write(launch, `{"cwd":"C:\\repo"}`)
	write(ownership, "{\"session_id\":\"s\"}")
	write(filepath.Join(directory, core.WorkerPeerFile), "{\"peer\":1}")
	profile := filepath.Join(directory, "profile")
	write(filepath.Join(profile, "config.toml"), "model = \"m\"\n")
	write(filepath.Join(profile, "skills/one/SKILL.md"), "skill")
	// A link is installed as the file it names, whatever the host's links are.
	shared := filepath.Join(directory, "shared-login")
	write(shared, "login")
	if err := os.Symlink(shared, filepath.Join(profile, "auth.json")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}

	host := newWindowsTestHost(nil)
	root := fmt.Sprintf(`.local\share\hel\workers\%s`, windowsTestSession)
	home := fmt.Sprintf(`.local\share\hel\profiles\%s`, windowsTestSession)
	locator := windowsTestLocator()
	if err := installWorkerOverWindowsSSH(host.executor(), WindowsHost(&locator), root, home, launch, ownership, profile); err != nil {
		t.Fatal(err)
	}
	seen := host.seen
	if len(seen) != 3 {
		t.Fatalf("%d commands", len(seen))
	}
	if !strings.Contains(seen[0].script, "New-Item -ItemType Directory") {
		t.Fatal(seen[0].script)
	}
	private, files := seen[1].script, seen[1].input
	if want := fmt.Sprintf("$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); $d = P '%s'; & $tar -xf - -C $d; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }", root); !strings.Contains(private, want) {
		t.Fatal(private)
	}
	// Anchored to the profile directory, and no hard-coded Windows path.
	if !strings.Contains(private, "$env:USERPROFILE") || strings.Contains(private, `C:\WINDOWS`) {
		t.Fatal(private)
	}
	unpacked := map[string]string{}
	entries := tar.NewReader(bytes.NewReader(files))
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(entries)
		unpacked[header.Name] = string(body)
	}
	if unpacked["launch.json"] != `{"cwd":"C:\\repo"}` ||
		unpacked["ownership.json"] != "{\"session_id\":\"s\"}" ||
		unpacked["peer.json"] != "{\"peer\":1}" {
		t.Fatalf("%q", unpacked)
	}
	unpack, archive := seen[2].script, seen[2].input
	if want := fmt.Sprintf("$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); $d = P '%s'; & $tar -xzf - -C $d; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }", home); !strings.Contains(unpack, want) {
		t.Fatal(unpack)
	}
	unpacked = map[string]string{}
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	entries = tar.NewReader(reader)
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(entries)
		unpacked[strings.TrimSuffix(header.Name, "/")] = string(body)
	}
	if unpacked["config.toml"] != "model = \"m\"\n" || unpacked["auth.json"] != "login" ||
		unpacked["skills/one/SKILL.md"] != "skill" {
		t.Fatalf("%q", unpacked)
	}
}

// The worker's root is relative to the profile directory, which OpenSSH need
// not start in.
func TestTheInstalledWorkerProbeChangesIntoTheProfileDirectory(t *testing.T) {
	host := newWindowsTestHost(nil)
	root := fmt.Sprintf(`.local\share\hel\workers\%s`, windowsTestSession)
	locator := windowsTestLocator()
	if failure, failed := WorkerBinaryProbeFailure(host.executor(), &locator, root); failed {
		t.Fatal(failure)
	}
	if got, want := host.seen[0].script, fmt.Sprintf(`cd /d "%%USERPROFILE%%" && "%s\hel.exe" "--version"`, root); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
