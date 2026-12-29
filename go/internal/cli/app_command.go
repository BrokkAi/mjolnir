// Port of mj-cli/src/app_command.rs.
//
// `mj app`: open the Mjolnir Desktop client.
//
// The desktop client is a separate program (`desktop/` in this repository)
// with its own installers on each GitHub release. This command starts it when
// it is installed, telling it to use this `mj`, and otherwise downloads the
// installer for this release and platform, verifies it against the release's
// update manifest, and opens it.

package cli

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

const (
	desktopReleaseBase = "https://github.com/BrokkAi/mjolnir/releases/download"
	// desktopReleaseBaseEnv names another place to download release assets
	// from; see .agents/docs/internal-environment-variables.md.
	desktopReleaseBaseEnv = "MJ_DESKTOP_RELEASE_BASE"
	// desktopAppEnv names the desktop executable to run, when it is not where
	// the installers put it.
	desktopAppEnv = "MJ_DESKTOP_APP"
	// desktopMjBinEnv is what the desktop client reads to learn which `mj` to run.
	desktopMjBinEnv = "MJ_BIN"
)

// appArgs are the arguments of `mj app`.
type appArgs struct{}

// bind declares the command on cmd.
func (args *appArgs) bind(cmd *cobra.Command, run func() error) {
	group(cmd, false, run)
}

// desktopInstaller is what a release publishes for one platform: the
// installer, and the update manifest that carries its SHA-512.
type desktopInstaller struct {
	asset    string
	manifest string
}

// desktopInstallerFor takes Rust's `std::env::consts` names for the system.
func desktopInstallerFor(os, arch, version string) (desktopInstaller, error) {
	switch {
	case os == "linux" && arch == "x86_64":
		return desktopInstaller{fmt.Sprintf("Mjolnir-Desktop-%s-linux-x86_64.AppImage", version), "latest-linux.yml"}, nil
	case os == "macos" && arch == "aarch64":
		return desktopInstaller{fmt.Sprintf("Mjolnir-Desktop-%s-mac-arm64.dmg", version), "latest-mac.yml"}, nil
	case os == "macos" && arch == "x86_64":
		return desktopInstaller{fmt.Sprintf("Mjolnir-Desktop-%s-mac-x64.dmg", version), "latest-mac.yml"}, nil
	case os == "windows" && arch == "x86_64":
		return desktopInstaller{fmt.Sprintf("Mjolnir-Desktop-%s-win-x64.exe", version), "latest.yml"}, nil
	}
	return desktopInstaller{}, l10n.Errorf(
		"Mjolnir Desktop is not published for %s on %s. On another computer, install it and connect to this daemon.", os, arch)
}

// rustSystem is this system in the names Rust's `std::env::consts` uses.
func rustSystem() (string, string) {
	system := runtime.GOOS
	if system == "darwin" {
		system = "macos"
	}
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	return system, arch
}

// manifestSha512 is the SHA-512 an update manifest records for asset, as raw
// bytes. The manifest is YAML written by the packager, with one `- url:`
// entry per file followed by its `sha512:` in base64.
func manifestSha512(manifest, asset string) ([]byte, error) {
	lines := strings.Split(manifest, "\n")
	for index, raw := range lines {
		url, isEntry := strings.CutPrefix(strings.TrimSpace(raw), "- url:")
		if !isEntry || strings.TrimSpace(url) != asset {
			continue
		}
		for _, next := range lines[index+1:] {
			field := strings.TrimSpace(next)
			if strings.HasPrefix(field, "- ") {
				break
			}
			if value, found := strings.CutPrefix(field, "sha512:"); found {
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
				if err != nil {
					return nil, l10n.Errorf("decode the checksum of %s: %w", asset, err)
				}
				return decoded, nil
			}
		}
		break
	}
	return nil, l10n.Errorf("the release's update manifest has no checksum for %s", asset)
}

// placeVerified writes content to destination only if it is the file the
// manifest describes. Nothing is left at destination otherwise.
func placeVerified(content []byte, manifest, asset, destination string) error {
	expected, err := manifestSha512(manifest, asset)
	if err != nil {
		return err
	}
	actual := sha512.Sum512(content)
	if !bytes.Equal(actual[:], expected) {
		return l10n.Errorf("the downloaded %s does not match the checksum in the release; it was not installed", asset)
	}
	directory := filepath.Dir(destination)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return l10n.Errorf("create %s: %w", directory, err)
	}
	staged, err := os.CreateTemp(directory, ".tmp")
	if err != nil {
		return l10n.Errorf("create a file in %s: %w", directory, err)
	}
	defer core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
	if _, err := staged.Write(content); err != nil {
		staged.Close() //nolint:errcheck // already failing; the earlier error is reported
		return l10n.Errorf("write the installer: %w", err)
	}
	if err := staged.Close(); err != nil {
		return l10n.Errorf("write the installer: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(staged.Name(), 0o755); err != nil {
			return l10n.Errorf("make the installer executable: %w", err)
		}
	}
	if err := os.Rename(staged.Name(), destination); err != nil {
		return l10n.Errorf("install %s: %w", destination, err)
	}
	return nil
}

func desktopDirectory() string {
	return filepath.Join(core.CurrentDataLayout().Root(), "desktop")
}

// managedAppImage is where this command keeps the Linux AppImage it downloads.
func managedAppImage() string {
	return filepath.Join(desktopDirectory(), "Mjolnir-Desktop.AppImage")
}

func firstExistingFile(candidates []string) (string, bool) {
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// installedDesktopApp is the installed desktop executable, looked for where
// each installer puts it.
func installedDesktopApp() (string, bool) {
	if explicit, set := os.LookupEnv(desktopAppEnv); set {
		return explicit, true
	}
	switch runtime.GOOS {
	case "darwin":
		inside := filepath.Join("Mjolnir Desktop.app", "Contents", "MacOS", "Mjolnir Desktop")
		candidates := []string{filepath.Join("/Applications", inside)}
		if home, ok := core.UserHome(); ok {
			candidates = append(candidates, filepath.Join(home, "Applications", inside))
		}
		return firstExistingFile(candidates)
	case "windows":
		local, set := os.LookupEnv("LOCALAPPDATA")
		if !set {
			return "", false
		}
		return firstExistingFile([]string{filepath.Join(local, "Programs", "Mjolnir Desktop", "Mjolnir Desktop.exe")})
	default:
		var candidates []string
		if path, set := os.LookupEnv("PATH"); set {
			directories := filepath.SplitList(path)
			if path == "" {
				// Rust's `split_paths` yields one empty entry for an empty
				// PATH, which names the current directory.
				directories = []string{""}
			}
			for _, directory := range directories {
				candidates = append(candidates, filepath.Join(directory, "mjolnir-desktop"))
			}
		}
		return firstExistingFile(append(candidates, managedAppImage()))
	}
}

// startDesktop starts a program that outlives this command, with its output
// in a log file.
func startDesktop(program string, arguments []string, thisMj string) error {
	command := exec.Command(program, arguments...)
	// The instance this command was run for travels in the environment the
	// child inherits; MJ_BIN makes the desktop client use this same build.
	if thisMj != "" {
		command.Env = append(os.Environ(), desktopMjBinEnv+"="+thisMj)
	}
	if _, err := core.SpawnDetached(command, filepath.Join(desktopDirectory(), "desktop.log")); err != nil {
		return l10n.Errorf("start %s: %w", program, err)
	}
	return nil
}

func desktopGet(ctx context.Context, url string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err) //l10n:ignore names the HTTP method and URL, then its cause
	}
	request.Header.Set("User-Agent", "mj/"+core.PackageVersion)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err) //l10n:ignore names the HTTP method and URL, then its cause
	}
	return response, nil
}

// desktopErrorForStatus is reqwest's `error_for_status` under the request's
// `GET <url>` context: a client or server error status is an error naming
// the status and the URL that answered. Any other status is not an error.
func desktopErrorForStatus(response *http.Response, url string) error {
	var kind string
	switch {
	case response.StatusCode >= 400 && response.StatusCode < 500:
		kind = "client"
	case response.StatusCode >= 500 && response.StatusCode < 600:
		kind = "server"
	default:
		return nil
	}
	answered := url
	if response.Request != nil && response.Request.URL != nil {
		answered = response.Request.URL.String()
	}
	return fmt.Errorf("GET %s: %w", url, //l10n:ignore names the HTTP method and URL, then its cause
		fmt.Errorf("HTTP status %s error (%s) for url (%s)", kind, response.Status, answered)) //l10n:ignore library-style HTTP status cause, as the HTTP client words it
}

// desktopBody is the body of a response that is not an error status. reading
// names a failure to read it: Rust says `read <url>` for the manifest's text
// and `download <url>` for the installer's bytes.
func desktopBody(response *http.Response, url string, reading l10n.Text) ([]byte, error) {
	defer response.Body.Close()
	if err := desktopErrorForStatus(response, url); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, l10n.Errorf(reading, url, err)
	}
	return body, nil
}

func runApp(ctx context.Context, _ appArgs) error {
	thisMj, err := os.Executable()
	if err != nil {
		return l10n.Errorf("find this mj executable: %w", err)
	}
	if installed, found := installedDesktopApp(); found {
		if err := startDesktop(installed, nil, thisMj); err != nil {
			return err
		}
		printReportLine(l10n.F("Opened Mjolnir Desktop (%s).", installed))
		return nil
	}

	version := core.PackageVersion
	system, arch := rustSystem()
	installer, err := desktopInstallerFor(system, arch, version)
	if err != nil {
		return err
	}
	base := desktopReleaseBase
	if override, set := os.LookupEnv(desktopReleaseBaseEnv); set {
		base = override
	}
	release := strings.TrimRight(base, "/") + "/v" + version

	manifestURL := release + "/" + installer.manifest
	manifestResponse, err := desktopGet(ctx, manifestURL)
	if err != nil {
		return err
	}
	if manifestResponse.StatusCode == http.StatusNotFound {
		manifestResponse.Body.Close()
		return l10n.Errorf(
			"release v%s has no Mjolnir Desktop installers. Download one from https://github.com/BrokkAi/mjolnir/releases and run `%s` again.", version, core.MjCommand("app"))
	}
	manifest, err := desktopBody(manifestResponse, manifestURL, "read %s: %w")
	if err != nil {
		return err
	}

	printReportLine(l10n.F("Downloading %s …", installer.asset))
	assetURL := release + "/" + installer.asset
	assetResponse, err := desktopGet(ctx, assetURL)
	if err != nil {
		return err
	}
	content, err := desktopBody(assetResponse, assetURL, "download %s: %w")
	if err != nil {
		return err
	}

	// An AppImage is the program itself: keep it and run it.
	if system == "linux" {
		destination := managedAppImage()
		if err := placeVerified(content, string(manifest), installer.asset, destination); err != nil {
			return err
		}
		if err := startDesktop(destination, nil, thisMj); err != nil {
			return err
		}
		printReportLine(l10n.F("Installed and opened Mjolnir Desktop (%s).", destination))
		return nil
	}
	// The disk image and the Windows installer are opened for the person to
	// finish, as they would be after a download in a browser.
	destination := filepath.Join(desktopDirectory(), installer.asset)
	if err := placeVerified(content, string(manifest), installer.asset, destination); err != nil {
		return err
	}
	if system == "macos" {
		err = startDesktop("/usr/bin/open", []string{destination}, "")
	} else {
		err = startDesktop(destination, nil, "")
	}
	if err != nil {
		return err
	}
	printReportLine(l10n.F("Opened the Mjolnir Desktop installer (%s). Finish it, then run `%s` again.", destination, core.MjCommand("app")))
	return nil
}
