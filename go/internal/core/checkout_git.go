package core

import (
	"errors"
	"fmt"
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
// configuration the command runs in, because a scratch repository evaluates
// conditional includes differently.
type CheckoutSource struct {
	// Checkout is the checkout's worktree root; empty when there is none and
	// Git reads only the user's and the system's configuration.
	Checkout string
	// Args are the global options that put Git in that configuration.
	Args []string
	// Address is what Git is told to contact: the name of a remote that
	// resolves to the accepted URL, or else that URL.
	Address string
}

// ReadCheckoutSource is CheckoutSource for a command that writes nothing,
// such as ls-remote, which runs in the checkout at path. path may be any
// directory in it; an empty or missing path, or one Git will not open as a
// work tree, has no checkout, and the command reads only the user's and the
// system's configuration.
func ReadCheckoutSource(executor CommandExecutor, path, fetchURL string) (CheckoutSource, error) {
	root, _, err := findCheckout(executor, path)
	if err != nil || root == "" {
		return CheckoutSource{Address: fetchURL}, err
	}
	return checkoutSourceIn(executor, root, []string{"-C", root}, fetchURL)
}

// ScratchCheckoutSource is CheckoutSource for a command that writes, such as
// a shallow or filtered fetch, which must never write into the checkout at
// path. It prepares scratch, a repository Mjolnir owns, once: its
// configuration starts by including the checkout's, so scratch's own
// settings such as core.bare still win, and the command runs in the
// checkout's root with scratch as its repository. Git evaluates includeIf
// conditions such as gitdir: and onbranch: against scratch. With no
// checkout, the command runs in scratch.
func ScratchCheckoutSource(executor CommandExecutor, path, scratch, fetchURL string) (CheckoutSource, error) {
	root, common, err := findCheckout(executor, path)
	if err != nil || root == "" {
		return CheckoutSource{Args: []string{"-C", scratch}, Address: fetchURL}, err
	}
	configs := []string{filepath.Join(common, "config")}
	// Git decides this extension from the repository's own file alone.
	extension, err := checkoutGitOutput(executor, []string{"-C", root, "config", "--local", "--no-includes", "--type=bool", "--default=false", "--get", "extensions.worktreeConfig"})
	if err != nil {
		return CheckoutSource{}, err
	}
	if extension == "true" {
		worktree, err := checkoutGitOutput(executor, []string{"-C", root, "rev-parse", "--path-format=absolute", "--git-path", "config.worktree"})
		if err != nil {
			return CheckoutSource{}, err
		}
		configs = append(configs, worktree)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		return CheckoutSource{}, err
	}
	var include strings.Builder
	include.WriteString("[include]\n")
	for _, file := range configs {
		if strings.ContainsAny(file, "\r\n\x00") {
			return CheckoutSource{}, errors.New("the checkout's configuration path cannot be included")
		}
		quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filepath.ToSlash(file))
		include.WriteString("\tpath = \"" + quoted + "\"\n")
	}
	config := filepath.Join(scratch, "config")
	own, err := os.ReadFile(config)
	if err != nil {
		return CheckoutSource{}, err
	}
	if err := os.WriteFile(config, append([]byte(include.String()), own...), 0o600); err != nil {
		return CheckoutSource{}, err
	}
	return checkoutSourceIn(executor, root, []string{"-C", root, "--git-dir=" + scratch}, fetchURL)
}

// findCheckout returns the worktree root and the common Git directory of
// the checkout at path; an empty root when Git does not open path as a work
// tree, the way it refuses a missing directory, one outside any repository,
// a bare repository or one it does not trust.
func findCheckout(executor CommandExecutor, path string) (root, common string, err error) {
	if path == "" {
		return "", "", nil
	}
	command := NewCommandSpec("git", []string{"-C", path, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir"}).WithPurpose("find the checkout's Git configuration")
	output, err := executor.Execute(&command)
	if err != nil {
		return "", "", fmt.Errorf("find the checkout at %s: %w", path, err)
	}
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(output.Stdout), "\r\n", "\n"), "\n"), "\n")
	if output.Status != 0 || len(lines) != 2 {
		return "", "", nil
	}
	return lines[0], lines[1], nil
}

// checkoutSourceIn chooses the address in the configuration args select: the
// first remote whose URL, rewritten and without credentials, is fetchURL.
// `ls-remote --get-url` echoes a name that is not a remote, so only names
// `git remote` lists are asked.
func checkoutSourceIn(executor CommandExecutor, root string, args []string, fetchURL string) (CheckoutSource, error) {
	source := CheckoutSource{Checkout: root, Args: args, Address: fetchURL}
	remotes, err := checkoutGitOutput(executor, slices.Concat(args, []string{"remote"}))
	if err != nil {
		return CheckoutSource{}, err
	}
	for _, remote := range strings.Split(remotes, "\n") {
		remote = strings.TrimRight(remote, "\r")
		if remote == "" {
			continue
		}
		url, err := checkoutGitOutput(executor, slices.Concat(args, []string{"ls-remote", "--get-url", "--", remote}))
		if err != nil {
			return CheckoutSource{}, err
		}
		if RedactOriginCredentials(url) == fetchURL {
			source.Address = remote
			break
		}
	}
	return source, nil
}

// checkoutGitOutput runs `git args` and returns its trimmed output, which
// can hold credentials; an error when Git fails.
func checkoutGitOutput(executor CommandExecutor, args []string) (string, error) {
	command := NewCommandSpec("git", args).WithPurpose("read the checkout's Git configuration")
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return "", fmt.Errorf("read the checkout's Git configuration: %w", err)
	}
	if output.Status != 0 {
		return "", fmt.Errorf("read the checkout's Git configuration: Git exited with status %d: %s", output.Status, strings.TrimSpace(LossyUTF8(output.Stderr)))
	}
	return strings.TrimSpace(string(output.Stdout)), nil
}
