package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// InstallDirectoryLink makes link a second name for the directory target.
// A junction requires neither Developer Mode nor elevation (#2026).
func InstallDirectoryLink(target, link string) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	// Keep profile paths out of the command text. Quoted environment
	// expansion with delayed expansion off preserves literal %, & and !.
	if strings.ContainsAny(target+link, "\"\r\n") {
		return fmt.Errorf("invalid directory link path %q or %q", target, link)
	}
	command := exec.Command(filepath.Join(system, "cmd.exe"))
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /v:off /c mklink /J "%MJ_LINK%" "%MJ_TARGET%"`}
	command.Env = append(os.Environ(), "MJ_LINK="+link, "MJ_TARGET="+target)
	output, err := Capture(context.Background(), command)
	if err != nil {
		return fmt.Errorf("create junction %s: %w", link, err)
	}
	if !output.Status.Success() {
		return fmt.Errorf("create junction %s: %s%s", link, output.Stdout, output.Stderr)
	}
	return nil
}

// InstallFileLink plants link as a second name for the file target, for a test
// of code that must not write, edit or delete through to another file. An
// ordinary Windows user cannot create a file symbolic link, only a hard link,
// which nothing can tell from the file itself, so refusable is false and the
// test checks the property that matters either way: the other file is as it
// was.
func InstallFileLink(target, link string) (refusable bool, err error) {
	return false, os.Link(target, link)
}

// InstallObstructingLink plants a link at the name link, for a test of code
// that must refuse, or leave alone, a link where it expects a file, whatever
// the link leads to. An ordinary Windows user cannot make a symbolic link to
// the file target, so here it is a junction to the directory that holds it:
// still a link at that name that leads outside. stored is what os.Readlink
// gives for it, for a test that checks the link survived.
func InstallObstructingLink(target, link string) (stored string, err error) {
	stored = filepath.Dir(target)
	return stored, InstallDirectoryLink(stored, link)
}
