//go:build !windows

package core

import "os"

// InstallDirectoryLink makes link a second name for the directory target, for
// a test that plants a link the code under test must refuse or resolve: a
// symbolic link here, a junction on Windows.
func InstallDirectoryLink(target, link string) error { return os.Symlink(target, link) }

// InstallFileLink plants link as a second name for the file target, for a test
// of code that must not write, edit or delete through to another file. Here
// it is a symbolic link, which the code can see and must refuse, so refusable
// is true; see the Windows file for why it is not there.
func InstallFileLink(target, link string) (refusable bool, err error) {
	return true, os.Symlink(target, link)
}

// InstallObstructingLink plants a link at the name link, for a test of code
// that must refuse, or leave alone, a link where it expects a file, whatever
// the link leads to. Here it is a symbolic link to the file target. stored is
// what os.Readlink gives for it, for a test that checks the link survived.
func InstallObstructingLink(target, link string) (stored string, err error) {
	return target, os.Symlink(target, link)
}
