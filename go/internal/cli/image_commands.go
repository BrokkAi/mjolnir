// Port of mj-cli/src/image_commands.rs: `mj image`, which prints the base
// Containerfile, builds and publishes a project image from the repository's
// mise recipe, and compares published images with the current recipe.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// imageArgs are the arguments of `mj image`.
type imageArgs struct {
	command imageCommand
}

// imageCommand is a `mj image` subcommand.
//
//sumtype:decl
type imageCommand interface{ isImageCommand() }

// imageCommandBase prints a Containerfile baking every pinned harness into a
// base image.
type imageCommandBase struct {
	base     string
	platform string
	user     string
	workdir  string
}

// imageCommandBuild builds, pushes, and assigns an image from the
// repository's mise recipe.
type imageCommandBuild struct {
	// path is a directory inside the repository; defaults to the current
	// directory.
	path *string
	// bundle is the bundle to assign; defaults to the session's bundle or
	// this local repository.
	bundle *string
	// target is the container target whose configured image supplies the
	// base.
	target *string
	// name is the registry image name; defaults to the bundle id.
	name *string
	// print prints the deterministic Containerfile without building or
	// publishing.
	print bool
}

// imageCommandStatus compares published project images with the
// repository's current recipe.
type imageCommandStatus struct {
	// path is a directory inside the repository; defaults to the current
	// directory.
	path *string
	// bundle is the bundle to inspect; defaults to the session's bundle or
	// this local repository.
	bundle *string
	// target is the target whose base image determines the expected recipe
	// hash.
	target *string
}

func (imageCommandBase) isImageCommand()   {}
func (imageCommandBuild) isImageCommand()  {}
func (imageCommandStatus) isImageCommand() {}

// bind declares the image subcommands on cmd; run runs the parsed command.
func (args *imageArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	base := imageCommandBase{workdir: "/"}
	baseCmd := subcommand("base", "Print a Containerfile baking every pinned harness into a base image")
	meta.subcommand(baseCmd)
	baseClap := clapOf(baseCmd)
	baseClap.option("base", "Base image reference pinned by SHA-256 digest", storeString(&base.base), required())
	baseClap.option("platform", "Target platform, such as linux/amd64 or linux/arm64", storeString(&base.platform), required())
	baseClap.option("user", "User restored after installation; defaults to root", storeString(&base.user), defaultValue(""))
	baseClap.option("workdir", "Working directory for the resulting image; defaults to /", storeString(&base.workdir), defaultValue("/"))
	leaf(baseCmd, func() error {
		args.command = base
		return run()
	})

	var build imageCommandBuild
	buildCmd := subcommand("build", "Build, push, and assign an image from the repository's mise recipe")
	meta.subcommand(buildCmd)
	buildClap := clapOf(buildCmd)
	buildClap.option("path", "Directory inside the repository; defaults to the current directory", storeOptional(&build.path), pathValue())
	buildClap.option("bundle", "Bundle to assign; defaults to the session's bundle or this local repository", storeOptional(&build.bundle))
	buildClap.option("target", "Container target whose configured image supplies the base", storeOptional(&build.target))
	buildClap.option("name", "Registry image name; defaults to the bundle id", storeOptional(&build.name))
	buildClap.flag(&build.print, "print", "Print the deterministic Containerfile without building or publishing")
	leaf(buildCmd, func() error {
		args.command = build
		return run()
	})

	var status imageCommandStatus
	statusCmd := subcommand("status", "Compare published project images with the repository's current recipe")
	meta.subcommand(statusCmd)
	statusClap := clapOf(statusCmd)
	statusClap.option("path", "Directory inside the repository; defaults to the current directory", storeOptional(&status.path), pathValue())
	statusClap.option("bundle", "Bundle to inspect; defaults to the session's bundle or this local repository", storeOptional(&status.bundle))
	statusClap.option("target", "Target whose base image determines the expected recipe hash", storeOptional(&status.target))
	leaf(statusCmd, func() error {
		args.command = status
		return run()
	})
	group(cmd, true, nil)
}

// collectImageRecipe is the repository root that contains path (the current
// directory when none is given) and the recipe files found at its root.
// Ending ctx stops the search.
func collectImageRecipe(ctx context.Context, path *string) (string, map[string]string, error) {
	// Rust evaluates the current directory even when a path is given.
	current, err := os.Getwd()
	if err != nil {
		return "", nil, err
	}
	start := current
	if path != nil {
		start = *path
	}
	resolved, err := core.Canonicalize(start)
	if err != nil {
		return "", nil, l10n.Errorf("resolve recipe path: %w", err)
	}
	root := ""
	for ancestor := resolved; ; ancestor = filepath.Dir(ancestor) {
		top, err := core.IsCheckoutTop(ctx, ancestor)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", nil, l10n.Errorf("resolve recipe path: %w", ctxErr)
		}
		if err == nil && top {
			root = ancestor
			break
		}
		if filepath.Dir(ancestor) == ancestor {
			return "", nil, l10n.Errorf("--path must be inside a repository")
		}
	}
	files := map[string]string{}
	for _, name := range harnessinstall.RecipeFiles {
		text, err := os.ReadFile(filepath.Join(root, name))
		switch {
		case err == nil:
			if !utf8.Valid(text) {
				return "", nil, l10n.Errorf("read recipe %s: stream did not contain valid UTF-8", name)
			}
			files[name] = string(text)
		case errors.Is(err, os.ErrNotExist):
		default:
			return "", nil, l10n.Errorf("read recipe %s: %w", name, err)
		}
	}
	return root, files, nil
}

// runImage runs `mj image`.
func runImage(ctx context.Context, args imageArgs) error {
	var path, bundle, target, name *string
	var printOnly, status bool
	switch command := args.command.(type) {
	case imageCommandBase:
		base := harnessinstall.ImageBase{Reference: command.base, User: command.user, Workdir: command.workdir}
		text, err := harnessinstall.SessionBaseContainerfile(&base, command.platform)
		if err != nil {
			return err
		}
		fmt.Print(text)
		return nil
	case imageCommandBuild:
		path, bundle, target, name, printOnly = command.path, command.bundle, command.target, command.name, command.print
	case imageCommandStatus:
		path, bundle, target, status = command.path, command.bundle, command.target, true
	}
	type collected struct {
		path  string
		files map[string]string
		err   error
	}
	recipe, err := core.SpawnBlocking(func() collected {
		root, files, err := collectImageRecipe(ctx, path)
		return collected{path: root, files: files, err: err}
	}).Join(ctx)
	if err != nil {
		return l10n.Errorf("join recipe collection: %w", err)
	}
	if recipe.err != nil {
		return recipe.err
	}
	request := client.ImageRequest{
		Path:   recipe.path,
		Files:  recipe.files,
		Bundle: bundle,
		Target: target,
		Name:   name,
		Print:  printOnly,
	}
	if sessionID, ok := os.LookupEnv("MJ_SESSION_ID"); ok && utf8.ValidString(sessionID) {
		request.SessionID = &sessionID
	}
	api, err := apiClientConnect(ctx)
	if err != nil {
		return err
	}
	started, err := api.imageStart(ctx, &request, status)
	if err != nil {
		return err
	}
	// Ctrl-C asks the daemon to cancel the operation and then waits for the
	// cleanup it confirms, instead of ending this process.
	interrupted, stopInterrupt := signal.NotifyContext(ctx, os.Interrupt)
	defer stopInterrupt()
	offset := 0
	resubmitted := false
	for {
		follow, followErr := api.imageFollow(interrupted, started.OperationID, offset)
		if followErr != nil && interrupted.Err() != nil && ctx.Err() == nil {
			if err := api.imageCancel(ctx, started.OperationID); err != nil {
				return err
			}
			// Follow until the daemon confirms subprocess cleanup completed.
			for {
				follow, err := api.imageFollow(ctx, started.OperationID, offset)
				if err != nil {
					return err
				}
				if follow == nil {
					return l10n.Errorf("image operation ended with the previous daemon")
				}
				offset = follow.NextOffset
				if follow.Result != nil {
					if follow.Result.Err != nil {
						return l10n.Errorf("image build cancelled")
					}
					fmt.Fprintln(os.Stderr, l10n.T("The image operation completed before cancellation."))
					return printImageResult(follow.Result.Ok, status)
				}
			}
		}
		if followErr == nil && follow != nil {
			if !printOnly {
				if _, err := io.WriteString(os.Stderr, follow.Log); err != nil {
					return err
				}
			}
			offset = follow.NextOffset
			if follow.Result == nil {
				continue
			}
			if follow.Result.Err == nil {
				return printImageResult(follow.Result.Ok, status)
			}
			message := *follow.Result.Err
			if !resubmitted && strings.Contains(message, "cancelled") {
				next, err := apiClientConnect(interrupted)
				if interrupted.Err() != nil && ctx.Err() == nil {
					// The operation has already ended, so nothing is left to cancel.
					return errors.New(message)
				}
				if err != nil {
					return err
				}
				if !sameDaemonInstance(next, api) {
					fmt.Fprintln(os.Stderr, l10n.T("The daemon was replaced; resubmitting this reproducible image operation once."))
					api = next
					if started, err = api.imageStart(ctx, &request, status); err != nil {
						return err
					}
					offset = 0
					resubmitted = true
					continue
				}
			}
			return errors.New(message)
		}
		next, err := apiClientConnect(interrupted)
		if err == nil && followErr != nil && isDaemonHandoff(followErr) {
			for err == nil && sameDaemonInstance(next, api) {
				next, err = apiClientConnectAfterHandoff(interrupted)
			}
		}
		if interrupted.Err() != nil && ctx.Err() == nil {
			// The next follow finds the interrupt and cancels the operation.
			continue
		}
		if err != nil {
			return err
		}
		if resubmitted || sameDaemonInstance(next, api) {
			if followErr != nil {
				return followErr
			}
			return l10n.Errorf("unknown image operation on the current daemon; rerun %s", core.MjCommand("image build"))
		}
		fmt.Fprintln(os.Stderr, l10n.T("The daemon was replaced; resubmitting this reproducible image operation once."))
		api = next
		if started, err = api.imageStart(ctx, &request, status); err != nil {
			return err
		}
		offset = 0
		resubmitted = true
	}
}

// sameDaemonInstance is whether two connections reach the same daemon
// instance (Rust compares the two Option<&str> instance IDs).
func sameDaemonInstance(a, b *apiClient) bool {
	left, leftKnown := a.daemonInstance()
	right, rightKnown := b.daemonInstance()
	return leftKnown == rightKnown && left == right
}

// printImageResult prints what a finished image operation produced.
func printImageResult(result *client.ImageResult, status bool) error {
	if result.Containerfile != nil {
		fmt.Print(*result.Containerfile)
	}
	if result.Image != nil {
		fmt.Println(*result.Image)
	}
	if status {
		fmt.Print(renderImageStatus(result.Status))
	}
	return nil
}

// renderImageStatus is one line per published image: its platform, the
// image, and whether it matches the current recipe.
func renderImageStatus(status []client.ImageStatus) string {
	if len(status) == 0 {
		return fmt.Sprintf("No project images are recorded. Run %s to publish one.\n", core.MjCommand("image build"))
	}
	var out strings.Builder
	for _, entry := range status {
		var freshness string
		switch {
		case entry.Current != nil && *entry.Current:
			freshness = "current"
		case entry.Current != nil:
			freshness = "out of date"
		case entry.NoBuilder:
			freshness = fmt.Sprintf("unknown (no builder for %s)", entry.Platform)
		default:
			freshness = "unknown (use --target ID)"
		}
		fmt.Fprintf(&out, "%s  %s  %s\n", entry.Platform, entry.Image, freshness)
	}
	return core.VisibleReport(out.String())
}
