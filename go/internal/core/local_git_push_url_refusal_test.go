package core

import (
	"strings"
	"testing"
)

// The refusal of a remote URL that is not a network URL names the Git
// setting that holds it, or the kind of rule that rewrote it, and never the
// URL, which can name a private path or host.
func TestRemoteURLRefusalNamesTheSettingThatProducedTheURL(t *testing.T) {
	const network = "https://example.com/repo.git"
	const private = "../secret-repo"
	const privateBase = "../secret-base/"
	const rules = "`git config --show-origin --get-regexp insteadof`"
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
			want: []string{"value 2 of the 2 values of remote.origin.pushurl", "`git config --show-origin --get-all remote.origin.pushurl`"},
		},
		{
			name: "a single push URL is local",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "remote.origin.pushurl", private},
			},
			want: []string{"Git remote origin uses remote.origin.pushurl, which is not a network URL", "`git config --show-origin --get-all remote.origin.pushurl`"},
		},
		{
			name: "insteadOf rewrites a push URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", "https://example.org/repo.git"},
				{"config", "remote.origin.pushurl", network},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"uses remote.origin.pushurl, and a url.<base>.insteadOf rule", rules},
		},
		{
			name: "pushInsteadOf rewrites the URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".pushInsteadOf", "https://example.com/"},
			},
			want: []string{"pushes to remote.origin.url, and a url.<base>.insteadOf or url.<base>.pushInsteadOf rule", rules},
		},
		{
			name: "insteadOf and pushInsteadOf rewrite a push remote's URL to the same local path",
			setup: [][]string{
				{"remote", "add", "origin", "https://example.org/repo.git"},
				{"remote", "add", "publish", network},
				{"config", "remote.pushDefault", "publish"},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
				{"config", "url." + privateBase + ".pushInsteadOf", "https://example.com/"},
			},
			want: []string{"pushes to remote.publish.url, and a url.<base>.insteadOf or url.<base>.pushInsteadOf rule", rules},
		},
		{
			name: "a separate push remote has a local URL and no push URL",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"remote", "add", "publish", private},
				{"config", "remote.pushDefault", "publish"},
			},
			want: []string{"Git remote publish uses remote.publish.url, which is not a network URL", "`git config --show-origin --get-all remote.publish.url`"},
		},
		{
			name: "one of several URLs is local and the remote has no push URL",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "--add", "remote.origin.url", private},
			},
			want: []string{"value 2 of the 2 values of remote.origin.url", "`git config --show-origin --get-all remote.origin.url`"},
		},
		{
			name: "insteadOf rewrites the fetch URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"uses remote.origin.url, and a url.<base>.insteadOf rule", rules},
		},
		{
			name: "the first of several URLs is local",
			setup: [][]string{
				{"remote", "add", "origin", private},
				{"config", "--add", "remote.origin.url", network},
			},
			want: []string{"value 1 of the 2 values of remote.origin.url"},
		},
		{
			// Git fetches only from the first URL, and the push URLs hide the
			// others, so a later URL that remoteURLs could not read does not
			// stop the refusal.
			name: "a later URL contains white space",
			setup: [][]string{
				{"remote", "add", "origin", private},
				{"config", "--add", "remote.origin.url", "../secret two"},
				{"config", "remote.origin.pushurl", network},
			},
			want: []string{"value 1 of the 2 values of remote.origin.url"},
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
			for _, want := range tc.want {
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
