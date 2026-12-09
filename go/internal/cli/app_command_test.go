package cli

import (
	"crypto/sha512"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// desktopManifest is the manifest electron-builder wrote for a real Linux
// build of the desktop client, with its checksum replaced by one for known
// bytes.
func desktopManifest(sha string) string {
	return "version: 3.0.1\nfiles:\n  - url: Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage\n    sha512: " + sha +
		"\n    size: 126100949\n    blockMapSize: 132456\n  - url: Mjolnir-Desktop-3.0.1-linux-amd64.deb\n    sha512: AAAA\n    size: 101030800\n" +
		"path: Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage\nsha512: BBBB\nreleaseDate: '2026-12-09T11:16:02.000Z'\n"
}

func TestADownloadThatDoesNotMatchTheReleaseChecksumIsNeverInstalled(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "desktop", "Mjolnir-Desktop.AppImage")
	asset := "Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage"
	genuine := []byte("genuine installer")
	sum := sha512.Sum512(genuine)
	manifest := desktopManifest(base64.StdEncoding.EncodeToString(sum[:]))

	err := placeVerified([]byte("tampered installer"), manifest, asset, destination)
	if err == nil || !strings.Contains(err.Error(), "does not match the checksum") {
		t.Fatalf("tampered download: %v", err)
	}
	// Nothing half-written is left beside it either.
	if _, statErr := os.Stat(filepath.Dir(destination)); !os.IsNotExist(statErr) {
		t.Fatalf("the destination directory exists after a refused download: %v", statErr)
	}

	// An asset the manifest does not list has no checksum to trust.
	err = placeVerified(genuine, manifest, "other.AppImage", destination)
	if err == nil || !strings.Contains(err.Error(), "no checksum for other.AppImage") {
		t.Fatalf("unlisted asset: %v", err)
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("the destination exists after a refused download: %v", statErr)
	}

	if err := placeVerified(genuine, manifest, asset, destination); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(destination)
	if err != nil || string(written) != string(genuine) {
		t.Fatalf("installed content: %q, %v", written, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(destination)
		if err != nil || info.Mode().Perm()&0o111 != 0o111 {
			t.Fatalf("installed mode: %v, %v", info.Mode(), err)
		}
	}
}
