package core

import (
	"strings"
	"testing"
)

// The refusal of a remote URL that is not a network URL names the settings
// Git takes the URL from and the commands that show where they are set,
// identifies a push URL by its place in Git's list, and never shows the URL,
// which can name a private path or host.
func TestRemoteURLRefusalNamesItsSourcesWithoutTheURL(t *testing.T) {
	const network = "https://example.com/repo.git"
	const private = "../secret-repo"
	const privateBase = "../secret-base/"
	const inspect = "`git remote -v` shows the URLs Git uses, and `git config --show-origin --get-regexp url` lists these settings"
	for _, tc := range []struct {
		name  string
		setup [][]string
		want  []string
	}{
		{
			name: "one of several push URLs is local",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "--add", "remote.origin.pushurl", "https://example.com/push.git"},
				{"config", "--add", "remote.origin.pushurl", private},
			},
			want: []string{"Push URL 2 of the 2 push URLs of Git remote origin", "remote.origin.pushurl, or from remote.origin.url when there are none", "keep the others"},
		},
		{
			name: "pushInsteadOf rewrites the only push URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".pushInsteadOf", "https://example.com/"},
			},
			want: []string{"The push URL of Git remote origin", "url.<base>.pushInsteadOf"},
		},
		{
			// A push remote named in a way a shell would read as syntax
			// appears only in prose, never in a command.
			name: "a separate push remote has a local URL",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"remote", "add", "pub$(x)", private},
				{"config", "remote.pushDefault", "pub$(x)"},
			},
			want: []string{"The push URL of Git remote pub$(x)", "remote.pub$(x).url when there are none"},
		},
		{
			name: "insteadOf rewrites the fetch URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"The URL of Git remote origin is not a network URL", "first value of remote.origin.url", "url.<base>.insteadOf"},
		},
		{
			// Git fetches only from the first URL, and the push URLs hide
			// the others, so a later URL with white space does not stop the
			// refusal.
			name: "a later URL contains white space",
			setup: [][]string{
				{"remote", "add", "origin", private},
				{"config", "--add", "remote.origin.url", "../secret two"},
				{"config", "remote.origin.pushurl", network},
			},
			want: []string{"The URL of Git remote origin is not a network URL"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := initializedTestRepository(t)
			for _, args := range tc.setup {
				runTestGit(t, directory, args...)
			}
			_, err := ResolveLocalRepository(directory, ProcessExecutor{})
			refusal, ok := RefusalOf(err)
			if !ok || refusal.Kind() != RefusalKindUnusable {
				t.Fatalf("expected an unusable remote refusal, got %v", err)
			}
			message := refusal.Message()
			for _, want := range append(tc.want, inspect) {
				if !strings.Contains(message, want) {
					t.Errorf("refusal %q does not contain %q", message, want)
				}
			}
			if strings.Contains(message, "secret") {
				t.Errorf("refusal %q shows the private path", message)
			}
		})
	}
}
