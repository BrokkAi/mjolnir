package core

import (
	"slices"
	"strings"
	"testing"
)

// The refusal of a remote URL that is not a network URL names the Git
// setting that produced it, and never the URL, which can name a private
// path or host.
func TestRemoteURLRefusalNamesTheSettingThatProducedTheURL(t *testing.T) {
	const network = "https://example.com/repo.git"
	const private = "../secret-repo"
	const privateBase = "../secret-base/"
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
			want: []string{"Value 2 of the 2 values of remote.origin.pushurl", "git config --fixed-value remote.origin.pushurl <network-url> <old-url>"},
		},
		{
			name: "a single push URL is local",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "remote.origin.pushurl", private},
			},
			want: []string{"Set remote.origin.pushurl to a network URL"},
		},
		{
			name: "insteadOf rewrites a push URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", "https://example.org/repo.git"},
				{"config", "remote.origin.pushurl", network},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"url.<base>.insteadOf", "remote.origin.pushurl"},
		},
		{
			name: "pushInsteadOf rewrites the URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".pushInsteadOf", "https://example.com/"},
			},
			want: []string{"url.<base>.pushInsteadOf", "remote.origin.url", "Set remote.origin.pushurl to a network URL"},
		},
		{
			name: "a separate push remote has a local URL and no push URL",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"remote", "add", "publish", private},
				{"config", "remote.pushDefault", "publish"},
			},
			want: []string{"remote.publish.url", "Set remote.publish.pushurl to a network URL"},
		},
		{
			name: "one of several URLs is local and the remote has no push URL",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "--add", "remote.origin.url", private},
			},
			want: []string{"every value of remote.origin.url, and value 2 of 2", "git config --fixed-value remote.origin.url <network-url> <old-url>", "set remote.origin.pushurl to a network URL"},
		},
		{
			name: "insteadOf rewrites a separate push remote's URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", "https://example.org/repo.git"},
				{"remote", "add", "publish", network},
				{"config", "remote.pushDefault", "publish"},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"url.<base>.insteadOf", "remote.publish.url", "Set remote.publish.pushurl to a network URL"},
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
			want: []string{"url.<base>.pushInsteadOf", "remote.publish.url", "Set remote.publish.pushurl to a network URL"},
		},
		{
			name: "insteadOf rewrites the fetch URL to a local path",
			setup: [][]string{
				{"remote", "add", "origin", network},
				{"config", "url." + privateBase + ".insteadOf", "https://example.com/"},
			},
			want: []string{"url.<base>.insteadOf", "remote.origin.url"},
		},
		{
			name: "the first of several URLs is local",
			setup: [][]string{
				{"remote", "add", "origin", private},
				{"config", "--add", "remote.origin.url", network},
			},
			want: []string{"Value 1 of the 2 values of remote.origin.url", "git config --fixed-value remote.origin.url <network-url> <old-url>"},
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
			for _, secret := range []string{"secret-repo", "secret-base"} {
				if strings.Contains(message, secret) {
					t.Errorf("refusal %q shows the private path", message)
				}
			}
		})
	}
}

// Git 2.46 and newer start a remote's URL list again after an empty value;
// older Git keeps the empty value as a URL. The Git these tests run may be
// either, so these cases replay what each prints.
func TestPushURLRefusalFollowsGitsURLListResets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pushurl  string
		url      string
		fetch    string
		version  string
		pushURLs []string
		want     string
	}{
		{
			name:     "a reset before the push URLs",
			pushurl:  "../old-secret\x00\x00https://example.com/push.git\x00../secret-repo\x00",
			pushURLs: []string{"https://example.com/push.git", "../secret-repo"},
			want:     "Value 4 of the 4 values of remote.origin.pushurl",
		},
		{
			name:     "a final reset leaves no push URL",
			pushurl:  "https://example.com/push.git\x00\x00",
			url:      "../secret-repo\x00",
			fetch:    "../secret-repo\n",
			version:  "git version 2.46.0\n",
			pushURLs: []string{"../secret-repo"},
			want:     "has no push URL setting, so Git pushes to remote.origin.url, which is not a network URL",
		},
		{
			name:     "older Git keeps a final empty value",
			pushurl:  "https://example.com/push.git\x00../secret-repo\x00\x00",
			version:  "git version 2.43.0\n",
			pushURLs: []string{"https://example.com/push.git", "../secret-repo"},
			want:     "Value 2 of the 3 values of remote.origin.pushurl",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
				args := command.Args[2:]
				switch {
				case slices.Equal(args, []string{"config", "--null", "--get-all", "remote.origin.pushurl"}):
					return CommandOutput{Stdout: []byte(tc.pushurl)}, nil
				case slices.Equal(args, []string{"config", "--null", "--get-all", "remote.origin.url"}):
					return CommandOutput{Stdout: []byte(tc.url)}, nil
				case slices.Equal(args, []string{"remote", "get-url", "--all", "origin"}):
					return CommandOutput{Stdout: []byte(tc.fetch)}, nil
				case slices.Equal(args, []string{"version"}):
					return CommandOutput{Stdout: []byte(tc.version)}, nil
				// No pushInsteadOf rules.
				case slices.Equal(args, []string{"config", "--null", "--get-regexp", `^url\..*\.pushinsteadof$`}):
					return CommandOutput{Status: 1}, nil
				}
				t.Fatalf("unexpected Git command %q", args)
				return CommandOutput{}, nil
			}}
			words, err := pushURLRefusal("/project", "origin", tc.pushURLs, len(tc.pushURLs)-1, executor)
			if err != nil {
				t.Fatal(err)
			}
			if message := words.English(); !strings.Contains(message, tc.want) || strings.Contains(message, "secret") {
				t.Fatalf("refusal = %q, want %q and no private path", message, tc.want)
			}
		})
	}
}
