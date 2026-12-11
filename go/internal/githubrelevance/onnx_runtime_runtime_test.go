// Port of the tests in mj-github-relevance/src/onnx_runtime/runtime.rs.

package githubrelevance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestDiscoverGpuNamesAndOrdinals(t *testing.T) {
	if name, ok := cudaDeviceName([]byte("  GPU name  \x00ignored")); !ok || name != "GPU name" {
		t.Fatalf("name = %q, %v", name, ok)
	}
	for _, none := range []string{"   \x00", "\xff\x00", ""} {
		if name, ok := cudaDeviceName([]byte(none)); ok {
			t.Fatalf("%q named %q", none, name)
		}
	}
}

func TestDiscoverGPUDevicesLive(t *testing.T) {
	if os.Getenv("MJ_TEST_CUDA") != "1" {
		t.Skip("set MJ_TEST_CUDA=1 to probe host CUDA devices")
	}
	for ordinal, device := range discoverGPUDevices() {
		if int(device.Index) != ordinal {
			t.Fatalf("device %d has index %d", ordinal, device.Index)
		}
		if strings.TrimSpace(device.Name) == "" {
			t.Fatalf("device %d has no name", ordinal)
		}
	}
}

func TestNativeArchivesPublishOnlyVerifiedLibrariesAndNotices(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "downloads the official pinned native archives for all supported platforms")
	targets.InstallRustlsCryptoProvider()
	root, err := os.MkdirTemp("", "github-student-native-integration-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	client := &http.Client{}
	targetNames := make([]string, 0, len(pinnedRuntimeManifest().Platforms))
	for target := range pinnedRuntimeManifest().Platforms {
		targetNames = append(targetNames, target)
	}
	sort.Strings(targetNames)
	for _, target := range targetNames {
		platform := pinnedRuntimeManifest().Platforms[target]
		library, err := preparePlatform(context.Background(), root, target, platform, client)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		directory := filepath.Dir(library)
		if err := verified(directory, files(&platform)); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		var actual, expected []string
		for _, entry := range entries {
			actual = append(actual, entry.Name())
		}
		for _, file := range files(&platform) {
			expected = append(expected, file.Name)
		}
		slices.Sort(actual)
		slices.Sort(expected)
		expected = slices.Compact(expected)
		if !slices.Equal(actual, expected) {
			t.Fatalf("%s: downloaded archives and unselected payloads must not remain in the published cache: %v, want %v", target, actual, expected)
		}
	}
}

func TestRuntimePublicationsReuseVerifiedOlderFiles(t *testing.T) {
	root := t.TempDir()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	entry, err := zw.Create("lib")
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("verified runtime")
	if _, err := entry.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	archiveSum := sha256.Sum256(archive.Bytes())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive.Bytes()) }))
	platform := runtimePlatform{Library: "lib", Archives: []runtimeArchive{{URL: server.URL + "/runtime.zip", Bytes: uint64(archive.Len()), SHA256: hex.EncodeToString(archiveSum[:]), Files: []runtimeFile{{Source: "lib", Name: "lib", Bytes: uint64(len(data)), SHA256: hex.EncodeToString(sum[:])}}}}}
	cpu := "x86_64-unknown-linux-gnu"
	gpu := cpu + "-webgpu"
	first, err := preparePlatform(context.Background(), root, cpu, platform, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	second, err := preparePlatform(context.Background(), root, gpu, platform, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, "old-"+cpu+"-"+strings.Repeat("a", 64))
	if err := os.Rename(filepath.Dir(first), old); err != nil {
		t.Fatal(err)
	}
	server.Close()
	first, err = preparePlatform(context.Background(), root, cpu, platform, server.Client())
	if err != nil {
		t.Fatalf("offline reuse: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(first)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "lib"), bytes.Repeat([]byte{'x'}, len(data)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePlatform(context.Background(), root, cpu, platform, server.Client()); err == nil {
		t.Fatal("reused corrupt file")
	}
}
