//go:build windows

package worker

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
	"golang.org/x/sys/windows"
)

// The child calls the real store operations through the same argv contract as
// worker windows-store, without requiring a Go toolchain on the test host.
func init() {
	if os.Getenv("MJ_TEST_GIT_PIN_HELPER") != "1" {
		return
	}
	if len(os.Args) < 3 || os.Args[1] != "worker" || os.Args[2] != "windows-store" {
		return
	}
	flags := flag.NewFlagSet("windows-store", flag.ContinueOnError)
	operation := flags.String("operation", "", "")
	store := flags.String("store", "", "")
	digest := flags.String("expected-digest", "", "")
	root := flags.String("root", "", "")
	if err := flags.Parse(os.Args[3:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var err error
	switch *operation {
	case "digest":
		var value string
		value, err = workerstore.WindowsFileDigest(*root)
		if err == nil {
			fmt.Println(value)
		}
	case "ensure":
		err = workerstore.EnsureWindowsStoreEntry(*store, *digest)
	case "link":
		err = workerstore.LinkWindowsWorker(*store, *digest, *root)
		if err == nil && filepath.Base(*root) == os.Getenv("MJ_TEST_GIT_PIN_LOST_RESULT") {
			err = fmt.Errorf("simulated lost link result")
		}
	case "remove-pin":
		err = workerstore.RemoveWindowsWorkerPin(*store, *root)
	default:
		err = fmt.Errorf("unknown operation %q", *operation)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWindowsLauncherInstallerPinsAndRemovesGeneration(t *testing.T) {
	t.Setenv("MJ_TEST_GIT_PIN_HELPER", "1")
	temp := core.ShortTempDir(t)
	t.Setenv("USERPROFILE", temp)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyFile := func(source, destination string) {
		t.Helper()
		in, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		out, err := os.Create(destination)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(temp, "worker")
	bin := filepath.Join(root, "harness-git-test space", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(root, "hel.exe")
	copyFile(executable, worker)
	digest, err := workerstore.WindowsFileDigest(worker)
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(temp, core.WindowsWorkerDataRoot(), "worker-binaries")
	entry := filepath.Join(store, digest, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile(worker, entry)
	count := func() uint32 {
		t.Helper()
		file, err := core.OpenWindowsFile(entry, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
			t.Fatal(err)
		}
		return info.NumberOfLinks
	}
	before := count()
	setup := &gitSetup{path: filepath.Dir(bin)}
	install, err := sessionLauncherInstaller(context.Background(), root, setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := install(bin, launcherGh, launcherGit, launcherGitSSH, launcherSlopcop); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != before+4 {
		t.Fatalf("links = %d, want %d", got, before+4)
	}
	setup.remove()
	if got := count(); got != before {
		t.Fatalf("links after rejected generation = %d, want %d", got, before)
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_GIT_PIN_LOST_RESULT", "git.exe")
	setup = &gitSetup{path: filepath.Dir(bin)}
	install, err = sessionLauncherInstaller(context.Background(), root, setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := install(bin, launcherGh, launcherGit); err == nil {
		t.Fatal("accepted a lost link result")
	}
	setup.remove()
	if got := count(); got != before {
		t.Fatalf("lost link result left pins: %d, want %d", got, before)
	}
}
