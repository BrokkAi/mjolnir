package harnessinstall

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMisePinsSelectLinuxImageBinaryAndWindowsBundle(t *testing.T) {
	for arch, target := range map[string]string{"x86_64": "x64", "aarch64": "arm64"} {
		base := "https://github.com/jdx/mise/releases/download/v" + core.MiseVersion + "/mise-v" + core.MiseVersion + "-"
		image, err := PinnedMise(arch)
		if err != nil || image.URL != base+"linux-"+target+"-musl" {
			t.Fatalf("Linux %s: %+v %v", arch, image, err)
		}
		bundle, err := pinnedMise("windows", arch)
		if err != nil || bundle.URL != base+"windows-"+target+".zip" || bundle.Sha256 == image.Sha256 {
			t.Fatalf("Windows %s: %+v %v", arch, bundle, err)
		}
	}
}

func TestMiseExecutableReady(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"mise", "mise.exe"} {
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if !miseExecutableReady(filepath.Join(bin, "mise"), "mise") {
		t.Fatal("Unix mise should work without a shim executable")
	}
	exe := filepath.Join(bin, "mise.exe")
	if miseExecutableReady(exe, "mise.exe") {
		t.Fatal("accepted standalone mise.exe")
	}
	if err := os.WriteFile(filepath.Join(bin, "mise-shim.exe"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	if !miseExecutableReady(exe, "mise.exe") {
		t.Fatal("rejected mise.exe with its native shim")
	}
}

func TestManagedMisePublishesOnlyVerifiedWindowsPairs(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{"LocalAppData": root, "XDG_CACHE_HOME": root, "Path": root}
	install := filepath.Join(root, "mjolnir", "mise", core.MiseVersion)
	bundle := func(names ...string) MiseArtifact {
		t.Helper()
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		for _, name := range names {
			w, err := z.Create("mise/bin/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		return MiseArtifact{Version: core.MiseVersion, URL: harnessTestArtifactServer(t, buf.Bytes()) + "/mise.zip", Sha256: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))}
	}
	complete := bundle("mise.exe", "mise-shim.exe")
	bad := complete
	bad.Sha256 = fmt.Sprintf("%064x", 0)
	ctx := context.Background()
	for _, a := range []MiseArtifact{bad, bundle("mise.exe"), bundle("mise-shim.exe")} {
		if _, err := installManagedMise(ctx, env, a, "mise.exe"); err == nil {
			t.Fatalf("accepted invalid bundle %s", a.URL)
		}
		if _, err := os.Stat(install); !os.IsNotExist(err) {
			t.Fatalf("failed install published %s: %v", install, err)
		}
	}
	// A cached CLI without its native shim needs the complete bundle again.
	if err := os.MkdirAll(install, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, "mise.exe"), []byte("incomplete"), 0755); err != nil {
		t.Fatal(err)
	}
	path, err := installManagedMise(ctx, env, complete, "mise.exe")
	if err != nil || path != filepath.Join(install, "mise.exe") {
		t.Fatalf("installed %q: %v", path, err)
	}
	for _, name := range []string{"mise.exe", "mise-shim.exe"} {
		if data, err := os.ReadFile(filepath.Join(install, name)); err != nil || string(data) != name {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	if runtime.GOOS == "windows" {
		if reused, err := EnsureMiseRuntime(ctx, env); err != nil || reused != path {
			t.Fatalf("cached mise %q: %v", reused, err)
		}
	}
}
