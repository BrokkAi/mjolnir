// Port of mj-core/src/remote_git.rs.

// Resolve repository sources that can be used by a network-backed checkout.
//
// A source contains the URLs to put in the target repository's `origin`.
// Resolution is deliberately separate from discovering the default branch:
// reading a host checkout's configuration is local work, while asking a
// server what `HEAD` means is an explicit, bounded operation.
//
// Rust re-exports local_git::resolve_local_repository here; in package core
// it is ResolveLocalRepository.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// FinalizeManagedCheckout finalizes a managed checkout using its recorded
// immutable launch base. The caller supplies the command boundary (local Git
// or a target executor). Only legacy restores whose base object is already
// absent skip retention; their recorded markers retain the same meaning as
// before base refs existed.
func FinalizeManagedCheckout(base string, retainBase bool, run func(args []string) error) error {
	if base == "" {
		return errors.New("managed checkout has no immutable base commit")
	}
	// Git config is not a GC root when the launch commit becomes orphaned.
	if retainBase {
		if err := run([]string{"update-ref", HistoryCutoffBaseRef, base}); err != nil {
			return err
		}
	}
	for _, setting := range [][2]string{
		{"push.default", "current"},
		{"push.autoSetupRemote", "true"},
		{"remote.pushDefault", "origin"},
		{"remote.origin.mirror", "false"},
		{"mj.baseCommit", base},
		{"mj.remoteWorkspace", "true"},
	} {
		if err := run([]string{"config", "--local", "--replace-all", setting[0], setting[1]}); err != nil {
			return err
		}
	}
	return nil
}

// ExactCheckout is an immutable starting selection for one repository in a
// bundle. The API names it `at` and `branch`; the daemon picks the bundle's
// primary repository.
type ExactCheckout struct {
	RepositoryID string  `json:"repository_id"`
	Commit       string  `json:"commit"`
	Branch       *string `json:"branch,omitempty"`
	// The workspace holds `commit`, the diff base, and their ancestors, and
	// nothing later: it has no `origin` remote, remote-tracking refs, or tags,
	// and does not borrow objects from the clone cache. The API and `mj new`
	// name it `no_later_history`.
	NoLaterHistory bool `json:"no_later_history,omitempty"`
}

func (c *ExactCheckout) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "repository_id", "commit"); err != nil {
		return err
	}
	type wire ExactCheckout
	return unmarshalDenyUnknown(data, (*wire)(c))
}

func (c *ExactCheckout) Validate() error {
	if c.RepositoryID == "" {
		return errors.New("checkout repository_id is required")
	}
	if !IsObjectID(c.Commit) {
		return RefusalUnusablef("`at` must be a full nonzero commit object ID; `git rev-parse <revision>^{commit}` prints one")
	}
	if c.Branch != nil {
		if validateBranchName(*c.Branch) != nil {
			return RefusalUnusablef("`branch` %s is not a valid Git branch name", debugString(*c.Branch))
		}
		if *c.Branch == "HEAD" {
			return RefusalUnusablef("`branch` cannot be HEAD; name the branch to create, or omit `branch`")
		}
	}
	return nil
}

// NetworkGitSource is the network endpoints a target checkout should use for
// Git fetches and pushes. The first push URL is the primary destination; all
// configured push URLs are retained because Git intentionally supports
// pushing to several destinations.
type NetworkGitSource struct {
	FetchURL string   `json:"fetch_url"`
	PushURLs []string `json:"push_urls"`
}

// MarshalJSON writes no push URLs as `[]`, as serde writes an empty Vec.
func (s NetworkGitSource) MarshalJSON() ([]byte, error) {
	type wire NetworkGitSource
	value := wire(s)
	value.PushURLs = nonNilStrings(value.PushURLs)
	return SerdeJSON(value)
}

func (s *NetworkGitSource) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "fetch_url", "push_urls"); err != nil {
		return err
	}
	type wire NetworkGitSource
	return json.Unmarshal(data, (*wire)(s))
}

// ResolvedGitSource is the network source a repository resolves to and, for
// a checkout on this machine, where it was read. Only Network is stored or
// sent: a checkout's configuration applies only where the checkout is.
type ResolvedGitSource struct {
	Network NetworkGitSource
	// CredentialsRemoved describes only this reading. Only Network is stored or sent.
	CredentialsRemoved bool
	// Checkout and Remote name the checkout and the remote whose fetch URL
	// Network holds. Both are empty when no checkout configures the source,
	// as for a GitHub repository.
	Checkout string
	Remote   string
}

// DefaultBranch asks the server for the branch its symbolic `HEAD` names.
//
// A remote read from a checkout is asked by name inside that checkout, as a
// fetch there asks it: with the checkout's configuration, such as an
// `http.extraHeader` holding its credentials, and with its URL rewritten
// once. Network's fetch URL has already been rewritten, and asking it again
// would rewrite it again. A source without a checkout is asked by URL.
//
// This is the only network operation in this module. The supplied executor
// owns its timeout, cancellation, and subprocess supervision; this function
// only makes the command noninteractive and parses its bounded result.
func (s *ResolvedGitSource) DefaultBranch(executor CommandExecutor) (string, error) {
	if s.Checkout == "" || s.Remote == "" {
		return probeDefaultBranch("", s.Network.FetchURL, s.Network.FetchURL, executor, false)
	}
	return probeDefaultBranch(s.Checkout, s.Remote, s.Network.FetchURL, executor, false)
}

func resolvedNetworkSource(fetch string, pushes []string) ResolvedGitSource {
	cleanFetch := RedactOriginCredentials(fetch)
	removed := cleanFetch != fetch
	clean := make([]string, len(pushes))
	for i, push := range pushes {
		clean[i] = RedactOriginCredentials(push)
		removed = removed || clean[i] != push
	}
	return ResolvedGitSource{Network: NetworkGitSource{FetchURL: cleanFetch, PushURLs: clean}, CredentialsRemoved: removed}
}

// ResolveRepository returns the network source to store for a configured repository.
func ResolveRepository(repository *ProjectRepository, executor CommandExecutor) (NetworkGitSource, error) {
	source, err := ResolveRepositorySource(repository, executor)
	return source.Network, err
}

// ResolveRepositorySource resolves a configured repository without contacting its
// server.
//
// GitHub's `owner/repository` shorthand is expanded to the HTTPS clone URL.
// The default branch is intentionally not inferred here; callers that need
// it must make the separate ResolvedGitSource.DefaultBranch request.
func ResolveRepositorySource(repository *ProjectRepository, executor CommandExecutor) (ResolvedGitSource, error) {
	source, err := resolveRepository(repository, executor)
	if err == nil || repository.Local == nil || repository.Github != nil {
		return source, err
	}
	// A checkout the person must fix, including tracking this caller cannot
	// offer to repair, is refused so the reason travels to whoever asked for
	// the session instead of stopping at the daemon log. A failure to read
	// the checkout is not theirs to fix and stays unmarked.
	var repair LocalRemoteRepair
	if _, refused := RefusalOf(err); !refused && !errors.As(err, &repair) {
		return ResolvedGitSource{}, err
	}
	refusal := RefusalPreconditionf(
		"repository %s needs valid default network Git remotes for an isolated session; configure a remote or use a raw local session",
		debugString(repository.ID),
	)
	return ResolvedGitSource{}, fmt.Errorf("%w: %w", refusal, err)
}

// resolveRepository is ResolveRepository with a local checkout's failures as
// localCheckoutSource classifies them.
func resolveRepository(repository *ProjectRepository, executor CommandExecutor) (ResolvedGitSource, error) {
	if repository.GitRef != nil {
		return ResolvedGitSource{}, fmt.Errorf("repository %s sets obsolete `git_ref`; remove it so Hel can resolve the remote default branch", debugString(repository.ID))
	}
	switch {
	case repository.Github != nil && repository.Local == nil:
		fetchURL, err := ExpandGithubSource(*repository.Github)
		if err != nil {
			return ResolvedGitSource{}, err
		}
		return resolvedNetworkSource(fetchURL, []string{fetchURL}), nil
	case repository.Github == nil && repository.Local != nil:
		return localCheckoutSource(repository, executor)
	case repository.Github == nil && repository.Local == nil:
		return ResolvedGitSource{}, fmt.Errorf("repository %s has no configured Git source", debugString(repository.ID))
	}
	return ResolvedGitSource{}, fmt.Errorf("repository %s must configure exactly one of `github` or `local`", debugString(repository.ID))
}

// githubCredentialHelper answers Git's credential request for github.com
// from GH_TOKEN or GITHUB_TOKEN, then the GitHub CLI.
const githubCredentialHelper = `credential.https://github.com.helper=!f() { if [ "$1" = get ] && [ -n "${GH_TOKEN:-${GITHUB_TOKEN:-}}" ]; then printf '%s\n' username=x-access-token "password=${GH_TOKEN:-$GITHUB_TOKEN}"; else gh auth git-credential "$@"; fi; }; f`

// probeDefaultBranch asks repository, a URL, or the name of a remote of
// checkout when checkout is not empty, for the branch its HEAD names.
// fetchURL is the URL Git fetches it from: it decides credentials and names
// it in errors. A remote named in its checkout is reached with the checkout's
// configuration, such as an `http.extraHeader` holding its credentials, and
// its URL rewritten once, as a fetch there does.
func probeDefaultBranch(checkout string, repository string, fetchURL string, executor CommandExecutor, identityProbe bool) (string, error) {
	if err := ValidateNetworkURL(fetchURL); err != nil {
		return "", fmt.Errorf("invalid Git fetch URL %s: %w", DisplayURL(fetchURL), err)
	}
	if executor.CancellationRequested() {
		return "", fmt.Errorf("%w while resolving the remote default branch", ErrOperationCancelled)
	}

	args := []string{"ls-remote", "--symref", "--", repository, "HEAD"}
	if checkout != "" {
		args = append([]string{"-C", checkout}, args...)
	}
	command, err := UnattendedRemoteGit(fetchURL, NewCommandSpec("git", args), executor)
	if err != nil {
		return "", fmt.Errorf("could not resolve the default branch from %s: %s", DisplayURL(fetchURL), RedactGitDiagnostic(err.Error(), fetchURL))
	}
	command = command.WithPurpose("resolve remote default branch")
	command.identityProbe = identityProbe

	output, err := executor.Execute(&command)
	if err != nil {
		detail := RedactGitDiagnostic(err.Error(), fetchURL)
		return "", fmt.Errorf("could not resolve the default branch from %s: %s", DisplayURL(fetchURL), detail)
	}
	if executor.CancellationRequested() {
		return "", fmt.Errorf("%w while resolving the remote default branch", ErrOperationCancelled)
	}
	if output.Status != 0 {
		detail := RedactGitDiagnostic(strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "�")), fetchURL)
		if detail == "" {
			return "", fmt.Errorf("could not resolve the default branch from %s (Git exited with status %d)", DisplayURL(fetchURL), output.Status)
		}
		return "", fmt.Errorf("could not resolve the default branch from %s: %s", DisplayURL(fetchURL), detail)
	}
	branch, err := ParseDefaultBranch(&output)
	if err != nil {
		return "", fmt.Errorf("parse default branch advertised by %s: %w", DisplayURL(fetchURL), err)
	}
	return branch, nil
}

// UnattendedRemoteGit is command, a Git command that reaches url, prepared to
// run through executor with no one present (UnattendedNetworkGit), with
// GitHub token/CLI authentication scoped to it. url is the URL Git reaches,
// even when the command names a remote; use DisplayURL for diagnostics.
func UnattendedRemoteGit(url string, command CommandSpec, executor CommandExecutor) (CommandSpec, error) {
	if parsed, ok := parseRustURL(url); ok && parsed.scheme == "https" && parsed.hasHost && parsed.host == "github.com" {
		command.Args = append([]string{"-c", githubCredentialHelper}, command.Args...)
	}
	if err := UnattendedNetworkGit(&command, executor); err != nil {
		return CommandSpec{}, err
	}
	return command, nil
}

// ValidateNetworkURL validates that a Git endpoint uses a network transport.
//
// Git accepts local paths and several helper transports anywhere a remote
// URL is expected. They would make a target checkout depend on the
// controller's filesystem or execute an unbounded helper, so they are
// rejected here.
func ValidateNetworkURL(url string) error {
	_, _, err := networkURL(url, false)
	return err
}

// ProjectSource parses a project source and removes URL credentials (the
// userinfo of an HTTP(S) URL, the password of any other) before it can be
// saved. It returns the accepted spelling verbatim except for those
// credentials; stripped reports that credentials were removed (Rust's
// Cow::Owned).
func ProjectSource(source string, shorthand Shorthand) (accepted string, stripped bool, err error) {
	source = strings.TrimSpace(source)
	if remote := ParseGithubRemote(source, shorthand); remote != nil && remote.Spelling == GithubSpellingShorthand {
		return source, false, nil
	}
	return networkURL(source, true)
}

// SSHLogin is the SSH login in an accepted Git URL. An empty login uses SSH
// configuration. false when the source names no SSH login at all.
func SSHLogin(source string) (string, bool) {
	if strings.Contains(source, "://") {
		parsed, ok := parseRustURL(source)
		if !ok || parsed.scheme != "ssh" {
			return "", false
		}
		return parsed.username, true
	}
	authority, _, found := strings.Cut(source, ":")
	if !found {
		return "", false
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		return authority[:at], true
	}
	return "", true
}

// ProjectSourceName is a label derived from the repository path,
// independent of HTTP query data.
func ProjectSourceName(source string) (string, bool) {
	if remote := ParseGithubRemote(source, ShorthandAllowed); remote != nil {
		return remote.Repository, true
	}
	path := source
	if strings.Contains(source, "://") {
		if parsed, ok := parseRustURL(source); ok {
			path = parsed.path
		}
	}
	path = strings.TrimRight(path, "/")
	for strings.HasSuffix(path, ".git") {
		path = strings.TrimSuffix(path, ".git")
	}
	name := path[strings.LastIndexAny(path, "/:")+1:]
	if name == "" {
		return "", false
	}
	return name, true
}

// GitURLCredentialsRemoved tells the person that credentials were taken out
// of a Git URL they gave. Routes word it for their reader; logs use English.
func GitURLCredentialsRemoved() l10n.Message {
	return l10n.Msg("Removed credentials from the Git URL. Configure Git credentials on the target.")
}

// networkURL validates a network Git URL. With stripCredentials it removes
// what RedactOriginCredentials removes, the userinfo of an HTTP(S) URL and
// the password of any other URL, keeping the rest exactly as entered;
// stripped reports that it did (Rust's Cow::Owned).
func networkURL(url string, stripCredentials bool) (accepted string, stripped bool, err error) {
	value := strings.TrimSpace(url)
	if value == "" {
		return "", false, l10n.NewError("Git URL is empty")
	}
	if value != url || strings.HasPrefix(value, "-") || strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return "", false, l10n.NewError("Git URL %s contains invalid whitespace or option syntax", DisplayURL(value))
	}
	if LooksLikePath(value) {
		return "", false, l10n.NewError("Git URL %s is a local repository path", DisplayURL(value))
	}
	for _, prefix := range []string{"ext::", "helper::", "local::", "fd::"} {
		if strings.HasPrefix(value, prefix) {
			return "", false, l10n.NewError("Git URL %s uses a local or helper transport", DisplayURL(value))
		}
	}

	if !strings.Contains(value, "://") {
		if scheme, _, found := strings.Cut(value, ":"); found {
			switch ASCIILowercase(scheme) {
			case "file", "ext", "helper", "local", "fd", "http", "https", "ssh", "git":
				return "", false, l10n.NewError("Git URL %s uses an unsupported non-network or malformed URL transport", DisplayURL(value))
			}
		}
	}

	if strings.Contains(value, "://") {
		parsed, err := parseRustURLWithError(value)
		if err != nil {
			return "", false, l10n.NewError("parse Git URL %s: %s", DisplayURL(value), err)
		}
		scheme := parsed.scheme
		switch scheme {
		case "http", "https", "ssh", "git":
		default:
			return "", false, l10n.NewError("Git URL %s does not use a supported network transport", DisplayURL(value))
		}
		if !parsed.hasHost {
			return "", false, l10n.NewError("Git URL %s does not use a supported network transport", DisplayURL(value))
		}
		if stripCredentials {
			if clean, stripped := parsed.withoutCredentials(); stripped {
				return clean, true, nil
			}
		}
		return value, false, nil
	}

	// The remaining network spelling Git accepts is scp-like SSH, for
	// example `git@github.com:owner/repository.git`. A path without a colon
	// is a local path and is rejected.
	host, remotePath, found := strings.Cut(value, ":")
	if !found {
		return "", false, l10n.NewError("Git URL %s is a local repository path", DisplayURL(value))
	}
	if host == "" || remotePath == "" || strings.HasPrefix(host, ".") || strings.Contains(host, "/") ||
		strings.Contains(host, `\`) || (strings.Contains(host, "@") && strings.HasSuffix(host, "@")) {
		return "", false, l10n.NewError("Git URL %s is not a valid scp-style SSH endpoint", DisplayURL(value))
	}
	if at := strings.LastIndex(host, "@"); at >= 0 && (host[:at] == "" || host[at+1:] == "") {
		return "", false, l10n.NewError("Git URL %s is not a valid scp-style SSH endpoint", DisplayURL(value))
	}
	if strings.HasPrefix(remotePath, ":") {
		return "", false, l10n.NewError("Git URL %s uses an unsupported helper transport", DisplayURL(value))
	}
	return value, false, nil
}

// IsHostOnlyGitSource reports whether a Git source names the host's
// filesystem or loopback network. Bundle validation rejects local paths and
// file URLs before checkout.
func IsHostOnlyGitSource(source string) bool {
	source = strings.TrimSpace(source)
	if LooksLikePath(source) {
		return true
	}
	if strings.Contains(source, "://") || (len(source) >= 5 && asciiEqualFold(source[:5], "file:")) {
		parsed, ok := parseRustURL(source)
		return ok && (parsed.scheme == "file" || (parsed.hasHost && isLoopbackGitHost(parsed.host)))
	}
	authority, _, found := strings.Cut(source, ":")
	if !found {
		return true // Git interprets a bare name as a relative filesystem path.
	}
	if strings.ContainsAny(authority, `/\`) {
		return true
	}
	host := authority[strings.LastIndex(authority, "@")+1:]
	if strings.HasPrefix(host, "[") {
		// Git recognizes the colon after a bracketed IPv6 host as the path separator.
		endpoint := source[len(authority)-len(host):]
		bracketed, _, found := strings.Cut(endpoint, "]:")
		return found && isLoopbackGitHost(bracketed)
	}
	return isLoopbackGitHost(host)
}

func isLoopbackGitHost(host string) bool {
	host = strings.TrimRight(strings.TrimLeft(host, "["), "]")
	if asciiEqualFold(strings.TrimRight(host, "."), "localhost") {
		return true
	}
	// Rust's IpAddr parser: no zones; an IPv6 address is loopback only as ::1.
	address, err := netip.ParseAddr(host)
	if err != nil || address.Zone() != "" {
		return false
	}
	if address.Is6() {
		return address == netip.IPv6Loopback()
	}
	return address.IsLoopback()
}

// asciiEqualFold is Rust's `str::eq_ignore_ascii_case`.
func asciiEqualFold(left, right string) bool {
	return len(left) == len(right) && ASCIILowercase(left) == ASCIILowercase(right)
}

// DisplayURL is a Git URL for people to read: diagnostics, errors, previews
// and links. It removes the userinfo of a URL or scp-style SSH spelling and
// the query and fragment of an HTTP(S) URL, where a fetch URL can carry an
// access token. Git passes a `?` or `#` in any other spelling to the server
// as part of the path, so those are kept.
func DisplayURL(url string) string {
	// The URL parser reads a drive letter as a scheme and lowercases it.
	if IsWindowsAbsolute(url) {
		return url
	}
	display := withoutUserinfo(url)
	if start := httpQueryStart(display); start >= 0 {
		display = display[:start]
	}
	return display
}

// httpQueryStart is where the query or fragment of an HTTP(S) URL begins in
// url, or -1 when url is not HTTP(S) or has neither.
func httpQueryStart(url string) int {
	scheme, rest, found := strings.Cut(url, "://")
	if !found || (!asciiEqualFold(scheme, "http") && !asciiEqualFold(scheme, "https")) {
		return -1
	}
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		return len(scheme) + len("://") + end
	}
	return -1
}

// withoutUserinfo removes the userinfo of a URL, as the URL parser
// serializes it, or of an scp-style SSH spelling. Stored repository identity
// keys are built from it, so it keeps a URL's query and fragment; show
// DisplayURL instead.
func withoutUserinfo(url string) string {
	if parsed, ok := parseRustURL(url); ok {
		parsed.username = ""
		parsed.password = nil
		return parsed.String()
	}

	if schemeEnd := strings.Index(url, "://"); schemeEnd >= 0 {
		authorityStart := schemeEnd + 3
		authorityEnd := len(url)
		if offset := strings.IndexAny(url[authorityStart:], "/?#"); offset >= 0 {
			authorityEnd = authorityStart + offset
		}
		if at := strings.LastIndex(url[authorityStart:authorityEnd], "@"); at >= 0 {
			at += authorityStart
			return url[:authorityStart] + url[at+1:]
		}
	} else if colon := strings.Index(url, ":"); colon >= 0 {
		authority := url[:colon]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			return url[at+1:colon] + url[colon:]
		}
	}
	return url
}

// A fetch by remote name, a redirect or a submodule may name an HTTP URL
// that the caller never saw. Only scan diagnostics, never raw command output.
var diagnosticHTTPURL = regexp.MustCompile(`(?i)https?://[^\s"<>]*[?#@][^\s"<>]*`)

// RedactGitDiagnostic strips credentials from URLs in command diagnostics.
// Give it known sources too so it can remove detached queries and fragments.
func RedactGitDiagnostic(text string, sources ...string) string {
	for _, source := range sources {
		text = redactGitSource(text, source)
	}
	return diagnosticHTTPURL.ReplaceAllStringFunc(text, func(match string) string {
		// Git quotes URLs with apostrophes, which can also occur inside a URL.
		url := strings.TrimRight(match, "':")
		return DisplayURL(url) + match[len(url):]
	})
}

// Git may omit the userinfo or fragment and append / or /info/refs.
func redactGitSource(text, source string) string {
	display := DisplayURL(source)
	text = strings.ReplaceAll(text, source, display)
	start := httpQueryStart(source)
	if start < 0 {
		return text
	}
	if address := source[:start]; address != display {
		text = strings.ReplaceAll(text, address, display)
	}
	// A lone `?` or `#` is no secret, and removing it everywhere would garble the text.
	remove := func(part string) {
		if len(part) > 1 {
			text = strings.ReplaceAll(text, part, "")
		}
	}
	tail := source[start:]
	remove(tail)
	if query, fragment, both := strings.Cut(tail, "#"); both {
		remove(query)
		remove("#" + fragment)
	}
	return text
}

func ExpandGithubSource(source string) (string, error) {
	source = strings.TrimSpace(source)
	shorthand := !strings.Contains(source, "://") && !strings.Contains(source, "@") &&
		!strings.Contains(source, ":") && strings.Contains(source, "/")
	expanded := source
	if shorthand {
		owner, repository, ok := GithubOwnerRepo(source)
		if !ok {
			return "", fmt.Errorf("invalid GitHub owner/repository %s", debugString(source))
		}
		expanded = fmt.Sprintf("https://github.com/%s/%s.git", owner, repository)
	}
	if err := ValidateNetworkURL(expanded); err != nil {
		return "", fmt.Errorf("invalid configured GitHub source %s: %w", DisplayURL(expanded), err)
	}
	return expanded, nil
}

// CanonicalGithubHTTPSURL is `https://github.com/{owner}/{repository}.git`
// for a remote on GitHub's default endpoint.
func CanonicalGithubHTTPSURL(source string, shorthand Shorthand) (string, bool) {
	remote := ParseGithubRemote(source, shorthand)
	if remote == nil || !remote.IsDefaultEndpoint() {
		return "", false
	}
	return fmt.Sprintf("https://github.com/%s/%s.git", remote.Owner, remote.Repository), true
}

// DisplayNetworkURL returns a sanitized, normalized URL for user-facing
// clone/push previews.
//
// Default-endpoint GitHub remotes are shown as
// `https://github.com/{owner}/{repository}.git` (stripping any userinfo and
// unifying SSH/HTTPS/suffix spellings) without altering operational URLs
// passed to Git. Other remotes use DisplayURL.
func DisplayNetworkURL(url string) string {
	sanitized := DisplayURL(strings.TrimSpace(url))
	if canonical, ok := CanonicalGithubHTTPSURL(sanitized, ShorthandRejected); ok {
		return canonical
	}
	return sanitized
}

// DisplayNetworkURLs sanitizes, normalizes, and deduplicates a list of
// user-facing remote URLs while preserving first-seen order.
func DisplayNetworkURLs(urls []string) []string {
	seen := map[string]bool{}
	displayed := []string{}
	for _, url := range urls {
		url = DisplayNetworkURL(url)
		if !seen[url] {
			seen[url] = true
			displayed = append(displayed, url)
		}
	}
	return displayed
}

// Shorthand is whether ParseGithubRemote accepts a bare `owner/repository`.
//
// Text typed into a `github =` setting, the CLI or the API may be shorthand.
// Text read from `git config remote.origin.url` may not: there `mirror/repo`
// is a relative filesystem path, not GitHub.
type Shorthand int

const (
	ShorthandAllowed Shorthand = iota
	ShorthandRejected
)

// GithubSpelling is how a GitHub remote was written.
type GithubSpelling int

const (
	// A bare `owner/repository`.
	GithubSpellingShorthand GithubSpelling = iota
	GithubSpellingHTTPS
	GithubSpellingHTTP
	// `[git@]github.com:owner/repository`.
	GithubSpellingScp
	// `ssh://[git@]host[:port]/owner/repository`.
	GithubSpellingSSH
	// `git://github.com/owner/repository`. GitHub stopped serving the
	// protocol in 2022, but an older remote may still be written this way.
	GithubSpellingGit
)

// String is the Rust variant name, as `{:?}` prints it.
func (s GithubSpelling) String() string { //l10n:ignore debug form for logs and test failures
	switch s {
	case GithubSpellingShorthand:
		return "Shorthand"
	case GithubSpellingHTTPS:
		return "Https"
	case GithubSpellingHTTP:
		return "Http"
	case GithubSpellingScp:
		return "Scp"
	case GithubSpellingSSH:
		return "Ssh"
	case GithubSpellingGit:
		return "Git"
	}
	return fmt.Sprintf("GithubSpelling(%d)", int(s))
}

// GithubHost is which GitHub host a remote names.
type GithubHost int

const (
	// `github.com`, and shorthand, which means `github.com`.
	GithubHostGithubCom GithubHost = iota
	// `ssh.github.com`, GitHub's SSH endpoint on port 443.
	GithubHostSSHGithubCom
)

// String is the Rust variant name, as `{:?}` prints it.
func (h GithubHost) String() string { //l10n:ignore debug form for logs and test failures
	switch h {
	case GithubHostGithubCom:
		return "GithubCom"
	case GithubHostSSHGithubCom:
		return "SshGithubCom"
	}
	return fmt.Sprintf("GithubHost(%d)", int(h))
}

// GithubRemote is a remote that names a repository on GitHub. Owner and
// repository keep the case they were written in; callers that compare
// case-insensitively lower them.
type GithubRemote struct {
	Owner      string
	Repository string
	Spelling   GithubSpelling
	Host       GithubHost
	// A port written in the remote that is not the scheme's default. The
	// default ports of `http` and `https` are never reported.
	Port *uint16
}

// IsDefaultEndpoint is whether the remote names GitHub's main endpoint
// without an explicit port. `ssh://git@github.com:22/...` and
// `ssh.github.com` are the same repository over another route, and
// identities keep them apart, as they do for `git://`, which was never a
// GitHub identity.
func (r *GithubRemote) IsDefaultEndpoint() bool {
	return r.Host == GithubHostGithubCom && r.Port == nil && r.Spelling != GithubSpellingGit
}

// GithubSSHRewritePrefixes is the two SSH spellings Git can rewrite to HTTPS
// with `url.https://github.com/.insteadOf`.
var GithubSSHRewritePrefixes = [2]string{"git@github.com:", "ssh://git@github.com/"}

// UsesGithubSSHRewritePrefix is whether `remote` begins with one of
// GithubSSHRewritePrefixes, which is exactly when such a rewrite applies to
// it.
func UsesGithubSSHRewritePrefix(remote string) bool {
	for _, prefix := range GithubSSHRewritePrefixes {
		if strings.HasPrefix(remote, prefix) {
			return true
		}
	}
	return false
}

// ParseGithubRemote parses a GitHub remote: `owner/repository` (with
// ShorthandAllowed), `https://` and `http://` URLs for `github.com` (userinfo
// ignored), `[git@]github.com:owner/repository`, `ssh://[git@]github.com[:22]/...`,
// and `ssh://[git@]ssh.github.com:443/...`. The host is case-insensitive. A
// trailing `/` and one `.git` are removed. Other hosts, ports, schemes, SSH
// users, extra path segments, queries and fragments return nil, as do owner
// or repository names GitHub cannot have.
func ParseGithubRemote(source string, shorthand Shorthand) *GithubRemote {
	source = strings.TrimSpace(source)
	var (
		spelling GithubSpelling
		host     GithubHost
		port     *uint16
		path     string
	)
	if strings.Contains(source, "://") {
		url, ok := parseRustURL(source)
		if !ok || url.query != nil || url.fragment != nil || !url.hasHost {
			return nil
		}
		hostName := url.host
		switch url.scheme {
		case "https", "http":
			spelling = GithubSpellingHTTPS
			if url.scheme == "http" {
				spelling = GithubSpellingHTTP
			}
			if !isGithubWebHost(url) {
				return nil
			}
			host = GithubHostGithubCom
		case "ssh":
			if (url.username != "" && url.username != "git") || url.password != nil {
				return nil
			}
			var portOK bool
			switch {
			case strings.EqualFold(hostName, "github.com"):
				host = GithubHostGithubCom
				portOK = url.port == nil || *url.port == 22
			case strings.EqualFold(hostName, "ssh.github.com"):
				host = GithubHostSSHGithubCom
				portOK = url.port != nil && *url.port == 443
			default:
				return nil
			}
			if !portOK {
				return nil
			}
			spelling = GithubSpellingSSH
			port = url.port
		case "git":
			if !strings.EqualFold(hostName, "github.com") || url.port != nil || url.username != "" || url.password != nil {
				return nil
			}
			spelling, host = GithubSpellingGit, GithubHostGithubCom
		default:
			return nil
		}
		stripped, found := strings.CutPrefix(url.path, "/")
		if !found {
			return nil
		}
		path = stripped
	} else if authority, rest, found := strings.Cut(source, ":"); found {
		hostName := authority
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			if authority[:at] != "git" {
				return nil
			}
			hostName = authority[at+1:]
		}
		// `ssh.github.com` is GitHub's SSH-over-443 endpoint; the person's
		// SSH configuration selects the port for this spelling.
		switch {
		case strings.EqualFold(hostName, "github.com"):
			host = GithubHostGithubCom
		case strings.EqualFold(hostName, "ssh.github.com"):
			host = GithubHostSSHGithubCom
		default:
			return nil
		}
		spelling, path = GithubSpellingScp, rest
	} else if shorthand == ShorthandAllowed && !strings.Contains(source, "@") {
		spelling, host, path = GithubSpellingShorthand, GithubHostGithubCom, source
	} else {
		return nil
	}

	path = strings.TrimRight(path, "/")
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || !ValidGithubOwnerLogin(parts[0]) || !validGithubRepositoryName(parts[1]) {
		return nil
	}
	return &GithubRemote{Owner: parts[0], Repository: parts[1], Spelling: spelling, Host: host, Port: port}
}

// isGithubWebHost is whether `url` names GitHub's web host on its default
// port. Rust's `url::Url` drops a scheme's default port, so `:443` on https
// counts as no port.
func isGithubWebHost(url *rustURL) bool {
	return url.port == nil && url.hasHost && strings.EqualFold(url.host, "github.com")
}

// IsGithubHTTPSURL is whether `source` is an https URL on GitHub's web host,
// whatever its path. Authentication follows the server, so a caller deciding
// whether to send a GitHub token must not depend on the path being a
// repository name ParseGithubRemote accepts, such as one written with
// percent escapes.
func IsGithubHTTPSURL(source string) bool {
	url, ok := parseRustURL(strings.TrimSpace(source))
	return ok && url.scheme == "https" && isGithubWebHost(url)
}

// GithubTokenCredentialConfig is `git -c` arguments that answer credential
// requests for GitHub's web hosts with the token in the child's `GH_TOKEN`.
// Git matches a scoped helper against the server it actually contacts, so a
// host whose Git configuration rewrites github.com (`url.*.insteadOf`) to a
// mirror never sees the token, and the host's own helpers still answer for
// the mirror. The empty value first clears any host helper scoped to the
// same URL.
func GithubTokenCredentialConfig() []string {
	var args []string
	for _, entry := range GithubCredentialHelperConfig(GithubTokenCredentialHelper) {
		args = append(args, "-c", entry[0]+"="+entry[1])
	}
	return args
}

// GithubTokenCredentialHelper is the Git credential helper that answers with
// the token in its environment's `GH_TOKEN`.
const GithubTokenCredentialHelper = `!f() { if [ "$1" = get ]; then printf '%s\n' username=x-access-token "password=$GH_TOKEN"; fi; }; f`

// GithubCredentialHelperConfig is the Git configuration, as key and value,
// that makes helper the only credential helper for GitHub's web hosts. An
// empty helper first clears every helper Git read before it, so these must be
// the last helpers Git reads.
func GithubCredentialHelperConfig(helper string) [][2]string {
	var entries [][2]string
	for _, host := range []string{"github.com", "gist.github.com"} {
		key := "credential.https://" + host + ".helper"
		entries = append(entries, [2]string{key, ""}, [2]string{key, helper})
	}
	return entries
}

// BranchPushGithubCredentialEnv names, in a branch push's environment, the
// BranchPushGithubCredential the push uses. The session's `gh` launcher
// follows it instead of reading the stored token, so a hook that runs `gh`
// uses the push's credential (#3200).
const BranchPushGithubCredentialEnv = "MJ_BRANCH_PUSH_GITHUB_CREDENTIAL"

// BranchPushGithubCredential is the GitHub credential the daemon gives a
// branch push (`hel worker push-branch --github-credential`), in place of the
// session's stored copy, which a failed removal or replacement can leave
// behind (#3156).
type BranchPushGithubCredential string

const (
	// BranchPushGithubToken: the session's token, alone on the push's
	// standard input.
	BranchPushGithubToken BranchPushGithubCredential = "token"
	// BranchPushGithubTargetLogin: the session holds no token, so GitHub
	// requests use the target's own `gh` login, as the session's `gh` does
	// then (#2938).
	BranchPushGithubTargetLogin BranchPushGithubCredential = "target-login"
	// BranchPushGithubNone: the daemon could not tell which token the
	// session holds, so GitHub requests get no credential.
	BranchPushGithubNone BranchPushGithubCredential = "none"
)

// BranchPushGithubCredentials are the values of BranchPushGithubCredential.
var BranchPushGithubCredentials = []string{string(BranchPushGithubToken), string(BranchPushGithubTargetLogin), string(BranchPushGithubNone)}

// GithubOwnerRepo is the owner and repository of a GitHub source, in the
// case written. Accepts the spellings ResolveRepository does, including
// `owner/repository`.
func GithubOwnerRepo(source string) (string, string, bool) {
	remote := ParseGithubRemote(source, ShorthandAllowed)
	if remote == nil {
		return "", "", false
	}
	return remote.Owner, remote.Repository, true
}

func validGithubRepositoryName(repository string) bool {
	if repository == "" || len(repository) > 100 || repository == "." || repository == ".." {
		return false
	}
	for i := 0; i < len(repository); i++ {
		b := repository[i]
		isAlnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlnum && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

func networkGitOutput(output *CommandOutput) (*string, *string, error) {
	if !utf8.Valid(output.Stdout) {
		return nil, nil, errors.New("decode `git ls-remote` output: stream did not contain valid UTF-8")
	}
	var branch, commit *string
	for _, line := range rustLines(string(output.Stdout)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if rest, found := strings.CutPrefix(line, "ref:"); found {
			fields := strings.Fields(rest)
			if len(fields) == 2 && fields[1] == "HEAD" {
				candidate, found := strings.CutPrefix(fields[0], "refs/heads/")
				if !found {
					continue
				}
				previous := branch
				branch = &candidate
				if previous != nil {
					return nil, nil, errors.New("remote HEAD advertises multiple default branches")
				}
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == "HEAD" {
			previous := commit
			value := fields[0]
			commit = &value
			if previous != nil {
				return nil, nil, errors.New("remote HEAD advertises multiple commit ids")
			}
		}
	}
	return branch, commit, nil
}

// AdvertisedGitTips maps each branch or peeled tag tip to a fetchable
// name in ls-remote output. HEAD is separate because a fresh clone also
// fetches a detached HEAD, while imports only rely on branches and tags.
func AdvertisedGitTips(output string) (byID map[string]string, head string) {
	refs := make(map[string]string)
	for _, line := range rustLines(output) {
		oid, ref, ok := strings.Cut(line, "\t")
		if !ok || !IsObjectID(oid) {
			continue
		}
		if ref == "HEAD" {
			head = oid
			continue
		}
		if !(strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/")) {
			continue
		}
		name, peeled := strings.CutSuffix(ref, "^{}")
		if peeled || refs[name] == "" {
			refs[name] = oid
		}
	}
	byID = make(map[string]string)
	for name, oid := range refs {
		if prev := byID[oid]; prev == "" || name < prev {
			byID[oid] = name
		}
	}
	return byID, head
}

// rustLines is Rust's `str::lines`: lines split on `\n`, each without a
// trailing `\r`, and no empty last line after a final newline.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// NoUsableDefaultBranch reports a successful query with no usable symbolic HEAD.
func NoUsableDefaultBranch() Refusal {
	return RefusalPreconditionf("The remote has no usable default branch. Set its default branch to a valid branch with at least one commit.")
}

// ParseDefaultBranch reads HEAD from a successful git ls-remote --symref.
func ParseDefaultBranch(output *CommandOutput) (string, error) {
	branch, commit, err := networkGitOutput(output)
	if err != nil {
		return "", err
	}
	switch {
	case commit != nil && !IsObjectID(*commit):
		return "", errors.New("remote advertised an invalid commit id for HEAD")
	case branch == nil:
		err = errors.New("remote did not advertise a symbolic HEAD branch")
	case commit == nil:
		err = errors.New("remote did not advertise a commit for HEAD")
	default:
		err = validateBranchName(*branch)
	}
	if err != nil {
		return "", NoUsableDefaultBranch().Wrap(err)
	}
	return *branch, nil
}

func validateBranchName(branch string) error {
	invalid := branch == "" ||
		strings.HasPrefix(branch, "-") ||
		strings.HasPrefix(branch, "/") ||
		strings.HasSuffix(branch, "/") ||
		strings.HasPrefix(branch, ".") ||
		strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") ||
		strings.Contains(branch, "//") ||
		strings.Contains(branch, "@{") ||
		branch == "@" ||
		strings.IndexFunc(branch, func(c rune) bool {
			return unicode.IsControl(c) || unicode.IsSpace(c) || strings.ContainsRune(`~^:?*[\`, c)
		}) >= 0
	if !invalid {
		for _, part := range strings.Split(branch, "/") {
			if part == "." || part == ".." || strings.HasSuffix(part, ".lock") {
				invalid = true
				break
			}
		}
	}
	if invalid {
		return errors.New("remote advertised an invalid default branch name")
	}
	return nil
}

// IsObjectID is whether value is a full SHA-1 or SHA-256 Git object id other
// than the null id.
func IsObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	nonzero := false
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
			return false
		}
		nonzero = nonzero || b != '0'
	}
	return nonzero
}

func isWindowsAbsolutePath(value string) bool {
	if len(value) < 3 {
		return false
	}
	first := value[0]
	return ((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) &&
		value[1] == ':' && (value[2] == '/' || value[2] == '\\')
}

// rustURL is a URL as Rust's `url` crate (the WHATWG URL standard) parses
// it, for the parts this module reads: the scheme and host lowercased where
// the standard does, a scheme's default port dropped, dot segments resolved,
// and `Url::to_string`'s serialization. Go's net/url keeps the text as
// written and accepts relative references, so it cannot decide these
// questions the same way.
type rustURL struct {
	scheme   string
	username string
	password *string
	// hasAuthority is whether the serialization has `//`.
	hasAuthority bool
	hasHost      bool
	host         string
	port         *uint16
	path         string
	query        *string
	fragment     *string
	// text is the input as parsed, after leading and trailing spaces and
	// every tab and newline were removed; userinfo locates the authority's
	// `userinfo@` in it, nil when the authority has none.
	text     string
	userinfo *urlUserinfoSpan
}

// urlUserinfoSpan is where `userinfo@` lies in rustURL.text: start is its
// first byte, colon the first `:` in it (-1 without one) and at the `@`
// that ends it.
type urlUserinfoSpan struct{ start, colon, at int }

// withoutCredentials is the parsed text with its credentials removed and
// every other byte as given: the userinfo of an HTTP(S) URL, and the
// password of any other URL (with the `@` too when its login is empty). An
// SSH login is an account, not a secret, and an empty password is no
// password. stripped is false when there is nothing to remove.
func (u *rustURL) withoutCredentials() (text string, stripped bool) {
	info := u.userinfo
	if info == nil || !u.hasHost || u.host == "" || u.scheme == "file" {
		return "", false
	}
	switch {
	case u.scheme == "http" || u.scheme == "https":
		if u.username == "" && u.password == nil {
			return "", false
		}
	case u.password == nil:
		return "", false
	case u.username != "":
		return u.text[:info.colon] + u.text[info.at:], true
	}
	return u.text[:info.start] + u.text[info.at+1:], true
}

func (u *rustURL) String() string {
	var text strings.Builder
	text.WriteString(u.scheme)
	text.WriteString(":")
	if u.hasAuthority {
		text.WriteString("//")
		if u.username != "" || u.password != nil {
			text.WriteString(u.username)
			if u.password != nil {
				text.WriteString(":")
				text.WriteString(*u.password)
			}
			text.WriteString("@")
		}
		text.WriteString(u.host)
		if u.port != nil {
			fmt.Fprintf(&text, ":%d", *u.port)
		}
	} else if strings.HasPrefix(u.path, "//") {
		text.WriteString("/.")
	}
	text.WriteString(u.path)
	if u.query != nil {
		text.WriteString("?")
		text.WriteString(*u.query)
	}
	if u.fragment != nil {
		text.WriteString("#")
		text.WriteString(*u.fragment)
	}
	return text.String()
}

func parseRustURL(input string) (*rustURL, bool) {
	url, err := parseRustURLWithError(input)
	return url, err == nil
}

// URL exposes the parsed scheme for Git rewrite prefixes.
type URL struct{ parsed *rustURL }

// ParseURL is `url::Url::parse`; ok is false for text the url crate rejects.
func ParseURL(text string) (URL, bool) {
	parsed, ok := parseRustURL(text)
	if !ok {
		return URL{}, false
	}
	return URL{parsed: parsed}, true
}

// Scheme is `Url::scheme`, lowercased as the standard does.
func (u URL) Scheme() string { return u.parsed.scheme }

// OriginContainsCredentials reports whether a Git origin carries a password
// or an HTTP(S) user name. An SSH login alone is not a credential.
func OriginContainsCredentials(origin string) bool {
	return RedactOriginCredentials(origin) != origin
}

// RedactOriginCredentials removes embedded credentials from a Git origin
// before Mjolnir records or uses it: the password of any URL, and also the
// user name of an HTTP(S) one. An SSH login without a password is kept. Text
// with nothing to remove, including text the URL parser rejects such as an
// scp-style address, is returned exactly as given; so is everything around
// the credentials, because a rewritten path or host can name another
// repository.
func RedactOriginCredentials(origin string) string {
	if u, ok := parseRustURL(origin); ok {
		if clean, stripped := u.withoutCredentials(); stripped {
			return clean
		}
	}
	return origin
}

// rustURLDefaultPorts is the WHATWG special schemes and their default ports;
// `file` is special and has none.
var rustURLDefaultPorts = map[string]uint16{"http": 80, "https": 443, "ws": 80, "wss": 443, "ftp": 21}

func rustURLIsSpecial(scheme string) bool {
	_, ok := rustURLDefaultPorts[scheme]
	return ok || scheme == "file"
}

// parseRustURLWithError parses an absolute URL as the `url` crate does,
// returning its error text (`relative URL without a base`, `empty host`,
// `invalid port number`, `invalid domain character`) on failure.
func parseRustURLWithError(input string) (*rustURL, error) {
	// Leading and trailing C0 controls and spaces are ignored; tabs and
	// newlines anywhere are removed.
	input = strings.TrimFunc(input, func(c rune) bool { return c <= ' ' })
	input = strings.Map(func(c rune) rune {
		if c == '\t' || c == '\n' || c == '\r' {
			return -1
		}
		return c
	}, input)

	colon := strings.Index(input, ":")
	if colon <= 0 || !isASCIIAlpha(input[0]) {
		return nil, errors.New("relative URL without a base")
	}
	for i := 1; i < colon; i++ {
		c := input[i]
		if !isASCIIAlpha(c) && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return nil, errors.New("relative URL without a base")
		}
	}
	url := &rustURL{scheme: ASCIILowercase(input[:colon]), text: input}
	rest := input[colon+1:]
	special := rustURLIsSpecial(url.scheme)

	if fragment := strings.Index(rest, "#"); fragment >= 0 {
		value := percentEncodeURL(rest[fragment+1:], urlFragmentSet)
		url.fragment = &value
		rest = rest[:fragment]
	}
	if query := strings.Index(rest, "?"); query >= 0 {
		set := urlQuerySet
		if special {
			set = urlSpecialQuerySet
		}
		value := percentEncodeURL(rest[query+1:], set)
		url.query = &value
		rest = rest[:query]
	}
	if special {
		rest = strings.ReplaceAll(rest, `\`, "/")
	}

	switch {
	case special && url.scheme != "file":
		// A special URL always has an authority, however many slashes
		// precede it.
		trimmed := strings.TrimLeft(rest, "/")
		start := colon + 1 + len(rest) - len(trimmed)
		rest = trimmed
		authority, path := rest, ""
		if slash := strings.Index(rest, "/"); slash >= 0 {
			authority, path = rest[:slash], rest[slash:]
		}
		if err := url.parseAuthority(authority, start, true); err != nil {
			return nil, err
		}
		if !url.hasHost {
			return nil, errors.New("empty host")
		}
		url.path = resolveURLPath(path, true)
	case strings.HasPrefix(rest, "//"):
		rest = rest[2:]
		authority, path := rest, ""
		if slash := strings.Index(rest, "/"); slash >= 0 {
			authority, path = rest[:slash], rest[slash:]
		}
		if url.scheme == "file" {
			url.hasAuthority = true
			url.host = ASCIILowercase(authority)
			url.hasHost = authority != ""
			url.path = resolveURLPath(path, true)
			break
		}
		if err := url.parseAuthority(authority, colon+3, false); err != nil {
			return nil, err
		}
		if path != "" {
			url.path = resolveURLPath(path, false)
		}
	case strings.HasPrefix(rest, "/"):
		url.path = resolveURLPath(rest, special)
		if url.scheme == "file" {
			url.hasAuthority = true
		}
	default:
		if url.scheme == "file" {
			url.hasAuthority = true
			url.path = resolveURLPath("/"+rest, true)
			break
		}
		// A cannot-be-a-base URL keeps its opaque path.
		url.path = percentEncodeURL(rest, urlC0ControlSet)
	}
	return url, nil
}

// parseAuthority reads `[userinfo@]host[:port]`, which starts at byte start
// of u.text.
func (u *rustURL) parseAuthority(authority string, start int, special bool) error {
	u.hasAuthority = true
	hostPort := authority
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		userinfo := authority[:at]
		hostPort = authority[at+1:]
		span := urlUserinfoSpan{start: start, colon: -1, at: start + at}
		if colon := strings.Index(userinfo, ":"); colon >= 0 {
			span.colon = start + colon
		}
		u.userinfo = &span
		username, password, hasPassword := strings.Cut(userinfo, ":")
		u.username = percentEncodeURL(username, urlUserinfoSet)
		if hasPassword {
			encoded := percentEncodeURL(password, urlUserinfoSet)
			if encoded != "" {
				u.password = &encoded
			}
		}
		if hostPort == "" {
			return errors.New("empty host")
		}
	}
	host, portText := hostPort, ""
	hasPort := false
	if strings.HasPrefix(hostPort, "[") {
		end := strings.Index(hostPort, "]")
		if end < 0 {
			return errors.New("invalid IPv6 address")
		}
		host = hostPort[:end+1]
		if remainder := hostPort[end+1:]; remainder != "" {
			if !strings.HasPrefix(remainder, ":") {
				return errors.New("invalid IPv6 address")
			}
			portText, hasPort = remainder[1:], true
		}
	} else if colon := strings.LastIndex(hostPort, ":"); colon >= 0 {
		host, portText, hasPort = hostPort[:colon], hostPort[colon+1:], true
	}
	if host == "" {
		if hasPort || special {
			return errors.New("empty host")
		}
		return nil
	}
	ipv6 := strings.HasPrefix(host, "[")
	for _, c := range host {
		forbidden := c < 0x20 || c == 0x7F || strings.ContainsRune(" #/:<>?@[\\]^|", c) || (special && c == '%')
		if forbidden && !(ipv6 && (c == '[' || c == ']' || c == ':')) {
			return errors.New("invalid domain character")
		}
	}
	if special {
		host = strings.ToLower(host)
	}
	u.host, u.hasHost = host, true
	if hasPort && portText != "" {
		for i := 0; i < len(portText); i++ {
			if portText[i] < '0' || portText[i] > '9' {
				return errors.New("invalid port number")
			}
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil {
			return errors.New("invalid port number")
		}
		value := uint16(port)
		if defaultPort, ok := rustURLDefaultPorts[u.scheme]; !ok || defaultPort != value {
			u.port = &value
		}
	}
	return nil
}

// resolveURLPath percent-encodes a path that starts with `/` (or is empty)
// and resolves its `.` and `..` segments. A special URL's empty path is `/`.
func resolveURLPath(path string, special bool) string {
	if path == "" {
		if special {
			return "/"
		}
		return ""
	}
	segments := strings.Split(path[1:], "/")
	var resolved []string
	for i, segment := range segments {
		last := i == len(segments)-1
		lowered := ASCIILowercase(segment)
		switch lowered {
		case "..", ".%2e", "%2e.", "%2e%2e":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			if last {
				resolved = append(resolved, "")
			}
		case ".", "%2e":
			if last {
				resolved = append(resolved, "")
			}
		default:
			resolved = append(resolved, percentEncodeURL(segment, urlPathSet))
		}
	}
	return "/" + strings.Join(resolved, "/")
}

func isASCIIAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// The WHATWG percent-encode sets, beyond C0 controls and non-ASCII bytes.
const (
	urlC0ControlSet    = ""
	urlFragmentSet     = " \"<>`"
	urlQuerySet        = " \"#<>"
	urlSpecialQuerySet = " \"#<>'"
	urlPathSet         = " \"#<>?`{}"
	urlUserinfoSet     = " \"#<>?`{}/:;=@[\\]^|"
)

func percentEncodeURL(text, set string) string {
	var encoded strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c < 0x20 || c >= 0x7F || strings.IndexByte(set, c) >= 0 {
			fmt.Fprintf(&encoded, "%%%02X", c)
			continue
		}
		encoded.WriteByte(c)
	}
	return encoded.String()
}
