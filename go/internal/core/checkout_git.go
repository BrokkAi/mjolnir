package core

import (
	"errors"
	"fmt"
	"log/slog"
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
	// Env and EnvRemove complete Args for a source that ReadCheckoutSource
	// froze: they replace the files Git reads with Mjolnir's copy of them.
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
	// Git reads an include from the environment only by an absolute path.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return CheckoutSource{}, err
	}
	root, err := findCheckout(executor, path)
	if err != nil {
		return CheckoutSource{}, err
	}
	var branch string
	// Without a checkout, Git in this process's directory would read the
	// repository there.
	read, frozen := []string{"--git-dir=" + dir}, []string{"--git-dir=" + dir}
	if root != "" {
		if branch, err = checkoutGitOutput(executor, []string{"-C", root, "branch", "--show-current"}); err != nil {
			return CheckoutSource{}, err
		}
		read, frozen = []string{"-C", root}, []string{"-C", root, "--git-dir=" + dir}
	}
	entries, err := listCheckoutConfig(executor, root, read)
	if err != nil {
		return CheckoutSource{}, err
	}
	remotes := configuredRemotes(entries)
	user, checkout := filepath.Join(dir, "global.gitconfig"), filepath.Join(dir, "checkout.gitconfig")
	users := func(entry configEntry) bool { return entry.scope == "system" || entry.scope == "global" }
	if err := os.WriteFile(user, frozenGitConfig(slices.DeleteFunc(slices.Clone(entries), func(entry configEntry) bool { return !users(entry) })), 0o600); err != nil {
		return CheckoutSource{}, err
	}
	if err := os.WriteFile(checkout, frozenGitConfig(slices.DeleteFunc(entries, users)), 0o600); err != nil {
		return CheckoutSource{}, err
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
	if root == "" {
		return source, nil
	}
	source, _, err = checkoutSourceIn(executor, source, remotes, branch)
	return source, err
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

// detachedScratchHead is the HEAD of a scratch repository for a checkout
// whose HEAD is detached. Git applies an onbranch: rule only while HEAD
// names a ref under refs/heads/, so, as in the checkout, none applies.
const detachedScratchHead = "refs/mjolnir/detached"

// ScratchCheckoutSource is CheckoutSource for a command that writes, such as
// a shallow or filtered fetch, which must never write into the checkout at
// path. It prepares scratch, a repository Mjolnir owns, once: its
// configuration starts by including the checkout's own config and
// config.worktree, so scratch's own settings such as core.bare still win,
// and the command runs in the checkout's root with scratch as its
// repository.
//
// Git evaluates includeIf conditions against scratch (#3189). Its HEAD
// therefore names the checkout's branch, so onbranch: rules hold as they do
// in the checkout, and the checkout's remotes are there for hasconfig:
// rules. A gitdir: rule cannot hold for scratch, so each file such a rule
// adds in the checkout is included directly, where the configuration of its
// scope ends: the user's and the system's first, then the checkout's, then
// the worktree's. Each path is the one Git printed.
//
// That configuration applies when scratch then reads what the checkout
// reads, in an order that decides the same values for a fetch
// (sameFetchConfiguration), and one of the checkout's remotes, read in
// scratch, resolves to fetchURL. When the order differs, a warning says so
// and scratch reads the checkout's config and config.worktree with its own
// HEAD, as it did in #3131, evaluating their conditions against scratch.
// When no remote resolves to fetchURL, as with no checkout, scratch keeps
// its own configuration and HEAD and the command runs in scratch alone, as
// it did before #3131: a rule that only the checkout's configuration
// supplies must not send the URL somewhere other than where Git would send
// it without the checkout.
func ScratchCheckoutSource(executor CommandExecutor, path, scratch, fetchURL string) (CheckoutSource, error) {
	alone := CheckoutSource{Args: []string{"-C", scratch}, Address: fetchURL}
	root, err := findCheckout(executor, path)
	if err != nil || root == "" {
		return alone, err
	}
	if scratch, err = filepath.Abs(scratch); err != nil {
		return CheckoutSource{}, err
	}
	config := filepath.Join(scratch, "config")
	own, err := os.ReadFile(config)
	if err != nil {
		return CheckoutSource{}, err
	}
	ownHead, err := checkoutGitOutput(executor, []string{"--git-dir=" + scratch, "symbolic-ref", "HEAD"})
	if err != nil {
		return CheckoutSource{}, err
	}
	setHead := func(ref string) error {
		_, err := checkoutGit(executor, pointScratchHead, []string{"--git-dir=" + scratch, "symbolic-ref", "HEAD", ref})
		return err
	}
	branch, err := checkoutGitOutput(executor, []string{"-C", root, "branch", "--show-current"})
	if err != nil {
		return CheckoutSource{}, err
	}
	head := detachedScratchHead
	if branch != "" {
		head = "refs/heads/" + branch
	}
	if err := setHead(head); err != nil {
		return CheckoutSource{}, err
	}
	args := []string{"-C", root, "--git-dir=" + scratch}
	want, err := listCheckoutConfig(executor, root, []string{"-C", root})
	if err != nil {
		return CheckoutSource{}, err
	}
	// The checkout's own files are the first Git reads in their scopes.
	firstFile := func(scope string) []string {
		if index := slices.IndexFunc(want, func(entry configEntry) bool { return entry.scope == scope }); index >= 0 {
			return []string{want[index].file}
		}
		return nil
	}
	var global []string
	local, worktree := firstFile("local"), firstFile("worktree")
	checkoutFiles := slices.Concat(local, worktree)
	// Each round includes the first file the checkout reads and scratch does
	// not, until there is none, if a gitdir: rule adds it: a file such a
	// file includes without a condition arrives with it, and one it
	// includes under a condition is found in a later round. A file another
	// condition adds is not included; it is unread because the order
	// differs, which the check below finds.
	slot := map[string]*[]string{"system": &global, "global": &global, "local": &local, "worktree": &worktree}
	files := slices.Concat(global, local, worktree)
	ownFile := ""
	var got []configEntry
	for {
		if err := writeScratchIncludes(config, own, files); err != nil {
			return CheckoutSource{}, err
		}
		if got, err = listCheckoutConfig(executor, root, args); err != nil {
			return CheckoutSource{}, err
		}
		if ownFile == "" {
			// Scratch's own file holds the include of the checkout's
			// config, which Git lists before any other local setting.
			index := slices.IndexFunc(got, func(entry configEntry) bool { return entry.scope == "local" })
			if index < 0 {
				return CheckoutSource{}, errors.New("read the scratch repository's Git configuration: Git read no setting of its own")
			}
			ownFile = got[index].file
		}
		index := firstUnreadConfigFile(want, got)
		if index < 0 {
			break
		}
		lost := want[index]
		into := slot[lost.scope]
		if index == 0 || !gitdirInclude(want[index-1]) || into == nil || slices.Contains(files, lost.file) {
			break
		}
		*into = append(*into, lost.file)
		files = slices.Concat(global, local, worktree)
	}
	if !sameFetchConfiguration(want, got, ownFile) {
		slog.Warn("a scratch fetch cannot read the checkout's conditional Git includes in the checkout's order; Git evaluates them in the scratch repository instead", "repository", root)
		if err := writeScratchIncludes(config, own, checkoutFiles); err != nil {
			return CheckoutSource{}, err
		}
		if err := setHead(ownHead); err != nil {
			return CheckoutSource{}, err
		}
	}
	remotes, err := listedRemotes(executor, args)
	if err != nil {
		return CheckoutSource{}, err
	}
	source, matched, err := checkoutSourceIn(executor, CheckoutSource{Checkout: root, Args: args, Address: fetchURL}, remotes, branch)
	if err != nil || matched {
		return source, err
	}
	if err := os.WriteFile(config, own, 0o600); err != nil {
		return CheckoutSource{}, err
	}
	if err := setHead(ownHead); err != nil {
		return CheckoutSource{}, err
	}
	return alone, nil
}

// gitdirInclude reports whether entry is the directive of an includeIf rule
// that tests gitdir: or gitdir/i:. Git lists the directive just before the
// settings of the file it adds.
func gitdirInclude(entry configEntry) bool {
	key, _, _ := strings.Cut(entry.setting, "\n")
	return strings.HasSuffix(key, ".path") && (strings.HasPrefix(key, "includeif.gitdir:") || strings.HasPrefix(key, "includeif.gitdir/i:"))
}

// writeScratchIncludes writes scratch's configuration file: an include of
// each of files, in order, followed by scratch's own configuration.
func writeScratchIncludes(config string, own []byte, files []string) error {
	var include strings.Builder
	include.WriteString("[include]\n")
	for _, file := range files {
		if err := writeGitInclude(&include, file); err != nil {
			return err
		}
	}
	return os.WriteFile(config, append([]byte(include.String()), own...), 0o600)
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

// firstUnreadConfigFile returns the index of the first setting of want, in
// Git's order, that is in a file no setting of got is in; -1 when there is
// none.
func firstUnreadConfigFile(want, got []configEntry) int {
	read := make(map[string]bool)
	for _, entry := range got {
		read[entry.file] = true
	}
	return slices.IndexFunc(want, func(entry configEntry) bool { return entry.file != "" && !read[entry.file] })
}

// sameFetchConfiguration reports whether got, without the settings in the
// file skip, gives Git the settings want gives it in an order that decides
// the same values for a fetch or ls-remote. The check is conservative: every
// section counts except the commit identity (user, author and committer),
// which neither command reads. Git decides most variables from their own
// settings alone, in order, so those of one variable stay together; that
// includes every subsection of a variable such as http.<url>.extraHeader,
// which Git matches against a URL in order. Some sections carry state from
// one setting to the next, so their settings stay together in order: a
// credential.<url>.username changes which later credential.<pattern>
// settings match, and the remote settings register promisor remotes in
// order.
func sameFetchConfiguration(want, got []configEntry, skip string) bool {
	group := func(entries []configEntry) map[string][]string {
		groups := make(map[string][]string)
		for _, entry := range entries {
			if entry.file == skip {
				continue
			}
			key, _, _ := strings.Cut(entry.setting, "\n")
			section, _, _ := strings.Cut(key, ".")
			if section == "user" || section == "author" || section == "committer" {
				continue
			}
			variable := section
			if section != "credential" && section != "remote" {
				variable += "." + key[strings.LastIndex(key, ".")+1:]
			}
			groups[variable] = append(groups[variable], entry.setting)
		}
		return groups
	}
	return maps.EqualFunc(group(want), group(got), slices.Equal)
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
	read := func(args ...string) (string, error) {
		output, err := runCheckoutGit(executor, readCheckoutConfig, source.Git(args...))
		return strings.TrimSpace(string(output)), err
	}
	preferred := []string{"origin"}
	if branch != "" {
		tracked, err := read("config", "--default=", "--get", "branch."+branch+".remote")
		if err != nil {
			return CheckoutSource{}, false, err
		}
		preferred = []string{tracked, "origin"}
	}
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
		url, err := read("ls-remote", "--get-url", "--", remote)
		if err != nil {
			return CheckoutSource{}, false, err
		}
		if RedactOriginCredentials(url) == source.Address {
			source.Address = remote
			return source, true, nil
		}
	}
	return source, false, nil
}

// listedRemotes is the remotes `git remote` lists with args.
func listedRemotes(executor CommandExecutor, args []string) ([]string, error) {
	listed, err := checkoutGitOutput(executor, slices.Concat(args, []string{"remote"}))
	if err != nil {
		return nil, err
	}
	var remotes []string
	for _, remote := range strings.Split(listed, "\n") {
		if remote = strings.TrimRight(remote, "\r"); remote != "" {
			remotes = append(remotes, remote)
		}
	}
	return remotes, nil
}

// checkoutGitOutput runs `git args` and returns its trimmed output, which
// can hold credentials; an error when Git fails.
func checkoutGitOutput(executor CommandExecutor, args []string) (string, error) {
	output, err := checkoutGit(executor, readCheckoutConfig, args)
	return strings.TrimSpace(string(output)), err
}

const (
	readCheckoutConfig = "read the checkout's Git configuration"
	pointScratchHead   = "point the scratch repository's HEAD at the checkout's branch"
)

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
