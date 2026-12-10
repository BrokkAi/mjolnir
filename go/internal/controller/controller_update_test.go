// Port of mj-controller/src/controller/update/tests.rs.

package controller

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

func TestGoldenInstallMethodDetectionUsesCargoAndPackageManagerFormats(t *testing.T) {
	for _, suffix := range []string{"", ".exe"} {
		rendered := renderInstallMethodDetection(t, suffix)
		core.AssertGolden(t, "testdata", "install-method-detection", rendered)
	}
}

func renderInstallMethodDetection(t *testing.T, suffix string) string {
	t.Helper()
	root := t.TempDir()
	version := core.PackageVersion
	mj := "mj" + suffix
	voiceWorker := "mj-voice-worker" + suffix
	source := fmt.Sprintf("brokk-mjolnir %s (registry+https://github.com/rust-lang/crates.io-index)", version)
	voiceSource := fmt.Sprintf("brokk-mj-voice-worker %s (registry+https://github.com/rust-lang/crates.io-index)", version)

	// Cargo's documented v1 install record shape, as written to .crates2.json.
	cargoJSON := filepath.Join(root, "cargo-json")
	requireNoError(t, os.MkdirAll(filepath.Join(cargoJSON, "bin"), 0o777))
	record, err := json.Marshal(map[string]any{
		"v1": 1,
		"installs": map[string]any{
			source:      map[string]any{"version": version, "bins": []string{mj}, "features": []string{}},
			voiceSource: map[string]any{"version": version, "bins": []string{voiceWorker}, "features": []string{}},
		},
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(cargoJSON, ".crates2.json"), record, 0o666))
	cargoJSONExe := fakeUpdateExecutable(t, filepath.Join(cargoJSON, "bin", mj))

	// Cargo's compatibility v1 TOML install record, including a stale version
	// that must not be mistaken for the executable at the current version.
	cargoTOML := filepath.Join(root, "cargo-toml")
	requireNoError(t, os.MkdirAll(filepath.Join(cargoTOML, "bin"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(cargoTOML, ".crates.toml"), []byte(fmt.Sprintf(
		"[v1]\n\"%s\" = [\"%s\"]\n\"%s\" = [\"%s\"]\n\"brokk-mjolnir 0.0.1 (registry+https://github.com/rust-lang/crates.io-index)\" = [\"%s\"]\n",
		source, mj, voiceSource, voiceWorker, mj)), 0o666))
	cargoTOMLExe := fakeUpdateExecutable(t, filepath.Join(cargoTOML, "bin", mj))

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
		{"Cargo .crates2.json", cargoJSONExe, variables()},
		{"Cargo .crates.toml", cargoTOMLExe, variables()},
		{"unrecorded executable", directExe, variables()},
	}

	var rendered strings.Builder
	for _, testCase := range cases {
		environment := testCase.environment
		method := installMethodDetect(func(name string) (string, bool) {
			value, ok := environment[name]
			return value, ok
		}, &testCase.executable)
		upgrade, ok := installMethodUpdateCommand(method)
		if !ok {
			upgrade = "(none)"
		}
		fmt.Fprintf(&rendered, "=== %s ===\nmethod: %s\nupgrade: %s\n\n", testCase.label, installMethodDebug(method), upgrade)
	}
	rendered.WriteString("=== package-manager commands ===\n")
	fmt.Fprintf(&rendered, "npm: %s\n", updateCommandText(npmUpgradeCommand()))
	fmt.Fprintf(&rendered, "brew update: %s\n", updateCommandText(brewUpdateCommand()))
	fmt.Fprintf(&rendered, "brew upgrade: %s", updateCommandText(brewUpgradeCommand()))
	return rendered.String()
}

func TestCargoIndexUsesLatestNonYankedVersion(t *testing.T) {
	index := `{"vers":"2.4.0","yanked":false}` + "\n" +
		`{"vers":"2.5.0","yanked":true}` + "\n" +
		`{"vers":"2.4.2","yanked":false}` + "\n"
	version, err := parseCargoIndexVersion(index)
	requireNoError(t, err)
	if version != mustSemver(t, "2.4.2") {
		t.Fatalf("version = %v, want 2.4.2", version)
	}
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

// Rust: `selected`.
func selectedArchive(t *testing.T, release *gitHubRelease, implementation core.Implementation, host platform) string {
	t.Helper()
	name, published := releaseArchiveName(implementation, release.TagName, &host)
	if !published {
		t.Fatalf("the %s build is not published for %+v", implementation, host)
	}
	asset, _, err := releaseArchive(release, name, &host)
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
	if selected := selectedArchive(t, &release, core.ImplementationGo, macos("aarch64")); selected != "brokk-mjolnir-v2.37.0-aarch64-apple-darwin.tar.gz" {
		t.Fatalf("Apple silicon asset = %q", selected)
	}
	if selected := selectedArchive(t, &release, core.ImplementationGo, macos("x86_64")); selected != "brokk-mjolnir-v2.37.0-x86_64-apple-darwin.tar.gz" {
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

func TestTheGoBuildTakesTheArchiveADeployedRustInstallTakes(t *testing.T) {
	// Mjolnir is released as the Go build only, under the names the Rust
	// archives had, so a Rust install's next update is the Go build. On each
	// of the five platforms the Go build must look for that same archive,
	// and never for the copy a release still carries under the name the
	// 3.1.0 Go build looks for, which GitHub may list first.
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
		if selected := selectedArchive(t, &release, core.ImplementationGo, entry.host); selected != entry.archive {
			t.Fatalf("Go archive for %s = %q, want %q", entry.host.rustTarget, selected, entry.archive)
		}
		index := slices.IndexFunc(release.Assets, func(asset releaseAsset) bool { return deployedRustUpdaterTakes(asset.Name, entry.host) })
		if index < 0 {
			t.Fatalf("a deployed Rust install finds no archive for %s", entry.host.rustTarget)
		}
		if deployed := release.Assets[index]; deployed.Name != entry.archive {
			t.Fatalf("a deployed Rust install would take %+v, not %q", deployed, entry.archive)
		}
		// No release carries the Rust build.
		if name, published := releaseArchiveName(core.ImplementationRust, release.TagName, &entry.host); published {
			t.Fatalf("the Rust build is published for %s as %q", entry.host.rustTarget, name)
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
	_, _, err := updateInfoFromRelease(&broken, current, &host, core.ImplementationGo)
	if err == nil || !strings.Contains(err.Error(), "no mj archive found for target x86_64-unknown-linux-gnu; available assets: "+
		"brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz, brokk-mjolnir-v3.2.0-aarch64-unknown-linux-gnu.tar.gz") {
		t.Fatalf("a release without this platform's archive: %v", err)
	}
	// Where the Go build is not published there is nothing newer to take,
	// which is not an error.
	arm := windows("aarch64")
	_, found, err := updateInfoFromRelease(&release, current, &arm, core.ImplementationGo)
	requireNoError(t, err)
	if found {
		t.Fatal("an update was found for Windows on ARM")
	}
}

// A Rust install whose Settings ask for Go. (Rust's test also runs the other
// direction; the Go build made that move one way, below.)
func TestASwitchNeverDowngradesAndABrokenReleaseIsAnError(t *testing.T) {
	running, other := core.ImplementationRust, core.ImplementationGo
	current := mustSemver(t, "3.1.0")
	host := linuxX64()
	release := func(tag string) gitHubRelease {
		return updateTestRelease(tag,
			"brokk-mjolnir-go-"+tag+"-linux-amd64.tar.gz",
			"brokk-mjolnir-"+tag+"-x86_64-unknown-linux-gnu.tar.gz",
		)
	}
	decide := func(release gitHubRelease, wanted core.Implementation) availableUpdate {
		t.Helper()
		decision, err := updateFromRelease(&release, current, &host, running, wanted)
		requireNoError(t, err)
		return decision
	}

	// The release this build already is: switching to the other build of it
	// is allowed, while the running build has nothing newer.
	switched, ok := decide(release("v3.1.0"), other).(availableUpdateSwitch)
	if !ok {
		t.Fatalf("expected a switch, got %#v", decide(release("v3.1.0"), other))
	}
	if switched.value.implementation != other || switched.value.version != current {
		t.Fatalf("switch = %+v", switched.value)
	}
	if want := "brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz"; switched.value.asset.Name != want {
		t.Fatalf("switch asset = %q, want %q", switched.value.asset.Name, want)
	}
	if decision := decide(release("v3.1.0"), running); decision != nil {
		t.Fatalf("the running build of its own release offered %#v", decision)
	}

	// An older release is never installed, whichever build it is.
	if _, ok := decide(release("v3.0.0"), other).(availableUpdateSwitchUnavailable); !ok {
		t.Fatalf("an older release was offered: %#v", decide(release("v3.0.0"), other))
	}

	// Every release carries the Go build, so its absence is a broken
	// release, reported as an error rather than waited for.
	broken := updateTestRelease("v3.2.0", "brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz")
	if _, err := updateFromRelease(&broken, current, &host, running, other); err == nil {
		t.Fatal("a release without the Go build was accepted")
	}
}

// The move to the Go build is one way: the Go build upgrades the store to a
// revision the Rust build refuses to open. A Go install whose Settings ask
// for Rust therefore never installs it, says why, and keeps upgrading as the
// Go build.
func TestAGoInstallNeverSwitchesBackToTheRustBuild(t *testing.T) {
	current := mustSemver(t, "3.1.0")
	host := linuxX64()
	release := func(tag string) gitHubRelease {
		return updateTestRelease(tag,
			"brokk-mjolnir-go-"+tag+"-linux-amd64.tar.gz",
			"brokk-mjolnir-"+tag+"-x86_64-unknown-linux-gnu.tar.gz",
		)
	}
	decide := func(release gitHubRelease) availableUpdate {
		t.Helper()
		decision, err := updateFromRelease(&release, current, &host, core.ImplementationGo, core.ImplementationRust)
		requireNoError(t, err)
		return decision
	}
	const notice = "Settings ask for the Rust build, but the move to the Go build is one way: it upgraded the store, " +
		"and the Rust build cannot open it. mj 3.1.0 stays on the Go build; clear Implementation under Settings, Advanced."
	staying, ok := decide(release("v3.1.0")).(availableUpdateSwitchUnavailable)
	if !ok || staying.notice != notice {
		t.Fatalf("its own release: %#v", decide(release("v3.1.0")))
	}
	upgrade, ok := decide(release("v3.2.0")).(availableUpdateDirect)
	if !ok || upgrade.value.implementation != core.ImplementationGo || upgrade.value.tag != "v3.2.0" ||
		upgrade.value.asset.Name != "brokk-mjolnir-v3.2.0-x86_64-unknown-linux-gnu.tar.gz" {
		t.Fatalf("a newer release: %#v", decide(release("v3.2.0")))
	}
	if core.ImplementationGo.CanSwitchTo(core.ImplementationRust) || !core.ImplementationRust.CanSwitchTo(core.ImplementationGo) {
		t.Fatal("the move must be allowed from Rust to Go only")
	}
}

func TestReleaseNewerThanCurrentRequiresChecksumAsset(t *testing.T) {
	release := gitHubRelease{
		TagName: "v2.5.0",
		Assets:  []releaseAsset{updateTestAsset("brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz")},
	}
	host := linuxX64()
	_, _, err := updateInfoFromRelease(&release, mustSemver(t, "2.4.0"), &host, core.ImplementationGo)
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
	for _, method := range []InstallMethod{InstallMethodNpx{}, InstallMethodCargo{VoiceWorker: false}} {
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
		{"Cargo", InstallMethodCargo{VoiceWorker: false}},
	} {
		notice, ok := managedUpdateNotice(version, entry.method, "2.4.0", nil)
		if !ok {
			t.Fatalf("%s has no update notice", entry.label)
		}
		fmt.Fprintf(&output, "=== %s update notice (stdout) ===\n%s\n\n", entry.label, notice)
	}
	// Settings ask for the Go build of a Rust install.
	current := mustSemver(t, "2.5.0")
	host := linuxX64()
	goRelease := updateTestRelease("v2.5.0",
		"brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz",
		"brokk-mjolnir-go-v2.5.0-linux-amd64.tar.gz",
	)
	decision, err := updateFromRelease(&goRelease, current, &host, core.ImplementationRust, core.ImplementationGo)
	requireNoError(t, err)
	switched, ok := decision.(availableUpdateSwitch)
	if !ok {
		t.Fatalf("expected a switch, got %#v", decision)
	}
	fmt.Fprintf(&output, "=== Switch announcement (stdout) ===\n%s\n\n", switchAnnouncement(&switched.value, core.ImplementationRust, "2.5.0"))
	older := updateTestRelease("v2.4.0",
		"brokk-mjolnir-v2.4.0-x86_64-unknown-linux-gnu.tar.gz",
		"brokk-mjolnir-go-v2.4.0-linux-amd64.tar.gz",
	)
	// Rust's golden also has a notice for a release without the Go build;
	// every release carries it now, so that is an error instead (above). The
	// Go build is published for macOS too, so the platform without it is
	// Windows on ARM.
	for _, entry := range []struct {
		label   string
		release *gitHubRelease
		host    platform
	}{
		{"platform without the Go build", &goRelease, platform{osFamily: "windows", arch: "aarch64", rustTarget: "aarch64-pc-windows-msvc"}},
		{"release older than this build", &older, linuxX64()},
	} {
		decision, err := updateFromRelease(entry.release, current, &entry.host, core.ImplementationRust, core.ImplementationGo)
		requireNoError(t, err)
		unavailable, ok := decision.(availableUpdateSwitchUnavailable)
		if !ok {
			t.Fatalf("expected a switch notice for the %s, got %#v", entry.label, decision)
		}
		fmt.Fprintf(&output, "=== Switch notice, %s (dashboard) ===\n%s\n\n", entry.label, unavailable.notice)
	}
	fmt.Fprintf(&output, "=== Switch notice, npm install (dashboard) ===\n%s\n\n",
		managedSwitchNotice(core.ImplementationRust, core.ImplementationGo, InstallMethodNpm{}))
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
		target, err := runManagedUpgrade(mustSemver(t, "9.9.9"), InstallMethodNpm{})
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
	child.Env = append(os.Environ(), fixtureEnv+"="+root, "PATH="+strings.Join(paths, string(os.PathListSeparator)))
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
	installed, err := installReleaseArchive(executable, "release.tar.gz", archive)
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
			if _, err := installReleaseArchive(executable, variant.archiveName, variant.archive(t, entries)); err == nil {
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
	if _, err := installReleaseArchive(executable, "release.tar.gz", archive); err != nil {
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
	installed, err := installReleaseArchive(executable, "release.zip", releaseZip(t, entries))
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
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	worker := fakeUpdateExecutable(t, filepath.Join(root, "mj-worker-x86_64-unknown-linux-musl"))
	aside := fakeUpdateExecutable(t, filepath.Join(root, ".mj-replaced-mj-worker-old"))
	lockPath := filepath.Join(root, ".mj-self-update.lock")
	owner, err := core.AcquireFileLockBlocking(lockPath)
	requireNoError(t, err)
	archive := releaseZip(t, []releaseEntry{
		{"mj.exe", []byte("new controller")},
		{"mj-worker-x86_64-unknown-linux-musl", []byte("new worker")},
	})
	started := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		close(started)
		_, err := installReleaseArchive(executable, "release.zip", archive)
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
	for name, got := range map[string][]byte{"controller": oldExecutable, "worker": oldWorker, "aside": oldAside} {
		if string(got) != "test executable" {
			t.Fatalf("the %s changed while the lock was held: %q", name, got)
		}
	}
	requireNoError(t, result)
	requireFileText(t, executable, "new controller")
	requireFileText(t, worker, "new worker")
	requirePathAbsent(t, aside)
	if metadata, err := os.Stat(lockPath); err != nil || !metadata.Mode().IsRegular() {
		t.Fatalf("the lock file is gone: %v", err)
	}
}

func TestRenameAsideRestoresTheOldFileAfterFailedPromotion(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, windowsBinName)
	staged := filepath.Join(root, "missing-stage")
	requireNoError(t, os.WriteFile(executable, []byte("old executable"), 0o666))

	err := replaceInstalledFileRenameAside(staged, executable)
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
	requireNoError(t, replaceInstalledFileRenameAside(staged, executable))
	requireFileText(t, executable, "new executable")
	if got := directoryEntryCount(t, root); got != 1 {
		t.Fatalf("directory entries = %d, want 1", got)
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
		cargoIndex:      base + "/index",
	}
}

func TestNpmRegistryUpdateIsOfferedWhenNewer(t *testing.T) {
	sources := serveUpdateSources(t, []updateRoute{{"/npm", `{"version":"9.9.9"}`}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{}, core.RunningImplementation, core.RunningImplementation)
	requireNoError(t, err)

	if update != (availableUpdateManaged{version: mustSemver(t, "9.9.9"), method: InstallMethodNpm{}}) {
		t.Fatalf("update = %v", update)
	}
}

func TestUpToDateChannelOffersNothing(t *testing.T) {
	sources := serveUpdateSources(t, []updateRoute{{"/npm", `{"version":"0.0.1"}`}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{}, core.RunningImplementation, core.RunningImplementation)
	requireNoError(t, err)

	if update != nil {
		t.Fatalf("update = %v, want none", update)
	}
}

func TestHomebrewFormulaUpdateIsOfferedWhenNewer(t *testing.T) {
	formula := "class Mjolnir < Formula\n  version \"9.9.9\"\nend\n"
	sources := serveUpdateSources(t, []updateRoute{{"/formula", formula}})

	update, err := latestUpdate(context.Background(), &sources, InstallMethodHomebrew{}, core.RunningImplementation, core.RunningImplementation)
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
		cargoIndexURL,
	} {
		if isGithubAPIURL(url) {
			t.Fatalf("%s must not receive a GitHub token", url)
		}
	}
}

func TestFailedChannelFetchIsReportedAsAnError(t *testing.T) {
	// No route matches /npm, so the stub answers 404.
	sources := serveUpdateSources(t, []updateRoute{{"/formula", "unused"}})

	_, err := latestUpdate(context.Background(), &sources, InstallMethodNpm{}, core.RunningImplementation, core.RunningImplementation)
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

	update, err := latestUpdate(context.Background(), &sources, InstallMethodDirect{}, core.RunningImplementation, core.RunningImplementation)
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
