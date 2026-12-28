// Port of the tests in mj-core/src/remote_git.rs.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDisplayNetworkURLNormalizesGithubAndKeepsAlternateRoutes(t *testing.T) {
	for _, input := range []string{
		"git@github.com:BrokkAi/mjolnir.git",
		"git@github.com:BrokkAi/mjolnir",
		"github.com:BrokkAi/mjolnir.git",
		"ssh://git@github.com/BrokkAi/mjolnir",
		"https://github.com/BrokkAi/mjolnir",
		"https://GITHUB.COM/BrokkAi/mjolnir/",
		"http://github.com/BrokkAi/mjolnir",
		"https://user:token@github.com/BrokkAi/mjolnir",
	} {
		if got := DisplayNetworkURL(input); got != "https://github.com/BrokkAi/mjolnir.git" {
			t.Errorf("%s: %q", input, got)
		}
	}
	got := DisplayNetworkURLs([]string{
		"git@github.com:BrokkAi/mjolnir.git",
		"https://github.com/BrokkAi/mjolnir",
		"https://user:token@github.com/BrokkAi/mjolnir/",
		"ssh://git@ssh.github.com:443/BrokkAi/mjolnir.git",
		"ssh://git@github.com:22/BrokkAi/mjolnir.git",
		"https://user:secret@git.example/repo",
	})
	want := []string{
		"https://github.com/BrokkAi/mjolnir.git",
		"ssh://ssh.github.com:443/BrokkAi/mjolnir.git",
		"ssh://github.com:22/BrokkAi/mjolnir.git",
		"https://git.example/repo",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("display = %q", got)
	}
}

func TestGithubShorthandExpandsToHTTPS(t *testing.T) {
	github := "BrokkAi/hel"
	repository := ProjectRepository{ID: "repo", Github: &github, Destination: "repo"}
	source, err := ResolveRepository(&repository, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.FetchURL != "https://github.com/BrokkAi/hel.git" {
		t.Fatalf("fetch URL = %q", source.FetchURL)
	}
	if !slices.Equal(source.PushURLs, []string{"https://github.com/BrokkAi/hel.git"}) {
		t.Fatalf("push URLs = %q", source.PushURLs)
	}
}

// Hard-won: a2e8bd8e9: a GitHub token was withheld from a URL whose path the parser rejects.
func TestGithubHTTPSHostsAreRecognizedWhateverThePath(t *testing.T) {
	for _, url := range []string{
		"https://github.com/o/r",
		"https://github.com/acme/%72epo.git",
		"https://GITHUB.com/o/r",
		"https://github.com:443/o/r",
	} {
		if !IsGithubHTTPSURL(url) {
			t.Errorf("rejected %s", url)
		}
	}
	// The token goes only to GitHub's web host, over https, on its port.
	for _, url := range []string{
		"http://github.com/o/r",
		"https://github.com:444/o/r",
		"https://gist.github.com/o/r",
		"https://github.example.com/o/r",
		"https://notgithub.com/o/r",
		"https://github.com.example.com/o/r",
		"git@github.com:o/r.git",
		"ssh://git@github.com/o/r.git",
		"o/r",
	} {
		if IsGithubHTTPSURL(url) {
			t.Errorf("accepted %s", url)
		}
	}
}

func TestGithubRemoteParserSeparatesRealRemotesFromRelativePathsAndOtherHosts(t *testing.T) {
	// (input, result with shorthand allowed, whether only shorthand makes it
	// GitHub). Results read `owner/repo spelling host port`.
	table := []struct {
		input         string
		allowed       string
		shorthandOnly bool
	}{
		{"owner/repo", "owner/repo Shorthand GithubCom None", true},
		{"owner/repo.git", "owner/repo Shorthand GithubCom None", true},
		{"mirror/repo.git", "mirror/repo Shorthand GithubCom None", true},
		{"https://github.com/o/r", "o/r Https GithubCom None", false},
		{"https://github.com/o/r.git", "o/r Https GithubCom None", false},
		{"https://github.com/o/r/", "o/r Https GithubCom None", false},
		{"https://github.com/o/r/extra", "", false},
		{"http://github.com/o/r", "o/r Http GithubCom None", false},
		{"https://user:pass@github.com/o/r.git", "o/r Https GithubCom None", false},
		{"https://github.com:443/o/r", "o/r Https GithubCom None", false},
		{"https://github.com:444/o/r", "", false},
		{"http://github.com:443/o/r", "", false},
		{"git@github.com:o/r.git", "o/r Scp GithubCom None", false},
		{"github.com:o/r.git", "o/r Scp GithubCom None", false},
		{"ssh://git@github.com/o/r.git", "o/r Ssh GithubCom None", false},
		{"ssh://github.com/o/r.git", "o/r Ssh GithubCom None", false},
		{"ssh://git@github.com:22/o/r.git", "o/r Ssh GithubCom Some(22)", false},
		{"ssh://git@github.com:443/o/r.git", "", false},
		{"ssh://git@ssh.github.com:443/o/r.git", "o/r Ssh SshGithubCom Some(443)", false},
		{"ssh://ssh.github.com:443/o/r.git", "o/r Ssh SshGithubCom Some(443)", false},
		{"ssh://git@ssh.github.com/o/r", "", false},
		{"git@GitHub.com:O/R.git", "O/R Scp GithubCom None", false},
		{"https://GITHUB.com/O/R", "O/R Https GithubCom None", false},
		{"  git@github.com:o/r.git\n", "o/r Scp GithubCom None", false},
		{"./o/r", "", false},
		{"/o/r", "", false},
		{"https://github.com/o/r?x=1", "", false},
		{"https://github.com/o/r#readme", "", false},
		{"https://gist.github.com/o/r", "", false},
		{"https://github.example.com/o/r", "", false},
		{"https://notgithub.com/o/r", "", false},
		{"git@gitlab.com:o/r", "", false},
		{"git@ssh.github.com:o/r", "o/r Scp SshGithubCom None", false},
		{"alice@github.com:o/r", "", false},
		{"ssh://alice@github.com/o/r", "", false},
		{"git://github.com/o/r", "o/r Git GithubCom None", false},
		{"git://github.com:9418/o/r", "", false},
		{"git://gitlab.com/o/r", "", false},
		{"acme/widget/child", "", false},
		{"-o/r", "", false},
		{"o/r$", "", false},
	}
	describe := func(remote *GithubRemote) string {
		if remote == nil {
			return ""
		}
		port := "None"
		if remote.Port != nil {
			port = fmt.Sprintf("Some(%d)", *remote.Port)
		}
		return fmt.Sprintf("%s/%s %v %v %s", remote.Owner, remote.Repository, remote.Spelling, remote.Host, port)
	}
	for _, row := range table {
		if got := describe(ParseGithubRemote(row.input, ShorthandAllowed)); got != row.allowed {
			t.Errorf("%q with shorthand allowed = %q, want %q", row.input, got, row.allowed)
		}
		want := row.allowed
		if row.shorthandOnly {
			want = ""
		}
		if got := describe(ParseGithubRemote(row.input, ShorthandRejected)); got != want {
			t.Errorf("%q with shorthand rejected = %q, want %q", row.input, got, want)
		}
	}
}

func TestDefaultBranchRequiresSymbolicHeadAndCommit(t *testing.T) {
	output := CommandOutput{
		Status: 0,
		Stdout: []byte("ref: refs/heads/main\tHEAD\n0123456789012345678901234567890123456789\tHEAD\n"),
	}
	branch, err := parseDefaultBranch(&output)
	if err != nil || branch != "main" {
		t.Fatalf("branch = %q, %v", branch, err)
	}
	missingCommit := CommandOutput{Status: 0, Stdout: []byte("ref: refs/heads/main\tHEAD\n")}
	if _, err := parseDefaultBranch(&missingCommit); err == nil {
		t.Fatal("accepted a HEAD without a commit")
	}
}

func TestNetworkURLValidationRejectsLocalAndHelperEndpoints(t *testing.T) {
	for _, url := range []string{
		".",
		"./repo",
		"/tmp/repo",
		"file:/tmp/repo",
		"file:///tmp/repo",
		"ssh:/example/repo.git",
		"ext::foo",
		"helper::foo",
	} {
		if ValidateNetworkURL(url) == nil {
			t.Errorf("accepted %s", url)
		}
	}
	for _, url := range []string{
		"https://github.com/BrokkAi/hel.git",
		"ssh://git@example.com/repo.git",
		"git://example.com/repo.git",
		"git@example.com:org/repo.git",
		"git@example.com:path@[::1]:repo.git",
	} {
		if err := ValidateNetworkURL(url); err != nil {
			t.Errorf("rejected %s: %v", url, err)
		}
		if IsHostOnlyGitSource(url) {
			t.Errorf("classified %s as host-only", url)
		}
	}
	for _, url := range []string{
		"git://127.192.1.9/repo.git",
		"ssh://git@[::1]/repo.git",
		"git@LOCALHOST:repo.git",
	} {
		if err := ValidateNetworkURL(url); err != nil {
			t.Errorf("rejected %s: %v", url, err)
		}
		if !IsHostOnlyGitSource(url) {
			t.Errorf("missed host-only source %s", url)
		}
	}
	for _, url := range []string{"file:///tmp/repo", "relative/repo", `C:\git\repo`} {
		if ValidateNetworkURL(url) == nil {
			t.Errorf("accepted %s", url)
		}
		if !IsHostOnlyGitSource(url) {
			t.Errorf("missed host-only source %s", url)
		}
	}
}

func TestDisplayURLRemovesUserinfo(t *testing.T) {
	if got := DisplayURL("https://user:secret@example.com/repo.git"); got != "https://example.com/repo.git" {
		t.Fatalf("display = %q", got)
	}
	if got := DisplayURL("git@github.com:org/repo.git"); got != "github.com:org/repo.git" {
		t.Fatalf("display = %q", got)
	}
}

// Git origins lose a password, and an HTTP(S) user name, but keep an SSH
// login and every other byte as given: a rewritten path, host or port can
// name another repository. A configured source and a resolved one are
// stripped alike. Text the URL parser rejects is left as it is; each such
// spelling that still carries credentials is refused as a network source
// before anything records it.
func TestOriginCredentialsAreRemovedAndEverythingElseKeptAsGiven(t *testing.T) {
	for _, test := range []struct{ origin, want string }{
		{"https://user:token@Example.COM:443/a/./%7Eb/r.git?x=1#y", "https://Example.COM:443/a/./%7Eb/r.git?x=1#y"},
		{"https://user@example.com/repo", "https://example.com/repo"},
		{"https://user:@example.com/repo", "https://example.com/repo"},
		{"https://:pw@example.com/repo", "https://example.com/repo"},
		{"https:///u:t@example.com/r.git", "https:///example.com/r.git"},
		{"ssh://git:secret@host/srv/link/../repo.git", "ssh://git@host/srv/link/../repo.git"},
		{"ssh://git:secret@host/~/../repo.git", "ssh://git@host/~/../repo.git"},
		{"ssh://git:secret@host/a/%2e%2e/repo.git", "ssh://git@host/a/%2e%2e/repo.git"},
		{`ssh://git:pa\ss@host/r.git`, "ssh://git@host/r.git"},
		{"ssh://git:a:b@host/r.git", "ssh://git@host/r.git"},
		{"ssh://git:p@ss@host/r.git", "ssh://git@host/r.git"},
		{"ssh://git:pw@[::1]:22/r.git", "ssh://git@[::1]:22/r.git"},
		{"ssh://:pw@host/r.git", "ssh://host/r.git"},
		// An empty password is no password.
		{"ssh://git:@host/r.git", "ssh://git:@host/r.git"},
		{"ssh://git@host/r.git", "ssh://git@host/r.git"},
		{"git@host:org/r.git", "git@host:org/r.git"},
		{"file:///srv/repo.git", "file:///srv/repo.git"},
		{"/srv/repo.git", "/srv/repo.git"},
	} {
		got := RedactOriginCredentials(test.origin)
		if got != test.want {
			t.Errorf("RedactOriginCredentials(%q) = %q, want %q", test.origin, got, test.want)
		}
		if contains := OriginContainsCredentials(test.origin); contains != (test.want != test.origin) {
			t.Errorf("OriginContainsCredentials(%q) = %v", test.origin, contains)
		}
		if again := RedactOriginCredentials(got); again != got || OriginContainsCredentials(got) {
			t.Errorf("redacted %q still contains credentials (%q)", got, again)
		}
		if ValidateNetworkURL(test.origin) != nil {
			continue
		}
		source, stripped, err := ProjectSource(test.origin, ShorthandAllowed)
		if err != nil || source != test.want || stripped != (test.want != test.origin) {
			t.Errorf("ProjectSource(%q) = %q, %v, %v; want %q", test.origin, source, stripped, err, test.want)
		}
	}
	if source, stripped, err := ProjectSource("org/repo", ShorthandAllowed); err != nil || source != "org/repo" || stripped {
		t.Errorf("ProjectSource(org/repo) = %q, %v, %v", source, stripped, err)
	}
	for _, origin := range []string{
		"file://user:pw@host/srv/repo.git",
		"ssh://user:pw@/path",
		"https://user:pw@/path",
		"https://ci:secret@example.com:99999/r.git",
	} {
		if got := RedactOriginCredentials(origin); got != origin {
			t.Errorf("RedactOriginCredentials(%q) = %q, want it unchanged", origin, got)
		}
		if ValidateNetworkURL(origin) == nil {
			t.Errorf("accepted %q as a network source", origin)
		}
	}
}

// A displayed Git URL omits credentials, which a fetch URL may carry in its
// userinfo or its query (#2924, #2967). Stored identity keys keep the query;
// see TestGitRemoteKeepsTheIdentitiesStoredForEachRemoteSpelling.
func TestDisplayedGitURLsOmitCredentials(t *testing.T) {
	for _, test := range []struct{ source, want string }{
		{"https://ci:secret@gitlab.example.com/acme/lib.git?access_token=secret#top", "https://gitlab.example.com/acme/lib.git"},
		{"https://gitlab.example.com/acme/lib.git#secret", "https://gitlab.example.com/acme/lib.git"},
		{"https://github.com/BrokkAi/mjolnir.git?access_token=secret", "https://github.com/BrokkAi/mjolnir.git"},
		{"ssh://git@gitlab.example.com:2222/acme/lib.git", "ssh://gitlab.example.com:2222/acme/lib.git"},
		// Git sends `?` and `#` to an SSH server as part of the path.
		{"ssh://git@gitlab.example.com/srv/C#/lib.git?v=1", "ssh://gitlab.example.com/srv/C#/lib.git?v=1"},
		{"git@gitlab.example.com:acme/lib#1.git", "gitlab.example.com:acme/lib#1.git"},
		{"gitlab.example.com:acme/lib?1.git", "gitlab.example.com:acme/lib?1.git"},
		// Unparsable; the fallback still cuts the query.
		{"https://ci:secret@gitlab.example.com:99999/acme/lib.git?access_token=secret", "https://gitlab.example.com:99999/acme/lib.git"},
	} {
		if got := DisplayURL(test.source); got != test.want {
			t.Errorf("DisplayURL(%q) = %q, want %q", test.source, got, test.want)
		}
		if got := DisplayNetworkURL(test.source); got != test.want {
			t.Errorf("DisplayNetworkURL(%q) = %q, want %q", test.source, got, test.want)
		}
	}
	if got := DisplayNetworkURLs([]string{"https://git.example.com/r.git?access_token=a", "https://git.example.com/r.git?access_token=b"}); !slices.Equal(got, []string{"https://git.example.com/r.git"}) {
		t.Errorf("DisplayNetworkURLs = %q", got)
	}
	if err := ValidateNetworkURL("https://git.example.com/r.git?access_token=secret "); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("ValidateNetworkURL error = %v", err)
	}
	// Git drops the userinfo and the fragment from the URL it names.
	source := "https://ci:pw@git.example.com/r.git?access_token=secret#frag"
	for _, diagnostic := range []string{
		"fatal: unable to access 'https://git.example.com/r.git?access_token=secret/': refused",
		"fatal: unable to access 'https://ci:pw@git.example.com/r.git#frag': refused",
		"fatal: unable to access '" + source + "': refused",
	} {
		got := RedactGitDiagnostic(diagnostic, source)
		if strings.Contains(got, "secret") || strings.Contains(got, "pw@") || strings.Contains(got, "frag") || !strings.Contains(got, "https://git.example.com/r.git") {
			t.Errorf("RedactGitDiagnostic(%q) = %q", diagnostic, got)
		}
	}

}

// Git names the URL it could not reach without its userinfo or fragment and
// with `/` appended, so its message does not contain the source as written.
func TestDefaultBranchFailureOmitsQueryCredentials(t *testing.T) {
	t.Setenv("no_proxy", "*")
	t.Setenv("NO_PROXY", "*")
	source := ResolvedGitSource{Network: NetworkGitSource{FetchURL: "https://ci:pw@127.0.0.1:1/acme/repo.git?access_token=secret#frag"}}
	// A refused loopback connection fails at once; the bound only keeps a
	// broken environment from hanging the test.
	_, err := source.DefaultBranch(NewBoundedProcessExecutor(time.Minute))
	if err == nil {
		t.Fatal("reached a closed port")
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "pw@") || strings.Contains(err.Error(), "frag") || !strings.Contains(err.Error(), "https://127.0.0.1:1/acme/repo.git") {
		t.Fatalf("error = %v", err)
	}
}

// cancelledGit is a fakeGitExecutor whose caller has asked to stop.
type cancelledGit struct{ fakeGitExecutor }

func (cancelledGit) CancellationRequested() bool { return true }

// Reading a local checkout can fail because of the person's configuration or
// because Git or the file system did; only the first is a refusal, so the
// second reaches the daemon log and answers as a server failure (#2876).
func TestResolveRepositoryRefusesOnlyWhatThePersonCanFixInALocalCheckout(t *testing.T) {
	const generic = `repository "repo" needs valid default network Git remotes for an isolated session; configure a remote or use a raw local session`
	local := func(path string) ProjectRepository {
		return ProjectRepository{ID: "repo", Local: &path, Destination: "repo"}
	}
	networked := initializedTestRepository(t)
	runTestGit(t, networked, "remote", "add", "origin", "https://example.com/repo.git")
	crashed := fakeGitExecutor{execute: func(*CommandSpec) (CommandOutput, error) {
		return CommandOutput{}, errors.New("git: signal: killed")
	}}
	unreadable := failingGit(128, "fatal: unable to read tree 0123456789abcdef0123456789abcdef01234567")
	missing := filepath.Join(t.TempDir(), "gone")
	for _, failure := range []struct {
		name     string
		path     string
		executor CommandExecutor
		cause    error
	}{
		{"crashed", networked, crashed, nil},
		{"unreadable", networked, unreadable, nil},
		{"cancelled", networked, cancelledGit{crashed}, ErrOperationCancelled},
		{"cancelled, missing directory", missing, cancelledGit{crashed}, ErrOperationCancelled},
	} {
		repository := local(failure.path)
		_, err := ResolveRepository(&repository, failure.executor)
		if err == nil {
			t.Errorf("%s: resolved", failure.name)
			continue
		}
		if refusal, refused := RefusalOf(err); refused {
			t.Errorf("%s: refused with %q: %v", failure.name, refusal.Message(), err)
		}
		if failure.cause != nil && !errors.Is(err, failure.cause) {
			t.Errorf("%s: error %v is not %v", failure.name, err, failure.cause)
		}
	}

	noRemote := initializedTestRepository(t)
	localOnly := initializedTestRepository(t)
	runTestGit(t, localOnly, "remote", "add", "origin", "../local")
	stale := initializedTestRepository(t)
	runTestGit(t, stale, "remote", "add", "origin", "https://example.com/repo.git")
	runTestGit(t, stale, "config", "branch.main.remote", "missing")
	plain := t.TempDir()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"no remote":          noRemote,
		"local-only remote":  localOnly,
		"stale tracking":     stale,
		"not a repository":   plain,
		"missing directory":  missing,
		"file, not a folder": file,
	} {
		repository := local(path)
		_, err := ResolveRepository(&repository, ProcessExecutor{})
		refusal, refused := RefusalOf(err)
		if !refused {
			t.Errorf("%s: error is not a refusal: %v", name, err)
			continue
		}
		if refusal.Kind() != RefusalKindPrecondition || refusal.Message() != generic {
			t.Errorf("%s: refusal = %q", name, refusal.Message())
		}
	}
}

func TestGitURLsInResumeAndMovePreviews(t *testing.T) {
	const ssh = "git@github.com:o/r.git"
	const https = "https://github.com/o/r.git"
	const private = "https://user:password@github.com/o/r.git?token=x#fragment"
	source := private
	repository := ProjectRepository{Github: &source}
	if got := repository.SourceLabel(); got != https {
		t.Errorf("source label = %q", got)
	}
	push := []string{ssh, https + "?token=x", private}
	want := []string{"github.com:o/r.git", https, https}
	for fetch, displayed := range map[string]string{ssh: "github.com:o/r.git", private: https} {
		preview := RawConversionPreview{FetchURL: fetch, PushURLs: slices.Clone(push), UnpushedCommits: 1}
		summary := preview.SummaryLine()
		warning := strings.Join(preview.WarningLines(), " ")
		if !strings.Contains(summary, "Clone "+displayed+" ") || !strings.HasSuffix(summary, strings.Join(want, ", ")+".") || !strings.Contains(warning, displayed+" ") {
			t.Errorf("unexpected summary %q or warning %q", summary, warning)
		}
		wire, err := json.Marshal(preview)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{summary, warning, string(wire)} {
			if strings.Contains(value, "user:") || strings.Contains(value, "password") || strings.ContainsAny(value, "?#") {
				t.Errorf("unsanitized display %q", value)
			}
		}
		var decoded RawConversionPreview
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.FetchURL != displayed || !slices.Equal(decoded.PushURLs, want) {
			t.Errorf("unexpected preview %s", wire)
		}
		if preview.FetchURL != fetch || !slices.Equal(preview.PushURLs, push) {
			t.Fatal("display changed the URLs used for move confirmation")
		}
	}
	wire, err := json.Marshal(RawConversionPreview{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"push_urls":[]`) {
		t.Errorf("expected empty push list in %s", wire)
	}
}
