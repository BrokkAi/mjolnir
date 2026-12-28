package core

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CheckoutSource is how Git on this machine reaches an accepted network
// source with the configuration plain Git reads in a checkout of it (#3131):
// the repository's and the worktree's own settings as well as the user's and
// the system's, so core.sshCommand, ssh.variant, http.*, credential.* and
// url.*.insteadOf apply, and SSH and credential helpers start in the
// worktree root, where a command such as `ssh -i .git/deploy-key` finds its
// key.
//
// The accepted URL was read with `remote get-url` and has had its
// credentials removed (ResolvedGitSource), so Git in the checkout's
// configuration would rewrite it a second time and could not restore the
// credentials. A remote that resolves to the accepted URL is therefore asked
// by name, as ResolvedGitSource.DefaultBranch asks; the name is chosen in the
// configuration the command runs in.
type CheckoutSource struct {
	// Checkout is the checkout's worktree root; empty when there is none and
	// Git reads only the user's and the system's configuration.
	Checkout string
	// Args are the global options that put Git in that configuration.
	Args []string
	// Address is what Git is told to contact: the name of a remote that
	// resolves to the accepted URL, or else that URL.
	Address string
	// Env and EnvRemove replace the files Git reads with the frozen copy.
	Env       map[string]string
	EnvRemove []string
}

// Git is `git args` in the source's configuration.
func (source CheckoutSource) Git(args ...string) CommandSpec {
	command := NewCommandSpec("git", slices.Concat(source.Args, args))
	command.Env = maps.Clone(source.Env)
	command.EnvRemove = slices.Clone(source.EnvRemove)
	return command
}

// ReadCheckoutSource is CheckoutSource for commands that write nothing,
// such as ls-remote, which run in the checkout at path. path may be any
// directory in it; an empty or missing path, or one Git will not open as a
// work tree, has no checkout, and the commands read only the user's and the
// system's configuration.
//
// Each Git process reads the configuration again, so two commands that
// have to agree, such as a check of where Git sends the source and the
// listing that trusts that check, could read two versions of a file that
// is edited in between (#3190). The source is therefore frozen: Git reads
// the configuration once, into files in dir, a private directory Mjolnir
// owns and the caller removes, in place of any copy an earlier call left
// there. Every Git process a command run with the source starts, and every
// helper Git runs, reads that copy alone. The copy can hold credentials.
//
// The copy holds every setting `git config --list` reads, in Git's order,
// without include directives: Git lists the settings of each file it
// includes after it has tested the file's includeIf condition in the
// checkout. The system's and the user's settings are one file that Git
// reads as the user's configuration. The checkout's settings, and those Git
// takes from its environment, are another that the environment includes, so
// the commands do not take the environment's settings again and Git reads
// them in the same order. Git leaves the environment's settings out when it
// starts the other side of a transport, so an upload-pack that runs on this
// machine in this environment reads its own configuration and the copy of
// the user's and the system's, not the checkout's, such as an
// uploadpack.hideRefs rule. Git decided the conditional includes of that
// copy for the checkout rather than for the repository upload-pack serves
// (#3296); a server reached over SSH reads its own files.
// Git reads dir as its repository, which it is not, so it reads no
// repository's configuration and runs as it does outside a repository, in
// the worktree root as before. Git never takes some settings from a
// repository (protectedGitConfig: trace2.*, safe.* and
// uploadpack.packObjectsHook), and the environment's settings are protected
// as the user's are, so the copy leaves the checkout's out.
//
// The remote is then chosen in the copy, with the names of the remotes the
// copy configures. A remote whose URL only a file under .git/remotes or
// .git/branches gives is not in the copy, resolves to its own name, and is
// not chosen.
func ReadCheckoutSource(executor CommandExecutor, path, fetchURL, dir string) (CheckoutSource, error) {
	return readCheckoutSource(executor, path, fetchURL, dir, false)
}

func readCheckoutSource(executor CommandExecutor, path, fetchURL, dir string, forFetch bool) (CheckoutSource, error) {
	// Git reads an include from the environment only by an absolute path.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return CheckoutSource{}, err
	}
	root, err := findCheckout(executor, path)
	if err != nil {
		return CheckoutSource{}, err
	}
	if root != "" {
		args := []string{"-C", root}
		branch, err := checkoutGitOutput(executor, append(args, "branch", "--show-current"))
		if err != nil {
			return CheckoutSource{}, err
		}
		entries, err := listCheckoutConfig(executor, root, args)
		if err != nil {
			return CheckoutSource{}, err
		}
		remotes, err := checkedRemoteNames(configuredRemotes(entries))
		if err != nil {
			return CheckoutSource{}, err
		}
		if forFetch {
			dir, err = os.MkdirTemp(dir, "source-config-")
			if err != nil {
				return CheckoutSource{}, err
			}
			// The checkout's repository format and worktree layout do not
			// describe the bare repository that receives the fetch.
			entries = slices.DeleteFunc(entries, checkoutLayout)
		}
		source, err := freezeCheckoutConfig(entries, root, fetchURL, dir, false)
		if err != nil {
			return CheckoutSource{}, err
		}
		source, matched, err := checkoutSourceIn(executor, source, remotes, branch)
		if err != nil || matched || !forFetch {
			return source, err
		}
	}
	if forFetch {
		// Direct probes use Git's own environment so a local upload-pack
		// evaluates conditional includes in the repository it serves.
		return CheckoutSource{Address: fetchURL}, nil
	}
	entries, err := listCheckoutConfig(executor, "", []string{"--git-dir=" + dir})
	if err != nil {
		return CheckoutSource{}, err
	}
	return freezeCheckoutConfig(entries, "", fetchURL, dir, false)
}

func checkoutLayout(entry configEntry) bool {
	key, _, _ := strings.Cut(entry.setting, "\n")
	return key == "core.bare" || key == "core.worktree" || key == "core.repositoryformatversion" || strings.HasPrefix(key, "extensions.")
}

func freezeCheckoutConfig(entries []configEntry, root, fetchURL, dir string, repoScoped bool) (CheckoutSource, error) {
	frozen := []string{"--git-dir=" + dir}
	if root != "" {
		frozen = append([]string{"-C", root}, frozen...)
	}
	user, checkout := filepath.Join(dir, "global.gitconfig"), filepath.Join(dir, "checkout.gitconfig")
	var users, local, command []configEntry
	for _, entry := range entries {
		switch {
		case repoScoped && checkoutLayout(entry):
			continue
		case entry.scope == "system" || entry.scope == "global":
			users = append(users, entry)
		case repoScoped && (entry.scope == "local" || entry.scope == "worktree"):
			local = append(local, entry)
		default:
			command = append(command, entry)
		}
	}
	if err := os.WriteFile(user, frozenGitConfig(users), 0o600); err != nil {
		return CheckoutSource{}, err
	}
	if err := os.WriteFile(checkout, frozenGitConfig(command), 0o600); err != nil {
		return CheckoutSource{}, err
	}
	if repoScoped {
		// remote get-url requires a repository-scoped remote. Keep the
		// bare probe's own format and layout from init.
		file, err := os.OpenFile(filepath.Join(dir, "config"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return CheckoutSource{}, err
		}
		_, err = file.Write(frozenGitConfig(local))
		if err := errors.Join(err, file.Close()); err != nil {
			return CheckoutSource{}, err
		}
	}
	source := CheckoutSource{
		Checkout: root,
		Args:     frozen,
		Address:  fetchURL,
		Env: map[string]string{
			"GIT_CONFIG_GLOBAL": user, "GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "include.path", "GIT_CONFIG_VALUE_0": filepath.ToSlash(checkout),
		},
		// GIT_COMMON_DIR would make Git read that directory's config even
		// with dir as its repository.
		EnvRemove: []string{"GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_COMMON_DIR"},
	}
	return source, nil
}

// PublicationRefArgs lists just the refs that can prove publication.
func PublicationRefArgs(address string) []string {
	return []string{"ls-remote", "--refs", "--", address, "refs/heads/*", "refs/tags/*", "refs/notes/*"}
}

// PublicationProbe runs on the source host. Only the advertisement may
// leave the host. VerifyOnly rechecks the live origin before deleting a
// clone that relies on tags preserved in its independent local source.
type PublicationProbe struct {
	Repository string
	HostSSH    bool
	VerifyOnly bool
}

// PublicationRefusal is a worker exit status. Only these fixed reasons
// may cross the source-host boundary, never a Git diagnostic or URL.
type PublicationRefusal int

const (
	publicationConfig PublicationRefusal = 40 + iota
	publicationURLs
	publicationChanged
)

func (r PublicationRefusal) Error() string {
	switch r {
	case publicationConfig:
		return "could not verify source origin"
	case publicationURLs:
		return "source lacks a single origin URL"
	case publicationChanged:
		return "source origin changed since checkpoint"
	default:
		return "could not read published Git refs"
	}
}

func (p PublicationProbe) Run(executor CommandExecutor, expected string) ([]byte, error) {
	entries, err := listCheckoutConfig(executor, p.Repository, []string{"-C", p.Repository})
	if err != nil {
		return nil, publicationConfig
	}
	// Git can echo the remote name for a remote with only a fetch refspec.
	if !slices.ContainsFunc(entries, func(e configEntry) bool { return strings.HasPrefix(e.setting, "remote.origin.url\n") }) {
		return nil, publicationURLs
	}
	dir, err := os.MkdirTemp("", "publication-config-")
	if err != nil {
		return nil, publicationConfig
	}
	defer RemoveAllLeftover(dir, LeftoverScratch)
	if _, err := checkoutGit(executor, readCheckoutConfig, ScratchCheckoutInitArgs("-q", dir)); err != nil {
		return nil, publicationConfig
	}
	source, err := freezeCheckoutConfig(entries, p.Repository, "origin", dir, true)
	if err != nil {
		return nil, publicationConfig
	}
	// Let the installed Git apply its own URL resets and insteadOf rules.
	output, err := runCheckoutGit(executor, "verify source origin", source.Git("remote", "get-url", "--all", source.Address))
	url := strings.TrimSuffix(GitOutputLine(string(output)), "\r")
	if err != nil || url == "" || strings.ContainsAny(url, "\r\n") {
		return nil, publicationURLs
	}
	if RedactOriginCredentials(url) != expected {
		return nil, publicationChanged
	}
	if p.VerifyOnly {
		return nil, nil
	}
	args := PublicationRefArgs(source.Address)
	first, _, _ := strings.Cut(url, "/")
	if filepath.IsAbs(url) || strings.HasPrefix(url, "file://") || !strings.Contains(first, ":") {
		args = slices.Insert(args, 1, "--upload-pack="+localPublicationUploadPack(entries))
	}
	cmd := source.Git(args...)
	if !p.HostSSH {
		if err := UnattendedNetworkGit(&cmd, executor); err != nil {
			return nil, err
		}
	}
	return runCheckoutGit(executor, "refresh published Git refs", cmd)
}

// Git drops command configuration before starting a local upload-pack,
// but retains the frozen global overrides. Restore the server's environment
// so conditional includes match the repository it serves (#3296). Git runs
// the first remote.origin.uploadpack as a shell command with the path appended.
func localPublicationUploadPack(entries []configEntry) string {
	restore := "unset GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM; "
	for _, key := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		if value, set := os.LookupEnv(key); set {
			restore += "export " + key + "=" + PosixQuote(value) + "; "
		}
	}
	for _, entry := range entries {
		if command, ok := strings.CutPrefix(entry.setting, "remote.origin.uploadpack\n"); ok {
			return restore + command
		}
	}
	return restore + "git-upload-pack"
}

// configuredRemotes is the names of the remotes entries configure, sorted
// as `git remote` lists them: every name a remote.<name>.<key> setting
// gives. A name can hold dots.
func configuredRemotes(entries []configEntry) []string {
	var remotes []string
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry.setting, "\n")
		if rest, ok := strings.CutPrefix(key, "remote."); ok {
			if index := strings.LastIndex(rest, "."); index >= 0 {
				remotes = append(remotes, rest[:index])
			}
		}
	}
	slices.Sort(remotes)
	return slices.Compact(remotes)
}

// frozenGitConfig is a configuration file that gives Git entries, as
// ReadCheckoutSource describes. Values are copied byte for byte; a setting
// without a value, which Git reads as true, stays without one.
func frozenGitConfig(entries []configEntry) []byte {
	subsection := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	value := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	var text strings.Builder
	for _, entry := range entries {
		key, setting, valued := strings.Cut(entry.setting, "\n")
		section, name, _ := strings.Cut(key, ".")
		if section == "include" || section == "includeif" || protectedGitConfig(section, key) && (entry.scope == "local" || entry.scope == "worktree") {
			continue
		}
		text.WriteString("[" + section)
		if index := strings.LastIndex(name, "."); index >= 0 {
			text.WriteString(` "` + subsection.Replace(name[:index]) + `"`)
			name = name[index+1:]
		}
		text.WriteString("]\n\t" + name)
		if valued {
			text.WriteString(` = "` + value.Replace(setting) + `"`)
		}
		text.WriteString("\n")
	}
	return []byte(text.String())
}

// protectedGitConfig reports whether Git takes the setting key, in section,
// only from protected configuration (the system's, the user's and the
// command line's) and never from a repository's. A copy that gives Git the
// checkout's settings as the user's leaves these out, so the checkout
// cannot promote them: `safe.directory = *` there would otherwise turn off
// Git's ownership check for a local upload-pack ls-remote starts.
func protectedGitConfig(section, key string) bool {
	return section == "trace2" || section == "safe" || key == "uploadpack.packobjectshook"
}

// ScratchCheckoutInitArgs initializes a bare probe without templates.
// A template could add a remote or URL rewrite after endpoint selection.
func ScratchCheckoutInitArgs(args ...string) []string {
	return append([]string{"init", "--bare", "--template="}, args...)
}

// ScratchCheckoutSource freezes a matching checkout remote's configuration
// for the listing and all fetches. Without a match Git runs directly in scratch.
// Initialize scratch with ScratchCheckoutInitArgs and keep it alive through
// every retry, then remove it along with any copy of credentials it holds.
func ScratchCheckoutSource(executor CommandExecutor, path, scratch, fetchURL string) (CheckoutSource, error) {
	source, err := readCheckoutSource(executor, path, fetchURL, scratch, true)
	if err != nil {
		return CheckoutSource{}, err
	}
	return source.InScratch(scratch)
}

// InScratch changes only the receiving repository, which must also be
// initialized without templates using ScratchCheckoutInitArgs.
func (source CheckoutSource) InScratch(scratch string) (CheckoutSource, error) {
	if source.Checkout == "" {
		source.Args = []string{"-C", scratch}
	} else {
		dir, err := filepath.Abs(scratch)
		if err != nil {
			return CheckoutSource{}, err
		}
		source.Args = []string{"-C", source.Checkout, "--git-dir=" + dir}
	}
	return source, nil
}

func quoteGitConfig(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func writeGitInclude(config *strings.Builder, file string) error {
	if strings.ContainsAny(file, "\r\n\x00") {
		return errors.New("the checkout's configuration path cannot be included")
	}
	config.WriteString("\tpath = " + quoteGitConfig(filepath.ToSlash(file)) + "\n")
	return nil
}

// configEntry is one setting `git config --list` reads: the scope Git names,
// the file it is in, empty for one that is not in a file such as `-c`, and
// the key and value as Git prints them with -z.
type configEntry struct {
	scope, file, setting string
}

// listCheckoutConfig lists every setting Git reads with args, which run Git
// in dir, in the order Git reads them. Values can hold credentials.
func listCheckoutConfig(executor CommandExecutor, dir string, args []string) ([]configEntry, error) {
	output, err := checkoutGit(executor, readCheckoutConfig, slices.Concat(args, []string{"config", "--list", "--show-scope", "--show-origin", "-z"}))
	if err != nil {
		return nil, err
	}
	return parseGitConfigList(dir, output)
}

func parseGitConfigList(dir string, output []byte) ([]configEntry, error) {
	fields := strings.Split(string(output), "\x00")
	if len(fields)%3 != 1 || fields[len(fields)-1] != "" {
		return nil, errors.New(readCheckoutConfig + ": Git printed an unexpected list")
	}
	entries := make([]configEntry, 0, len(fields)/3)
	for index := 0; index+3 < len(fields); index += 3 {
		entry := configEntry{scope: fields[index], setting: fields[index+2]}
		if file, ok := strings.CutPrefix(fields[index+1], "file:"); ok {
			// Git prints a file it found through a relative path, such as
			// .git/config, relative to dir. The name is kept as Git spelled
			// it: cleaning a/../b would skip a symbolic link at a.
			if !filepath.IsAbs(filepath.FromSlash(file)) {
				file = dir + "/" + file
			}
			entry.file = file
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// findCheckout returns the worktree root of the checkout at path; empty
// when Git does not open path as a work tree, the way it refuses a missing
// directory, one outside any repository, a bare repository or one it does
// not trust.
func findCheckout(executor CommandExecutor, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	command := NewCommandSpec("git", []string{"-C", path, "rev-parse", "--path-format=absolute", "--show-toplevel"}).WithPurpose("find the checkout's Git configuration")
	output, err := executor.Execute(&command)
	if err != nil {
		return "", fmt.Errorf("find the checkout at %s: %w", path, err)
	}
	if output.Status != 0 {
		return "", nil
	}
	return GitOutputLine(string(output.Stdout)), nil
}

// EffectiveURL asks Git to expand the address in the same configuration
// as the subsequent listing, without contacting the remote.
func (source CheckoutSource) EffectiveURL(executor CommandExecutor, address string) (string, error) {
	output, err := runCheckoutGit(executor, readCheckoutConfig, source.Git("ls-remote", "--get-url", "--", address))
	if err != nil {
		return "", err
	}
	return RedactOriginCredentials(GitOutputLine(string(output))), nil
}

// checkoutSourceIn chooses source's address among remotes, in the
// configuration source runs Git in: a remote whose URL, rewritten and
// without credentials, is source's Address; false, with the address
// unchanged, when no remote does. Among several such remotes it prefers the
// one ResolveLocalRepository reads the source from: the current branch's
// remote, then origin, then the others in Git's order. `ls-remote
// --get-url` echoes a name that is not a remote, so only names of remotes
// are asked.
func checkoutSourceIn(executor CommandExecutor, source CheckoutSource, remotes []string, branch string) (CheckoutSource, bool, error) {
	if len(remotes) == 0 {
		return source, false, nil
	}
	read := func(args ...string) ([]byte, error) {
		return runCheckoutGit(executor, readCheckoutConfig, source.Git(args...))
	}
	tracked, err := ReadTrackingRemote(branch, read)
	if err != nil {
		return CheckoutSource{}, false, err
	}
	preferred := []string{tracked, "origin"}
	remotes = slices.Clone(remotes)
	slices.SortStableFunc(remotes, func(a, b string) int {
		rank := func(remote string) int {
			if index := slices.Index(preferred, remote); index >= 0 {
				return index
			}
			return len(preferred)
		}
		return rank(a) - rank(b)
	})
	for _, remote := range remotes {
		url, err := source.EffectiveURL(executor, remote)
		if err != nil {
			return CheckoutSource{}, false, err
		}
		if url == source.Address {
			source.Address = remote
			return source, true, nil
		}
	}
	return source, false, nil
}

// checkoutGitOutput runs `git args` and returns its one output line, which
// can hold credentials; an error when Git fails.
func checkoutGitOutput(executor CommandExecutor, args []string) (string, error) {
	output, err := checkoutGit(executor, readCheckoutConfig, args)
	return GitOutputLine(string(output)), err
}

const readCheckoutConfig = "read the checkout's Git configuration"

// checkoutGit runs `git args` for purpose and returns its output as Git
// wrote it, which can hold credentials; an error when Git fails.
func checkoutGit(executor CommandExecutor, purpose string, args []string) ([]byte, error) {
	return runCheckoutGit(executor, purpose, NewCommandSpec("git", args))
}

// runCheckoutGit is checkoutGit for a prepared Git command.
func runCheckoutGit(executor CommandExecutor, purpose string, command CommandSpec) ([]byte, error) {
	command = command.WithPurpose(purpose)
	// `git config` would read only the file GIT_CONFIG names, which the Git
	// that reaches the remote never reads.
	command.EnvRemove = append(slices.Clone(command.EnvRemove), "GIT_CONFIG")
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", purpose, err)
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("%s: Git exited with status %d: %s", purpose, output.Status, strings.TrimSpace(LossyUTF8(output.Stderr)))
	}
	return output.Stdout, nil
}
