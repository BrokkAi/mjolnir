package checkpoint

import (
	"bytes"
	"path/filepath"
	"testing"
)

// Each configuration is set in the repositories themselves, so every host
// runs every one: Git for Windows sets core.autocrlf=true for the whole
// system, and Linux and macOS set nothing.
//
// Hard-won: #1942: a restore wrote dirty files through Git's line-ending conversion, so LF came back as CRLF and CRLF as LF.
func TestDirtyFilesRestoreByteForByteWhateverTheLineEndingConfiguration(t *testing.T) {
	t.Parallel()
	// Each file differs from what the configuration's checkout writes.
	dirty := map[string][]byte{
		"lf.txt":          []byte("one\nTWO\n"),
		"crlf.txt":        []byte("one\r\nTWO\r\n"),
		"staged-lf.txt":   []byte("staged\n"),
		"staged-crlf.txt": []byte("staged\r\n"),
	}
	for _, setting := range []struct {
		name   string
		config [][2]string
		// info is .git/info/attributes, which no command-line option
		// overrides; attributes is a committed .gitattributes.
		info, attributes string
	}{
		{name: "autocrlf true", config: [][2]string{{"core.autocrlf", "true"}}},
		{name: "autocrlf input", config: [][2]string{{"core.autocrlf", "input"}}},
		{name: "gitattributes eol crlf", config: [][2]string{{"core.autocrlf", "false"}}, attributes: "* text eol=crlf\n"},
		{name: "info attributes text with core.eol crlf", config: [][2]string{{"core.autocrlf", "false"}, {"core.eol", "crlf"}}, info: "* text\n"},
	} {
		t.Run(setting.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			origin := filepath.Join(directory, "origin")
			initializeRepository(t, origin)
			if setting.attributes != "" {
				commitFile(t, origin, ".gitattributes", []byte(setting.attributes), "attributes")
			}
			commitFile(t, origin, "lf.txt", []byte("one\ntwo\n"), "base")
			commitFile(t, origin, "crlf.txt", []byte("one\ntwo\n"), "base")
			base := gitLine(origin, "rev-parse", "HEAD")
			configure := func(repository string) {
				// A mixed or converted file must not stop git add.
				git(repository, "config", "core.safecrlf", "false")
				for _, pair := range setting.config {
					git(repository, "config", pair[0], pair[1])
				}
				if setting.info != "" {
					archiveWriteFile(t, filepath.Join(repository, ".git", "info", "attributes"), []byte(setting.info))
				}
			}
			source := cloneRepository(t, directory, origin, "source")
			configure(source)
			for name, content := range dirty {
				archiveWriteFile(t, filepath.Join(source, name), content)
			}
			git(source, "add", "staged-lf.txt", "staged-crlf.txt")

			check := func(path string, destination string) {
				t.Helper()
				for name, content := range dirty {
					if got := archiveReadFile(t, filepath.Join(destination, name)); !bytes.Equal(got, content) {
						t.Fatalf("%s: %s = %q, want %q", path, name, got, content)
					}
				}
				for _, arguments := range [][]string{
					{"status", "--porcelain=v1", "-z"},
					{"ls-files", "--stage", "-z"},
				} {
					if got, want := git(destination, arguments...), git(source, arguments...); !bytes.Equal(got, want) {
						t.Fatalf("%s: %q = %q, want %q", path, arguments, got, want)
					}
				}
			}

			archived, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
			})
			if err != nil {
				t.Fatal(err)
			}
			destination := cloneRepository(t, directory, origin, "archive")
			configure(destination)
			if err := RestoreGitSnapshot(SystemGit{}, destination, &archived); err != nil {
				t.Fatal(err)
			}
			check("archive", destination)

			snapshot, err := CaptureWorkspaceSnapshot(fileGit{}, source, CheckoutOwnershipManaged(),
				filepath.Join(directory, "snapshot"), anyConsent(), nil)
			if err != nil {
				t.Fatal(err)
			}
			destination = filepath.Join(directory, "workspace")
			git(directory, "clone", "-q", "--no-checkout", origin, destination)
			configure(destination)
			if _, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, destination); err != nil {
				t.Fatal(err)
			}
			check("workspace snapshot", destination)
		})
	}
}
