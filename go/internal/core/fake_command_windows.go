package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
)

// fakeCommandLauncherSource is the program installed as <program>.exe for a
// fake command on Windows. It runs the dispatcher copy beside it (the same
// path without .exe, so the dispatcher's $0 names its directory and its
// <program>.script) under a POSIX shell, and exits with the shell's status.
//
// The arguments travel in the environment, not on the shell's command line:
// the MSYS runtime parses a Windows command line itself and takes `'` as a
// quote, so an argument such as `quote'and$dollar` (no space, so Go does not
// wrap it in double quotes) would lose its quote. The shell rebuilds "$@"
// from MJ_FAKE_ARG_<i>. A .cmd launcher would not do either: cmd.exe ends a
// command line at the first line feed, and fakes receive multi-line scripts.
const fakeCommandLauncherSource = `package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const shell = %q

// rebuild sets "$@" from MJ_FAKE_ARG_<i> and runs the dispatcher with it.
// It holds no backslash, so its own trip through the command line is safe.
const rebuild = ` + "`" + `i=0; set --; while [ "$i" -lt "$MJ_FAKE_ARGN" ]; do eval 'set -- "$@" "${MJ_FAKE_ARG_'"$i"'}"'; unset "MJ_FAKE_ARG_$i"; i=$((i+1)); done; dispatcher=$MJ_FAKE_DISPATCHER; unset MJ_FAKE_ARGN MJ_FAKE_DISPATCHER; exec /bin/sh "$dispatcher" "$@"` + "`" + `

func main() {
	self, err := os.Executable()
	if err != nil {
		fail(err)
	}
	dispatcher := filepath.ToSlash(strings.TrimSuffix(self, filepath.Ext(self)))
	arguments := os.Args[1:]
	environment := append(os.Environ(),
		"MJ_FAKE_DISPATCHER="+dispatcher, "MJ_FAKE_ARGN="+strconv.Itoa(len(arguments)))
	for index, argument := range arguments {
		environment = append(environment, "MJ_FAKE_ARG_"+strconv.Itoa(index)+"="+argument)
	}
	command := exec.Command(shell, "-c", rebuild)
	command.Env = environment
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = command.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	os.Stderr.WriteString("fake command launcher: " + err.Error() + "\n")
	os.Exit(127)
}
`

// fakeCommandLauncher is the launcher executable, built once per source
// (the shell's path is part of it) and shared by every test process through
// the temporary directory.
var fakeCommandLauncher = sync.OnceValues(func() (string, error) {
	shell, err := POSIXShell()
	if err != nil {
		return "", err
	}
	source := fmt.Sprintf(fakeCommandLauncherSource, shell)
	sum := sha256.Sum256([]byte(source))
	launcher := filepath.Join(os.TempDir(), "mj-go-fake-launcher-"+LowerHex(sum[:8])+".exe")
	if info, err := os.Stat(launcher); err == nil && info.Mode().IsRegular() {
		return launcher, nil
	}
	build, err := os.MkdirTemp("", "mj-go-fake-launcher-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(build)
	for name, body := range map[string]string{
		"go.mod":  "module fakecommandlauncher\n\ngo 1.21\n",
		"main.go": source,
	} {
		if err := os.WriteFile(filepath.Join(build, name), []byte(body), 0o666); err != nil {
			return "", err
		}
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go.exe")
	if _, err := os.Stat(goTool); err != nil {
		if goTool, err = exec.LookPath("go"); err != nil {
			return "", fmt.Errorf("find the go command to build the fake command launcher: %w", err)
		}
	}
	built := filepath.Join(build, "launcher.exe")
	command := exec.Command(goTool, "build", "-o", built, ".")
	command.Dir = build
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	output, err := Capture(context.Background(), command)
	if err != nil {
		return "", fmt.Errorf("build the fake command launcher: %w", err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("build the fake command launcher: %s", output.Stderr)
	}
	// Another test process may have published the same launcher meanwhile;
	// either copy is the same program.
	if err := os.Rename(built, launcher); err != nil {
		if info, statErr := os.Stat(launcher); statErr != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("publish the fake command launcher: %w", err)
		}
	}
	return launcher, nil
})

// installFakeOnPath puts program on PATH in directory as <program>.exe, the
// launcher, beside <program>, a copy of the dispatcher that the launcher runs.
// The dispatcher's bytes follow the launcher's in the .exe too, so a fake
// worker carries its build stamp where the code under test reads it.
func installFakeOnPath(dispatcher, directory, program string) {
	launcher, err := fakeCommandLauncher()
	if err != nil {
		panic(fmt.Sprintf("the %s stand-in needs the fake command launcher: %v", program, err))
	}
	body, err := os.ReadFile(dispatcher)
	if err != nil {
		panic(fmt.Sprintf("read the %s stand-in's dispatcher: %v", program, err))
	}
	executable, err := os.ReadFile(launcher)
	if err != nil {
		panic(fmt.Sprintf("read the fake command launcher: %v", err))
	}
	script := filepath.Join(directory, program)
	installed := script + ".exe"
	replaceFakeFile(script, program)
	replaceFakeFile(installed, program)
	if err := os.WriteFile(script, body, 0o666); err != nil {
		panic(fmt.Sprintf("write the %s stand-in's dispatcher: %v", program, err))
	}
	if err := os.WriteFile(installed, append(executable, body...), 0o777); err != nil {
		panic(fmt.Sprintf("install the %s stand-in: %v", program, err))
	}
}
