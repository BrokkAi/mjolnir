// Port of mj-controller/src/controller/update/tests.rs.

package controller

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func fakeUpdateExecutable(t *testing.T, path string) string {
	t.Helper()
	requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	requireNoError(t, os.WriteFile(path, []byte("test executable"), 0o666))
	return path
}

func updateCommandText(command *exec.Cmd) string {
	return strings.Join(command.Args, " ")
}

func mustSemver(t *testing.T, text string) semverVersion {
	t.Helper()
	version, err := semverParse(text)
	requireNoError(t, err)
	return version
}

func TestGoldenInstallMethodDetectionUsesPackageManagerFormats(t *testing.T) {
	for _, suffix := range []string{"", ".exe"} {
		rendered := renderInstallMethodDetection(t, suffix)
		core.AssertGolden(t, "testdata", "install-method-detection", rendered)
	}
}

func renderInstallMethodDetection(t *testing.T, suffix string) string {
	t.Helper()
	root := t.TempDir()
	homebrewExe := fakeUpdateExecutable(t, filepath.Join(root, "homebrew/Cellar/mjolnir/2.4.0/bin/mj"))
	npmExe := fakeUpdateExecutable(t, filepath.Join(root, "npm/node_modules/@brokkai/mjolnir/bin/mj"))
	directExe := fakeUpdateExecutable(t, filepath.Join(root, "direct/mj"))

	variables := func(entries ...[2]string) map[string]string {
		environment := map[string]string{}
		for _, entry := range entries {
			environment[entry[0]] = entry[1]
		}
		return environment
	}
	cases := []struct {
		label       string
		executable  string
		environment map[string]string
	}{
		{"npx marker takes precedence", directExe, variables(
			[2]string{npxManagedEnv, "1"},
			[2]string{npmManagedEnv, "1"},
			[2]string{homebrewManagedEnv, "1"},
		)},
		{"npm marker", directExe, variables([2]string{npmManagedEnv, "1"})},
		{"Homebrew marker", directExe, variables([2]string{homebrewManagedEnv, "1"})},
		{"Homebrew Cellar layout", homebrewExe, variables()},
		{"npm bundle layout", npmExe, variables()},
		{"unrecorded executable", directExe, variables()},
	}

	var rendered strings.Builder
	for _, testCase := range cases {
		environment := testCase.environment
		method := installMethodDetect(func(name string) (string, bool) {
			value, ok := environment[name]
			return value, ok
		}, &testCase.executable)
		upgrade, ok := installMethodUpdateCommand(method, npmLatestRelease)
		if !ok {
			upgrade = "(none)"
		}
		fmt.Fprintf(&rendered, "=== %s ===\nmethod: %s\nupgrade: %s\n\n", testCase.label, installMethodDebug(method), upgrade)
	}
	rendered.WriteString("=== package-manager commands ===\n")
	fmt.Fprintf(&rendered, "npm: %s\n", updateCommandText(npmUpgradeCommand(npmLatestRelease)))
	fmt.Fprintf(&rendered, "brew update: %s\n", updateCommandText(brewUpdateCommand()))
	fmt.Fprintf(&rendered, "brew upgrade: %s", updateCommandText(brewUpgradeCommand()))
	return rendered.String()
}

func updateTestAsset(name string) releaseAsset {
	return releaseAsset{Name: name, BrowserDownloadURL: "https://example.com/" + name}
}

func linuxX64() platform {
	return platform{osFamily: "linux", arch: "x86_64", rustTarget: "x86_64-unknown-linux-gnu"}
}

func macos(arch string) platform {
	return platform{osFamily: "macos", arch: arch, rustTarget: arch + "-apple-darwin"}
}

// updateTestRelease is a release carrying each named archive and its
// checksum sidecar. Rust: `release`.
func updateTestRelease(tag string, names ...string) gitHubRelease {
	release := gitHubRelease{TagName: tag}
	for _, name := range names {
		release.Assets = append(release.Assets, updateTestAsset(name), updateTestAsset(name+".sha256"))
	}
	return release
}

func selectedArchive(t *testing.T, release *gitHubRelease, host platform) string {
	t.Helper()
	asset, _, err := releaseArchive(release, releaseArchiveName(release.TagName, &host), &host)
	requireNoError(t, err)
	return asset.Name
}

func TestMacosUpdateSelectsTheRunningArchitectureEvenWithAUniversalAsset(t *testing.T) {
	// Releases still carrying a universal archive must not win over the
	// running architecture's own archive; the universal asset is only a
	// legacy worker-name fallback, not an update payload.
	release := updateTestRelease("v2.37.0",
		"brokk-mjolnir-v2.37.0-universal-apple-darwin.tar.gz",
		"brokk-mjolnir-v2.37.0-x86_64-apple-darwin.tar.gz",
		"brokk-mjolnir-v2.37.0-aarch64-apple-darwin.tar.gz",
	)
	if selected := selectedArchive(t, &release, macos("aarch64")); selected != "brokk-mjolnir-v2.37.0-aarch64-apple-darwin.tar.gz" {
		t.Fatalf("Apple silicon asset = %q", selected)
	}
	if selected := selectedArchive(t, &release, macos("x86_64")); selected != "brokk-mjolnir-v2.37.0-x86_64-apple-darwin.tar.gz" {
		t.Fatalf("Intel asset = %q", selected)
	}
}

// deployedRustUpdaterTakes is the rule every Rust updater from 2.0 to 3.0
// uses, and `install.sh`'s pattern: the first `brokk-mjolnir-*` asset
// ending in `-<triple>` and the platform's archive extension. 3.1.0 takes
// the asset of exactly that name.
func deployedRustUpdaterTakes(name string, host platform) bool {
	return strings.HasPrefix(name, "brokk-mjolnir-") && strings.HasSuffix(name, "-"+host.rustTarget+platformArchiveExt(&host))
}

func TestTheUpdaterTakesTheArchiveADeployedRustInstallTakes(t *testing.T) {
	// Releases keep the archive names the Rust releases had, so a Rust
	// install's next update is this build. On each of the five platforms the
	// updater must look for that same archive, and never for the copy a
	// release still carries under the name the 3.1.0 Go build looks for,
	// which GitHub may list first.
	release := updateTestRelease("v3.2.0",
		"brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz",
		"brokk-mjolnir-go-v3.2.0-linux-arm64.tar.gz",
		"brokk-mjolnir-v3.2.0-aarch64-apple-darwin.tar.gz",
		"brokk-mjolnir-v3.2.0-aarch64-unknown-linux-gnu.tar.gz",
		"brokk-mjolnir-v3.2.0-x86_64-apple-darwin.tar.gz",
		"brokk-mjolnir-v3.2.0-x86_64-pc-windows-msvc.zip",
		"brokk-mjolnir-v3.2.0-x86_64-unknown-linux-gnu.tar.gz",
	)
	windows := func(arch string) platform {
		return platform{osFamily: "windows", arch: arch, rustTarget: arch + "-pc-windows-msvc"}
	}
	for _, entry := range []struct {
		host    platform
		archive string
	}{
		{linuxX64(), "brokk-mjolnir-v3.2.0-x86_64-unknown-linux-gnu.tar.gz"},
		{platform{osFamily: "linux", arch: "aarch64", rustTarget: "aarch64-unknown-linux-gnu"}, "brokk-mjolnir-v3.2.0-aarch64-unknown-linux-gnu.tar.gz"},
		{macos("x86_64"), "brokk-mjolnir-v3.2.0-x86_64-apple-darwin.tar.gz"},
		{macos("aarch64"), "brokk-mjolnir-v3.2.0-aarch64-apple-darwin.tar.gz"},
		{windows("x86_64"), "brokk-mjolnir-v3.2.0-x86_64-pc-windows-msvc.zip"},
	} {
		if selected := selectedArchive(t, &release, entry.host); selected != entry.archive {
			t.Fatalf("archive for %s = %q, want %q", entry.host.rustTarget, selected, entry.archive)
		}
		index := slices.IndexFunc(release.Assets, func(asset releaseAsset) bool { return deployedRustUpdaterTakes(asset.Name, entry.host) })
		if index < 0 {
			t.Fatalf("a deployed Rust install finds no archive for %s", entry.host.rustTarget)
		}
		if deployed := release.Assets[index]; deployed.Name != entry.archive {
			t.Fatalf("a deployed Rust install would take %+v, not %q", deployed, entry.archive)
		}
	}

	// A newer release without the running platform's archive is a broken
	// release, reported as an error rather than taken for "nothing newer":
	// a 3.1.0 Go install that read it that way stayed on its version
	// silently.
	current := mustSemver(t, "3.1.0")
	host := linuxX64()
	broken := updateTestRelease("v3.2.0",
		"brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz",
		"brokk-mjolnir-v3.2.0-aarch64-unknown-linux-gnu.tar.gz",
	)
	_, _, err := updateInfoFromRelease(&broken, current, &host)
	if err == nil || !strings.Contains(err.Error(), "no mj archive found for target x86_64-unknown-linux-gnu; available assets: "+
		"brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz, brokk-mjolnir-v3.2.0-aarch64-unknown-linux-gnu.tar.gz") {
		t.Fatalf("a release without this platform's archive: %v", err)
	}
}

func TestReleaseNewerThanCurrentRequiresChecksumAsset(t *testing.T) {
	release := gitHubRelease{
		TagName: "v2.5.0",
		Assets:  []releaseAsset{updateTestAsset("brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz")},
	}
	host := linuxX64()
	_, _, err := updateInfoFromRelease(&release, mustSemver(t, "2.4.0"), &host)
	if err == nil {
		t.Fatal("a missing checksum was accepted")
	}
	if !strings.Contains(err.Error(), "missing required checksum asset brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz.sha256") {
		t.Fatal(err)
	}
}

func TestUpdatePromptAnswerRespectsTheDefaultAndDeclinesOnEOF(t *testing.T) {
	answer := func(text string, defaultYes bool) bool {
		t.Helper()
		accepted, err := readUpdateAnswer(bufio.NewReader(strings.NewReader(text)), defaultYes)
		requireNoError(t, err)
		return accepted
	}
	for _, defaultYes := range []bool{false, true} {
		if answer("", defaultYes) {
			t.Fatalf("EOF accepted with default %v", defaultYes)
		}
		if got := answer("\n", defaultYes); got != defaultYes {
			t.Fatalf("Enter = %v, want %v", got, defaultYes)
		}
		for _, yes := range []string{"y\n", "Y\n", "yes\n", "YES\n"} {
			if !answer(yes, defaultYes) {
				t.Fatalf("%q declined with default %v", yes, defaultYes)
			}
		}
		if answer("n\n", defaultYes) {
			t.Fatalf("n accepted with default %v", defaultYes)
		}
	}
}

func TestUpdatePromptWarnsAboutTheSSHDaemonAndDefaultsToNo(t *testing.T) {
	version := mustSemver(t, "2.5.0")
	method := InstallMethodDirect{}
	host := "dev@linuxbox"
	want := "mj 2.5.0 is available through GitHub Releases; current version is 2.4.0.\n" +
		"Your daemon runs over SSH on dev@linuxbox, which must also be updated to 2.5.0 to connect.\n" +
		"Upgrade this client now? [y/N] "
	if got := updatePrompt(version, method, "2.4.0", &host); got != want {
		t.Fatalf("SSH prompt = %q, want %q", got, want)
	}
	want = "mj 2.5.0 is available through GitHub Releases; current version is 2.4.0. Upgrade now? [Y/n] "
	if got := updatePrompt(version, method, "2.4.0", nil); got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
}

func TestNoticeOnlyUpdateNamesTheSSHDaemonAndRequiredVersion(t *testing.T) {
	version := mustSemver(t, "2.5.0")
	for _, method := range []InstallMethod{InstallMethodNpx{}} {
		local, ok := managedUpdateNotice(version, method, "2.4.0", nil)
		if !ok {
			t.Fatalf("%v has no notice", method)
		}
		host := "dev@linuxbox"
		remote, ok := managedUpdateNotice(version, method, "2.4.0", &host)
		if !ok {
			t.Fatalf("%v has no SSH notice", method)
		}
		if want := local + " (your SSH daemon on dev@linuxbox must also run 2.5.0)"; remote != want {
			t.Fatalf("SSH notice = %q, want %q", remote, want)
		}
	}
}

func TestGoldenMjUpdateOutput(t *testing.T) {
	version := mustSemver(t, "2.5.0")
	var output strings.Builder
	for _, entry := range []struct {
		label  string
		method InstallMethod
	}{
		{"Homebrew", InstallMethodHomebrew{}},
		{"npx", InstallMethodNpx{}},
	} {
		notice, ok := managedUpdateNotice(version, entry.method, "2.4.0", nil)
		if !ok {
			t.Fatalf("%s has no update notice", entry.label)
		}
		fmt.Fprintf(&output, "=== %s update notice (stdout) ===\n%s\n\n", entry.label, notice)
	}
	core.AssertGolden(t, "testdata", "mj-update-output", strings.TrimSuffix(output.String(), "\n"))
}

func TestManagedRestartRetargetsHomebrewToItsWrapper(t *testing.T) {
	// npm must save its installation path before the old bundle is removed.
	// Homebrew must re-resolve the wrapper or the
	// restart would relaunch the old Cellar version.
	exe := "/opt/homebrew/Cellar/mjolnir/2.4.0/libexec/mj"
	target, err := managedRestartTarget(InstallMethodNpm{}, exe)
	requireNoError(t, err)
	if target != (restartTargetSameExe{value: exe}) {
		t.Fatalf("npm target = %v", target)
	}
	target, err = managedRestartTarget(InstallMethodHomebrew{}, exe)
	requireNoError(t, err)
	if target != (restartTargetWrapper{}) {
		t.Fatalf("Homebrew target = %v", target)
	}
	if _, err := managedRestartTarget(InstallMethodNpx{}, exe); err == nil {
		t.Fatal("npx has a delegated upgrade")
	}
}

func TestNpmUpgradeRestartsAfterTheRunningPackageIsRemoved(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake npm and the copied test binary need Linux")
	}
	const fixtureEnv = "MJ_UPDATE_RESTART_FIXTURE"
	if _, fixture := os.LookupEnv(fixtureEnv); fixture {
		target, err := runManagedUpgrade(InstallMethodNpm{}, npmLatestRelease, os.Stdout)
		if err != nil {
			t.Fatalf("fake npm upgrade: %v", err)
		}
		err = restartCurrentProcess(target)
		t.Fatalf("exec does not return on success: %v", err)
	}

	// Copy in a separate process so concurrent forks of the test process cannot
	// inherit a writable descriptor and leave the executable busy at exec.
	// The copy also keeps package removal from changing the shared test inode.
	binary, err := os.Executable()
	requireNoError(t, err)
	root := t.TempDir()
	packageBin := filepath.Join(root, "package/bin")
	managerBin := filepath.Join(root, "manager")
	requireNoError(t, os.MkdirAll(packageBin, 0o777))
	requireNoError(t, os.Mkdir(managerBin, 0o777))
	executable := filepath.Join(packageBin, "mj")
	output, err := core.RunWithInput(exec.Command("cp", binary, executable), nil)
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}
	replacement := filepath.Join(root, "replacement")
	requireNoError(t, os.WriteFile(replacement, []byte("#!/bin/sh\necho UPDATED_MJ_RESTARTED\n"), 0o666))
	// `npm` and `replacement` are only ever read: the fake npm script is run
	// through the shared dispatcher, and `replacement` is copied by that
	// script before anything execs the copy.
	core.InstallFakeCommand(managerBin, "npm", `#!/bin/sh
set -eu
mv "$MJ_UPDATE_RESTART_FIXTURE/package" "$MJ_UPDATE_RESTART_FIXTURE/retired"
mkdir -p "$MJ_UPDATE_RESTART_FIXTURE/package/bin"
cp "$MJ_UPDATE_RESTART_FIXTURE/replacement" "$MJ_UPDATE_RESTART_FIXTURE/package/bin/mj"
rm "$MJ_UPDATE_RESTART_FIXTURE/retired/bin/mj"
`)
	requireNoError(t, os.Chmod(replacement, 0o755))
	paths := []string{managerBin}
	paths = append(paths, filepath.SplitList(os.Getenv("PATH"))...)
	child := exec.Command(executable, "-test.run=^TestNpmUpgradeRestartsAfterTheRunningPackageIsRemoved$", "-test.v")
	child.Env = append(os.Environ(), targets.IsolatedTestChildEnv+"=1", fixtureEnv+"="+root, "PATH="+strings.Join(paths, string(os.PathListSeparator)))
	output, err = core.RunWithInput(child, nil)
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}
	if !strings.Contains(string(output.Stdout), "UPDATED_MJ_RESTARTED") {
		t.Fatalf("the restarted program did not run: stdout %q, stderr %q", output.Stdout, output.Stderr)
	}
}

type releaseEntry struct {
	name     string
	contents []byte
}

func releaseTar(t *testing.T, entries []releaseEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed, err := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	requireNoError(t, err)
	archive := tar.NewWriter(compressed)
	for _, entry := range entries {
		requireNoError(t, archive.WriteHeader(&tar.Header{
			Name:     entry.name,
			Mode:     0o755,
			Size:     int64(len(entry.contents)),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatGNU,
		}))
		_, err := archive.Write(entry.contents)
		requireNoError(t, err)
	}
	requireNoError(t, archive.Close())
	requireNoError(t, compressed.Close())
	return buffer.Bytes()
}

func releaseZip(t *testing.T, entries []releaseEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for _, entry := range entries {
		file, err := archive.Create(entry.name)
		requireNoError(t, err)
		_, err = file.Write(entry.contents)
		requireNoError(t, err)
	}
	requireNoError(t, archive.Close())
	return buffer.Bytes()
}

func directoryEntryCount(t *testing.T, directory string) int {
	t.Helper()
	entries, err := os.ReadDir(directory)
	requireNoError(t, err)
	return len(entries)
}

func TestReleaseUpgradeReplacesEveryPackagedBinaryAndPreservesUnrelatedFiles(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "custom-mj-name")
	requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("user notes"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(root, "mj-desktop"), []byte("legacy desktop"), 0o666))
	newBinary := bytes.Repeat([]byte{'n'}, 128*1024)
	var entries []releaseEntry
	for _, name := range []string{
		"release/mj",
		"release/mj-voice-worker",
		"release/mj-worker",
		"release/mj-worker-x86_64-unknown-linux-musl",
		"release/mj-worker-aarch64-unknown-linux-musl",
	} {
		entries = append(entries, releaseEntry{name, newBinary})
	}
	for _, entry := range entries[1:] {
		requireNoError(t, os.WriteFile(filepath.Join(root, filepath.Base(entry.name)), []byte("old helper"), 0o666))
	}
	archiveEntries := append(slices.Clone(entries), releaseEntry{"release/README.md", []byte("release notes")})
	archive := releaseTar(t, archiveEntries)
	installed, err := installReleaseArchive(t.Context(), executable, "release.tar.gz", archive)
	requireNoError(t, err)
	requireFileText(t, filepath.Join(root, "mj-desktop"), "legacy desktop")
	resolved, err := core.Canonicalize(executable)
	requireNoError(t, err)
	if installed != resolved {
		t.Fatalf("installed = %q, want %q", installed, resolved)
	}
	if got, err := os.ReadFile(executable); err != nil || !bytes.Equal(got, newBinary) {
		t.Fatalf("controller = %d bytes, %v", len(got), err)
	}
	for _, entry := range entries[1:] {
		helper := filepath.Join(root, filepath.Base(entry.name))
		if got, err := os.ReadFile(helper); err != nil || !bytes.Equal(got, newBinary) {
			t.Fatalf("%s = %d bytes, %v", helper, len(got), err)
		}
		if runtime.GOOS != "windows" {
			metadata, err := os.Stat(helper)
			requireNoError(t, err)
			if mode := metadata.Mode().Perm(); mode != 0o755 {
				t.Fatalf("%s mode = %o, want 755", helper, mode)
			}
		}
	}
	requireFileText(t, filepath.Join(root, "README.md"), "user notes")
	if got := directoryEntryCount(t, root); got != len(entries)+3 {
		t.Fatalf("directory entries = %d, want %d", got, len(entries)+3)
	}
}

func TestMalformedReleaseLeavesInstalledBinariesUnchanged(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, windowsBinName)
	worker := filepath.Join(root, "mj-worker")
	for _, variant := range []struct {
		archiveName string
		controller  string
		archive     func(*testing.T, []releaseEntry) []byte
	}{
		{"release.tar.gz", binName, releaseTar},
		{"release.zip", windowsBinName, releaseZip},
	} {
		duplicate := "other/" + variant.controller
		for _, entries := range [][]releaseEntry{
			{{variant.controller, []byte("new controller")}, {"mj-worker", []byte{}}},
			{{variant.controller, []byte("new controller")}, {duplicate, []byte("duplicate")}},
			{{"mj-worker", []byte("new worker")}},
		} {
			requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
			requireNoError(t, os.WriteFile(worker, []byte("old worker"), 0o666))
			if _, err := installReleaseArchive(t.Context(), executable, variant.archiveName, variant.archive(t, entries)); err == nil {
				t.Fatalf("%s %v was installed", variant.archiveName, entries)
			}
			requireFileText(t, executable, "old controller")
			requireFileText(t, worker, "old worker")
			if got := directoryEntryCount(t, root); got != 3 {
				t.Fatalf("directory entries = %d, want 3", got)
			}
		}
	}
}

func TestReleaseUpgradeAllowsRetiredCompanions(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "mj")
	requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
	archive := releaseTar(t, []releaseEntry{{"mj", []byte("new controller")}})
	if _, err := installReleaseArchive(t.Context(), executable, "release.tar.gz", archive); err != nil {
		t.Fatalf("main-only release: %v", err)
	}
	requireFileText(t, executable, "new controller")
}

func TestZipReleaseReplacesApplicationBinariesAndSweepsOnlyReplacedFiles(t *testing.T) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	x64 := fakeUpdateExecutable(t, filepath.Join(root, "mj-worker-x86_64-unknown-linux-musl"))
	arm64 := filepath.Join(root, "mj-worker-aarch64-unknown-linux-musl")
	stale := fakeUpdateExecutable(t, filepath.Join(root, ".mj-replaced-mj.exe-stale"))
	directory := filepath.Join(root, ".mj-replaced-directory")
	requireNoError(t, os.Mkdir(directory, 0o777))
	link := filepath.Join(root, ".mj-replaced-link")
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Symlink(stale, link))
	}
	entries := []releaseEntry{
		{"release/mj.exe", []byte("new controller")},
		{"release/mj-worker-x86_64-unknown-linux-musl", []byte("new x64 worker")},
		{"release/mj-worker-aarch64-unknown-linux-musl", []byte("new ARM64 worker")},
		{"release/LICENSE", []byte("release license")},
	}
	installed, err := installReleaseArchive(t.Context(), executable, "release.zip", releaseZip(t, entries))
	requireNoError(t, err)
	resolved, err := core.Canonicalize(executable)
	requireNoError(t, err)
	if installed != resolved {
		t.Fatalf("installed = %q, want %q", installed, resolved)
	}
	for index, path := range []string{executable, x64, arm64} {
		requireFileText(t, path, string(entries[index].contents))
	}
	if _, err := os.Lstat(filepath.Join(root, "LICENSE")); err == nil {
		t.Fatal("a file that is not an application binary was installed")
	}
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("the stale replaced file was not swept")
	}
	requireDirectory(t, directory)
	if runtime.GOOS != "windows" {
		if metadata, err := os.Lstat(link); err != nil || metadata.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("the replaced-prefix symlink was swept: %v", err)
		}
	}
}

func TestReleaseUpgradeWaitsForInstallationLockBeforeSweepingOrReplacingFiles(t *testing.T) {
	// The holder has the file open for writing. The update may not write to a
	// file that is 0444, as with one that another user created (#2516). It
	// leaves one that is 0600 readable for the next user.
	for _, mode := range []fs.FileMode{0o600, 0o444} {
		t.Run(mode.String(), func(t *testing.T) { requireReleaseUpgradeWaitsForLock(t, mode) })
	}
}

func requireReleaseUpgradeWaitsForLock(t *testing.T, mode fs.FileMode) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	worker := fakeUpdateExecutable(t, filepath.Join(root, "mj-worker-x86_64-unknown-linux-musl"))
	aside := fakeUpdateExecutable(t, filepath.Join(root, ".mj-replaced-mj-worker-old"))
	// The owner's, as far as the waiting update can know.
	staging := filepath.Join(root, ".mj-self-update-owner")
	requireNoError(t, os.Mkdir(staging, 0o700))
	lockPath := filepath.Join(root, ".mj-self-update.lock")
	owner, err := core.AcquireFileLockBlocking(lockPath)
	requireNoError(t, err)
	requireNoError(t, os.Chmod(lockPath, mode))
	archive := releaseZip(t, []releaseEntry{
		{"mj.exe", []byte("new controller")},
		{"mj-worker-x86_64-unknown-linux-musl", []byte("new worker")},
	})
	started := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		close(started)
		_, err := installReleaseArchive(t.Context(), executable, "release.zip", archive)
		finished <- err
	}()
	<-started
	premature := false
	var prematureResult error
	select {
	case prematureResult = <-finished:
		premature = true
	case <-time.After(100 * time.Millisecond):
	}
	oldExecutable, oldExecutableErr := os.ReadFile(executable)
	oldWorker, oldWorkerErr := os.ReadFile(worker)
	oldAside, oldAsideErr := os.ReadFile(aside)
	_, stagingErr := os.Stat(staging)
	requireNoError(t, owner.Release())
	var result error
	if !premature {
		select {
		case result = <-finished:
		case <-time.After(30 * time.Second):
			t.Fatal("the installation never finished after the lock was released")
		}
	}

	if premature {
		t.Fatalf("the installation finished while another updater held the lock (result %v)", prematureResult)
	}
	requireNoError(t, oldExecutableErr)
	requireNoError(t, oldWorkerErr)
	requireNoError(t, oldAsideErr)
	requireNoError(t, stagingErr)
	for name, got := range map[string][]byte{"controller": oldExecutable, "worker": oldWorker, "aside": oldAside} {
		if string(got) != "test executable" {
			t.Fatalf("the %s changed while the lock was held: %q", name, got)
		}
	}
	requireNoError(t, result)
	requireFileText(t, executable, "new controller")
	requireFileText(t, worker, "new worker")
	requirePathAbsent(t, aside)
	requirePathAbsent(t, staging)
	metadata, err := os.Stat(lockPath)
	requireNoError(t, err)
	if !metadata.Mode().IsRegular() || metadata.Mode()&0o444 != 0o444 {
		t.Fatalf("the lock file is %s", metadata.Mode())
	}
}

// #2456: a killed update left its unpacked release beside mj for good.
func TestReleaseUpgradeRemovesWhatAKilledUpdateUnpacked(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, "mj"))
	aside := fakeUpdateExecutable(t, filepath.Join(root, ".mj-replaced-mj-worker-old"))
	kept := fakeUpdateExecutable(t, filepath.Join(outside, "mj"))
	stale := filepath.Join(root, ".mj-self-update-123")
	requireNoError(t, os.Mkdir(stale, 0o700))
	fakeUpdateExecutable(t, filepath.Join(stale, "mj-worker"))
	link := filepath.Join(root, ".mj-self-update-link")
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Symlink(outside, link))
		requireNoError(t, os.Symlink(outside, filepath.Join(stale, "link")))
	}

	// It goes even when this update fails, unlike a file an update could not
	// put back.
	archive := releaseTar(t, []releaseEntry{{"mj-worker", []byte("new worker")}})
	if _, err := installReleaseArchive(t.Context(), executable, "release.tar.gz", archive); err == nil {
		t.Fatal("a release without mj was installed")
	}
	requirePathAbsent(t, stale)
	requireFileText(t, aside, "test executable")
	requireFileText(t, kept, "test executable")
	if runtime.GOOS != "windows" {
		if metadata, err := os.Lstat(link); err != nil || metadata.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("a symbolic link was swept: %v", err)
		}
	}
}

func TestRenameAsideRestoresTheOldFileAfterFailedPromotion(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, windowsBinName)
	staged := filepath.Join(root, "missing-stage")
	requireNoError(t, os.WriteFile(executable, []byte("old executable"), 0o666))

	_, err := replaceInstalledFileRenameAside(staged, executable, os.Rename)
	if err == nil {
		t.Fatal("a missing staged binary was promoted")
	}
	if got := core.ErrorChain(err)[0]; got != "promote staged binary" {
		t.Fatalf("error = %q, want %q", got, "promote staged binary")
	}
	requireFileText(t, executable, "old executable")
	if got := directoryEntryCount(t, root); got != 1 {
		t.Fatalf("directory entries = %d, want 1", got)
	}

	requireNoError(t, os.WriteFile(staged, []byte("new executable"), 0o666))
	aside, err := replaceInstalledFileRenameAside(staged, executable, os.Rename)
	requireNoError(t, err)
	requireFileText(t, executable, "new executable")
	requireFileText(t, aside, "old executable")
}

// Hard-won: #2389: an update that failed part way left new workers beside the old mj.
func TestReleaseUpgradeThatCannotReplaceEveryFileRestoresThemAll(t *testing.T) {
	names := []string{"mj-voice-worker", "mj-worker", "mj-worker-x86_64-unknown-linux-musl", "mj"}
	var entries []releaseEntry
	for _, name := range names {
		entries = append(entries, releaseEntry{"release/" + name, []byte("new " + name)})
	}
	archive := releaseTar(t, entries)
	for _, refused := range []string{"mj-worker-x86_64-unknown-linux-musl", "mj"} {
		t.Run(refused, func(t *testing.T) {
			root := t.TempDir()
			// This install has no voice helper: the release adds it.
			for _, name := range names[1:] {
				path := filepath.Join(root, name)
				if name == refused {
					// No system replaces a directory with a file.
					requireNoError(t, os.Mkdir(path, 0o777))
					continue
				}
				requireNoError(t, os.WriteFile(path, []byte("old "+name), 0o666))
			}
			if _, err := installReleaseArchive(t.Context(), filepath.Join(root, "mj"), "release.tar.gz", archive); err == nil {
				t.Fatal("a directory was replaced")
			}
			for _, name := range names[1:] {
				if name != refused {
					requireFileText(t, filepath.Join(root, name), "old "+name)
				}
			}
			requireDirectory(t, filepath.Join(root, refused))
			// The three that were there and the lock file.
			if got := directoryEntryCount(t, root); got != 4 {
				t.Fatalf("directory entries = %d, want 4", got)
			}
		})
	}
}

func TestReleaseUpgradeNamesTheFilesItCannotRestoreAndRestoresTheRest(t *testing.T) {
	root, staging := t.TempDir(), t.TempDir()
	var files []stagedFile
	for _, name := range []string{"mj-voice-worker", "mj-worker", "mj"} {
		file := stagedFile{staged: filepath.Join(staging, name), target: filepath.Join(root, name)}
		requireNoError(t, os.WriteFile(file.staged, []byte("new"), 0o666))
		requireNoError(t, os.WriteFile(file.target, []byte("old"), 0o666))
		files = append(files, file)
	}
	voice, worker, controller := files[0].target, files[1].target, files[2].target
	full := errors.New("the disk is full")
	workerMoves := 0
	err := replaceInstalledFiles(t.Context(), files, func(from, to string) error {
		if to == worker {
			// The first is the update, the second puts the old one back.
			if workerMoves++; workerMoves == 2 {
				return errors.New("restore refused")
			}
		}
		if to == controller && from == files[2].staged {
			return full
		}
		return os.Rename(from, to)
	})
	if !errors.Is(err, full) {
		t.Fatalf("error = %v, want the first failure", err)
	}
	for _, want := range []string{"could not restore " + worker + ": ", "restore refused", "run `mj update` again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q in it", err, want)
		}
	}
	if strings.Contains(err.Error(), voice) {
		t.Errorf("error = %q, which names a file that was restored", err)
	}
	requireFileText(t, voice, "old")
	requireFileText(t, controller, "old")
	requireOldWorkerKept := func() {
		t.Helper()
		kept, globErr := filepath.Glob(filepath.Join(root, replacedPrefix+"mj-worker-*"))
		requireNoError(t, globErr)
		if !slices.ContainsFunc(kept, func(path string) bool {
			contents, readErr := os.ReadFile(path)
			return readErr == nil && string(contents) == "old"
		}) {
			t.Fatalf("the old worker is gone; kept %v", kept)
		}
	}
	requireOldWorkerKept()

	// Updating again and failing again must not remove the only copy of it.
	refused := filepath.Join(root, "mj-worker-x86_64-unknown-linux-musl")
	requireNoError(t, os.Mkdir(refused, 0o777))
	archive := releaseTar(t, []releaseEntry{
		{"mj", []byte("new")}, {"mj-worker", []byte("new")}, {filepath.Base(refused), []byte("new")},
	})
	if _, err := installReleaseArchive(t.Context(), controller, "release.tar.gz", archive); err == nil {
		t.Fatal("a directory was replaced")
	}
	requireOldWorkerKept()

	// An update that succeeds removes it.
	requireNoError(t, os.Remove(refused))
	_, err = installReleaseArchive(t.Context(), controller, "release.tar.gz", archive)
	requireNoError(t, err)
	leftovers, err := filepath.Glob(filepath.Join(root, replacedPrefix+"*"))
	requireNoError(t, err)
	if len(leftovers) != 0 {
		t.Fatalf("leftovers after a successful update: %v", leftovers)
	}
}

// cancelledAfterLock is a context cancelled once the update has asked it, which
// it first does when it takes the installation lock.
type cancelledAfterLock struct {
	context.Context
	asked bool
}

func (c *cancelledAfterLock) Err() error {
	if c.asked {
		return context.Canceled
	}
	c.asked = true
	return nil
}

func TestReleaseUpgradeCancelledWhileStagingLeavesEveryInstalledBinary(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "mj")
	worker := filepath.Join(root, "mj-worker")
	requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
	requireNoError(t, os.WriteFile(worker, []byte("old worker"), 0o666))
	archive := releaseTar(t, []releaseEntry{{"mj", []byte("new controller")}, {"mj-worker", []byte("new worker")}})
	ctx := &cancelledAfterLock{Context: t.Context()}
	if _, err := installReleaseArchive(ctx, executable, "release.tar.gz", archive); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancelled", err)
	}
	requireFileText(t, executable, "old controller")
	requireFileText(t, worker, "old worker")
	// The two binaries and the lock file: the staged files are gone.
	if got := directoryEntryCount(t, root); got != 3 {
		t.Fatalf("directory entries = %d, want 3", got)
	}
}

type updateRoute struct {
	prefix string
	body   string
}

// serveUpdateSources serves canned bodies per path prefix from a loopback port
// and returns sources pointed at it, so channel fetches never leave the
// machine.
func serveUpdateSources(t *testing.T, routes []updateRoute) updateSources {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireNoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			socket, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Errorf("accept a loopback update request: %v", err)
				}
				return
			}
			buffer := make([]byte, 4096)
			read, _ := socket.Read(buffer)
			fields := strings.Fields(string(buffer[:read]))
			path := ""
			if len(fields) > 1 {
				path = fields[1]
			}
			status, body := "404 Not Found", ""
			for _, route := range routes {
				if strings.HasPrefix(path, route.prefix) {
					status, body = "200 OK", route.body
					break
				}
			}
			_, _ = fmt.Fprintf(socket, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(body), body)
			_ = socket.Close()
		}
	}()
	base := "http://" + listener.Addr().String()
	return updateSources{
		latestRelease:   base + "/release",
		npmLatest:       base + "/npm",
		homebrewFormula: base + "/formula",
	}
}

func TestNpmRegistryUpdateIsOfferedWhenNewer(t *testing.T) {
	sources := serveUpdateSources(t, []updateRoute{{"/npm", `{"version":"9.9.9"}`}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{})
	requireNoError(t, err)

	if update != (availableUpdateManaged{version: mustSemver(t, "9.9.9"), method: InstallMethodNpm{}}) {
		t.Fatalf("update = %v", update)
	}
}

func TestUpToDateChannelOffersNothing(t *testing.T) {
	sources := serveUpdateSources(t, []updateRoute{{"/npm", `{"version":"0.0.1"}`}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{})
	requireNoError(t, err)

	if update != nil {
		t.Fatalf("update = %v, want none", update)
	}
}

func TestHomebrewFormulaUpdateIsOfferedWhenNewer(t *testing.T) {
	formula := "class Mjolnir < Formula\n  version \"9.9.9\"\nend\n"
	sources := serveUpdateSources(t, []updateRoute{{"/formula", formula}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodHomebrew{})
	requireNoError(t, err)

	if update != (availableUpdateManaged{version: mustSemver(t, "9.9.9"), method: InstallMethodHomebrew{}}) {
		t.Fatalf("update = %v", update)
	}
}

func TestGithubTokenIsOfferedOnlyToTheGithubAPIOverHTTPS(t *testing.T) {
	if !isGithubAPIURL(latestReleaseURL) {
		t.Fatalf("%s must receive a GitHub token", latestReleaseURL)
	}
	for _, url := range []string{
		"http://api.github.com/repos/BrokkAi/mjolnir/releases/latest",
		"https://api.github.com.example.net/repos/BrokkAi/mjolnir/releases/latest",
		"https://api.github.com@example.net/releases/latest",
		homebrewFormulaURL,
		npmLatestURL,
	} {
		if isGithubAPIURL(url) {
			t.Fatalf("%s must not receive a GitHub token", url)
		}
	}
}

func TestFailedChannelFetchIsReportedAsAnError(t *testing.T) {
	// No route matches /npm, so the stub answers 404.
	sources := serveUpdateSources(t, []updateRoute{{"/formula", "unused"}})

	_, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{})
	if err == nil {
		t.Fatal("a 404 did not fail the check")
	}
	if !strings.Contains(strings.Join(core.ErrorChain(err), ": "), "404") {
		t.Fatalf("error %q does not name the 404", err)
	}
}

func TestDirectInstallsReadTheReleaseEndpoint(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the release fixture names the linux x86_64 archive")
	}

	release := `{"tag_name":"v9.9.9","assets":[` +
		`{"name":"brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz",` +
		`"browser_download_url":"https://example.com/mj.tar.gz"},` +
		`{"name":"brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz.sha256",` +
		`"browser_download_url":"https://example.com/mj.tar.gz.sha256"}]}`
	sources := serveUpdateSources(t, []updateRoute{{"/release", release}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodDirect{})
	requireNoError(t, err)
	if update == nil {
		t.Fatal("no newer release")
	}

	direct, ok := update.(availableUpdateDirect)
	if !ok {
		t.Fatalf("expected a direct update, got %v", update)
	}
	info := direct.value
	if info.version != mustSemver(t, "9.9.9") {
		t.Fatalf("version = %v", info.version)
	}
	if info.tag != "v9.9.9" {
		t.Fatalf("tag = %q", info.tag)
	}
	if info.asset.Name != "brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz" {
		t.Fatalf("asset = %q", info.asset.Name)
	}
	if info.checksumAsset.Name != "brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz.sha256" {
		t.Fatalf("checksum asset = %q", info.checksumAsset.Name)
	}
}

// `mj update` is the update for a caller with no terminal, such as a
// script: the release's archive is installed without a question, the process is
// not restarted, and what the download prints goes where the caller says, so
// standard output is left for its report.
func TestUpdateNowInstallsTheLatestReleaseWithoutAskingOrRestarting(t *testing.T) {
	hostPlatform, err := currentPlatform()
	requireNoError(t, err)
	archiveName := releaseArchiveName("v9.9.9", &hostPlatform)
	executableName := binName
	if hostPlatform.osFamily == "windows" {
		executableName = windowsBinName
	}
	// Larger than a pipe buffer.
	newBinary := bytes.Repeat([]byte{'n'}, 128*1024)
	entries := []releaseEntry{{"release/" + executableName, newBinary}}
	archive := releaseTar(t, entries)
	if strings.HasSuffix(archiveName, ".zip") {
		archive = releaseZip(t, entries)
	}
	latest := "v9.9.9"
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/release":
			_, _ = fmt.Fprintf(response, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":%q},{"name":%q,"browser_download_url":%q}]}`,
				latest, archiveName, server.URL+"/archive", archiveName+".sha256", server.URL+"/checksum")
		case "/archive":
			_, _ = response.Write(archive)
		case "/checksum":
			_, _ = fmt.Fprintf(response, "%s  %s\n", sha256Hex(archive), archiveName)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)
	sources := updateSources{latestRelease: server.URL + "/release"}
	root := t.TempDir()
	executable := filepath.Join(root, executableName)
	requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
	progress, err := os.Create(filepath.Join(t.TempDir(), "progress"))
	requireNoError(t, err)
	t.Cleanup(func() { _ = progress.Close() })

	outcome, err := updateNow(context.Background(), &sources, InstallMethodDirect{}, nil, executable, progress)
	requireNoError(t, err)
	if outcome != (UpdateOutcomeUpdated{Latest: "9.9.9"}) {
		t.Fatalf("outcome = %#v", outcome)
	}
	if got, err := os.ReadFile(executable); err != nil || !bytes.Equal(got, newBinary) {
		t.Fatalf("controller = %d bytes, %v", len(got), err)
	}
	requireFileText(t, progress.Name(), "mj: downloading v9.9.9 ("+archiveName+")\n")

	// A release that is not ahead of this build changes nothing.
	latest = "v0.0.1"
	requireNoError(t, os.WriteFile(executable, []byte("current controller"), 0o666))
	outcome, err = updateNow(context.Background(), &sources, InstallMethodDirect{}, nil, executable, progress)
	requireNoError(t, err)
	if outcome != (UpdateOutcomeUpToDate{}) {
		t.Fatalf("outcome = %#v", outcome)
	}
	requireFileText(t, executable, "current controller")
}

// The desktop app runs `mj update --to <its own version>` when it starts, so
// that `mj` moves with the app and not past it. Each channel offers a later
// release here than the one asked for.
func TestUpdateNowInstallsTheNamedReleaseAndNoOther(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake npm is a shell script")
	}
	hostPlatform, err := currentPlatform()
	requireNoError(t, err)
	archiveName := releaseArchiveName("v8.0.0", &hostPlatform)
	archive := releaseTar(t, []releaseEntry{{"release/" + binName, []byte("named release")}})
	var requested []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requested = append(requested, request.URL.Path)
		switch request.URL.Path {
		case "/tags/v8.0.0":
			_, _ = fmt.Fprintf(response, `{"tag_name":"v8.0.0","assets":[{"name":%q,"browser_download_url":%q},{"name":%q,"browser_download_url":%q}]}`,
				archiveName, server.URL+"/archive", archiveName+".sha256", server.URL+"/checksum")
		case "/archive":
			_, _ = response.Write(archive)
		case "/checksum":
			_, _ = fmt.Fprintf(response, "%s  %s\n", sha256Hex(archive), archiveName)
		case "/npm/8.0.0":
			_, _ = fmt.Fprint(response, `{"version":"8.0.0"}`)
		case "/formula":
			_, _ = fmt.Fprint(response, "class Mjolnir < Formula\n  version \"9.9.9\"\nend\n")
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)
	sources := updateSources{
		latestRelease:   server.URL + "/latest",
		taggedRelease:   server.URL + "/tags/",
		npmLatest:       server.URL + "/npm/latest",
		npmVersion:      server.URL + "/npm/",
		homebrewFormula: server.URL + "/formula",
	}
	executable := filepath.Join(t.TempDir(), binName)
	requireNoError(t, os.WriteFile(executable, []byte("old controller"), 0o666))
	managers := t.TempDir()
	npmArguments := filepath.Join(managers, "npm-arguments")
	core.InstallFakeCommand(managers, "npm", "#!/bin/sh\nprintf '%s\\n' \"$*\" >\"$MJ_TEST_NPM_ARGUMENTS\"\n")
	core.InstallFakeCommand(managers, "brew", "#!/bin/sh\necho 'brew must not run' >&2\nexit 1\n")
	t.Setenv("MJ_TEST_NPM_ARGUMENTS", npmArguments)
	t.Setenv("PATH", managers+string(os.PathListSeparator)+os.Getenv("PATH"))
	progress, err := os.Create(filepath.Join(t.TempDir(), "progress"))
	requireNoError(t, err)
	t.Cleanup(func() { _ = progress.Close() })
	update := func(method InstallMethod, release string) (UpdateOutcome, error) {
		target := mustSemver(t, release)
		return updateNow(context.Background(), &sources, method, &target, executable, progress)
	}

	// A release that is not ahead of this build costs no request: the app asks
	// at every start.
	for _, release := range []string{"0.0.1", core.PackageVersion} {
		outcome, err := update(InstallMethodDirect{}, release)
		requireNoError(t, err)
		if outcome != (UpdateOutcomeUpToDate{}) || len(requested) != 0 {
			t.Fatalf("%s: outcome = %#v after requests %q", release, outcome, requested)
		}
	}
	for _, testCase := range []struct {
		method InstallMethod
		want   UpdateOutcome
	}{
		{InstallMethodDirect{}, UpdateOutcomeUpdated{Latest: "8.0.0"}},
		{InstallMethodNpm{}, UpdateOutcomeUpdated{Latest: "8.0.0"}},
		{InstallMethodNpx{}, UpdateOutcomeManual{Latest: "8.0.0", Command: "npx -y @brokkai/mjolnir@8.0.0"}},
		// The formula is at a later release, which nobody asked for.
		{InstallMethodHomebrew{}, UpdateOutcomeManual{Latest: "9.9.9", Command: "brew upgrade --formula brokkai/tap/mjolnir"}},
	} {
		outcome, err := update(testCase.method, "8.0.0")
		requireNoError(t, err)
		if outcome != testCase.want {
			t.Fatalf("%s: outcome = %#v, want %#v", installMethodDebug(testCase.method), outcome, testCase.want)
		}
	}
	requireFileText(t, executable, "named release")
	requireFileText(t, npmArguments, "install -g @brokkai/mjolnir@8.0.0\n")

	// A release the channel does not have yet is reported, not skipped.
	if _, err := update(InstallMethodNpm{}, "8.0.1"); err == nil || !strings.Contains(strings.Join(core.ErrorChain(err), ": "), "404") {
		t.Fatalf("npm without the release: %v", err)
	}
}
