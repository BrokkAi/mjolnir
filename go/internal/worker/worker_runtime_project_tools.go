// Port of mj-worker/src/worker_runtime/project_tools.rs and the unix
// `prepare_project_tools` of mj-worker/src/worker_runtime/unix.rs.

// Project recipes run after clone. Failures remain repairable in-session.

//go:build unix || windows

package worker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const projectToolsLogFile = "project-tools.log"

// Only containers and Windows hosts receive recipe roots. System package
// installation and the image's record of completed hooks belong to containers.
const containerProjectTools = runtime.GOOS != "windows"

// projectToolsTakeRoots removes the controller's explicit launch directive.
// Only that directive opts a worker in. The harness never receives it.
func projectToolsTakeRoots(environment map[string]string) (*[]string, error) {
	value, ok := core.LookupEnvironment(environment, core.SessionProjectToolsRoots)
	if !ok {
		return nil, nil
	}
	removeEnvKey(environment, core.SessionProjectToolsRoots)
	var roots []string
	if err := json.Unmarshal([]byte(value), &roots); err != nil {
		return nil, fmt.Errorf("read project tool checkout roots: %w", err)
	}
	if roots == nil {
		return nil, errors.New("read project tool checkout roots: invalid type: null, expected a sequence")
	}
	// A remote workspace can be relative to the worker's startup directory.
	// mise starts at the volume root and trusts only absolute paths.
	for i, root := range roots {
		if !filepath.IsAbs(root) {
			absolute, err := core.AbsolutePath(root)
			if err != nil {
				return nil, fmt.Errorf("resolve project tool checkout %s: %w", root, err)
			}
			roots[i] = absolute
		}
	}
	return &roots, nil
}

// projectToolsApplyEnvironment is the single owner for both preparation
// commands and the final harness environment, applied only when a checkout
// has a recipe. Image-provided values win so prebuilt installs remain
// reusable.
func projectToolsApplyEnvironment(environment map[string]string, roots []string, mise *string) error {
	host := core.ThisMachineOS()
	data, _ := core.LookupEnvironment(environment, "MISE_DATA_DIR")
	// RUSTUP_HOME and CARGO_HOME are left to the image: unset, rustup uses
	// $HOME/.rustup and $HOME/.cargo, the same HOME for this step and the
	// harness, so an image's existing toolchain stays visible.
	var trusted []string
	configured, _ := core.LookupEnvironment(environment, "MISE_TRUSTED_CONFIG_PATHS")
	for _, path := range core.SplitPathListForTarget(configured, host) {
		if path != "" && !slices.ContainsFunc(roots, func(root string) bool { return workerRuntimePathEqual(root, path) }) {
			trusted = append(trusted, path)
		}
	}
	trusted = append(trusted, roots...)
	trustedPaths, err := core.JoinPathListForTarget(trusted, host)
	if err != nil {
		return err
	}
	core.SetEnvironmentForTarget(environment, "MISE_TRUSTED_CONFIG_PATHS", trustedPaths, host)
	core.SetEnvironmentForTarget(environment, "MISE_IDIOMATIC_VERSION_FILE_ENABLE_TOOLS", "rust,node,python,ruby,go", host)
	shims := core.Join(data, "shims")
	if host.IsWindows() {
		// mise expands ~ for its data and shim directories, but PATH does not.
		custom, _ := core.LookupEnvironment(environment, "MISE_SHIMS_DIR")
		home, _ := core.LookupEnvironment(environment, "USERPROFILE")
		if home == "" {
			home, _ = core.UserHome()
		}
		shims, err = core.ExpandHome(cmp.Or(custom, shims), &home)
		if err != nil {
			return err
		}
	}
	inherited, _ := core.LookupEnvironment(environment, "PATH")
	old := core.SplitPathListForTarget(inherited, host)
	var wrappers []string
	for _, name := range launcherBinEnvs {
		if bin, _ := core.LookupEnvironment(environment, name); bin != "" {
			wrappers = append(wrappers, bin)
		}
	}
	var miseDirectory *string
	if mise != nil {
		if parent, ok := workerRuntimePathParent(*mise); ok {
			miseDirectory = &parent
		}
	}
	entries := slices.Clone(wrappers)
	entries = append(entries, shims)
	if miseDirectory != nil {
		entries = append(entries, *miseDirectory)
	}
	for _, entry := range old {
		if workerRuntimePathEqual(entry, shims) ||
			(miseDirectory != nil && workerRuntimePathEqual(entry, *miseDirectory)) ||
			slices.ContainsFunc(wrappers, func(wrapper string) bool { return workerRuntimePathEqual(entry, wrapper) }) {
			continue
		}
		entries = append(entries, entry)
	}
	path, err := core.JoinPathListForTarget(entries, host)
	if err != nil {
		return err
	}
	core.SetEnvironmentForTarget(environment, "PATH", path, host)
	return nil
}

// projectRecipesStalled is a checkout's recipe files that did not answer in
// time. It refuses the launch; any other project tools failure is a notice, and
// the session continues.
type projectRecipesStalled struct {
	path string
	err  error
}

func (e projectRecipesStalled) Error() string {
	return fmt.Sprintf("the project's recipe files did not respond at %s: %s. Make sure their file system responds, then try again", e.path, e.err)
}

func (e projectRecipesStalled) Unwrap() error { return e.err }

// projectRecipe is the recipe files one directory holds, by name.
type projectRecipe struct {
	root  string
	files map[string]recipeFile
	// err is why a file could not be looked for.
	err error
}

type recipeFile struct {
	contents []byte
	// err is why the contents could not be read.
	err error
}

// names is the files the directory holds, in the order of RecipeFiles.
func (r projectRecipe) names() []string {
	var names []string
	for _, name := range harnessinstall.RecipeFiles {
		if _, present := r.files[name]; present {
			names = append(names, name)
		}
	}
	return names
}

// readError is why some of the recipe could not be read; nil when all was.
func (r projectRecipe) readError() error {
	if r.err != nil {
		return r.err
	}
	for _, name := range r.names() {
		if err := r.files[name].err; err != nil {
			return err
		}
	}
	return nil
}

// readCheckoutRecipes is readProjectRecipes for checkouts, which the session
// cannot do without: one that does not answer within the step's limit is
// projectRecipesStalled.
func readCheckoutRecipes(
	ctx context.Context,
	workerRoot string,
	status *async.WatchCell[preparationSnapshot],
	step string,
	checkouts []string,
	reads harnessPreparationReads,
) ([]projectRecipe, error) {
	recipes, stuckAt, err := readProjectRecipes(ctx, workerRoot, status, step, checkouts, reads)
	if errors.Is(err, context.DeadlineExceeded) {
		err = projectRecipesStalled{path: stuckAt, err: err}
	}
	return recipes, err
}

// readImageRecipe is the recipe the image was built from. It is only evidence
// that the image already ran a postinstall hook, so when it cannot be read, or
// does not answer in time, it counts as absent. The error is only ever ctx's
// cancellation.
func readImageRecipe(ctx context.Context, workerRoot string, status *async.WatchCell[preparationSnapshot], reads harnessPreparationReads) (projectRecipe, error) {
	recipes, stuckAt, err := readProjectRecipes(ctx, workerRoot, status, "project-tools-image", []string{harnessinstall.ImageRecipeDir}, reads)
	if ctx.Err() != nil {
		return projectRecipe{}, cmp.Or(err, ctx.Err())
	}
	if err == nil {
		err = recipes[0].readError()
	}
	if err != nil {
		slog.Warn("could not read the recipe the image was built from; running the postinstall hooks again",
			"path", cmp.Or(stuckAt, harnessinstall.ImageRecipeDir), "error", err)
		return projectRecipe{}, nil
	}
	return recipes[0], nil
}

// readProjectRecipes reads the recipe files of roots, in their order, as a
// preparation step of its own. stuckAt is the file that did not answer within
// the step's limit. The contents are read even where a name would do, because a
// file system that no longer answers can still answer a stat from its cache. Any
// other failure is in the recipe, for the caller that needs the file.
func readProjectRecipes(
	ctx context.Context,
	workerRoot string,
	status *async.WatchCell[preparationSnapshot],
	step string,
	roots []string,
	reads harnessPreparationReads,
) (recipes []projectRecipe, stuckAt string, err error) {
	budget, err := preparationStep(ctx, workerRoot, status, step, reads.workspaceTimeout)
	if err != nil {
		return nil, "", err
	}
	return allAnswered(readDirectories(ctx, &budget, roots, func(ctx context.Context, root string, reading func(string)) (projectRecipe, error) {
		return readProjectRecipe(ctx, root, reads, reading)
	}))
}

// readProjectRecipe names each path before it touches it, and touches none once
// ctx has ended, which is its only error. When a file cannot be checked before
// any was found, it is unknown whether root has a recipe: the result then has no
// files, only that failure.
func readProjectRecipe(ctx context.Context, root string, reads harnessPreparationReads, reading func(path string)) (projectRecipe, error) {
	recipe := projectRecipe{root: root, files: map[string]recipeFile{}}
	for _, name := range harnessinstall.RecipeFiles {
		path := filepath.Join(root, name)
		if err := ctx.Err(); err != nil {
			return projectRecipe{}, err
		}
		reading(path)
		info, err := reads.stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			recipe.err = cmp.Or(recipe.err, fmt.Errorf("check project recipe %s: %w", path, err))
			if len(recipe.files) == 0 {
				return recipe, nil
			}
			continue
		}
		// Reading anything else, such as a pipe or a device, may never end.
		if !info.Mode().IsRegular() {
			recipe.files[name] = recipeFile{err: fmt.Errorf("read %s: not a regular file", path)}
			continue
		}
		if err := ctx.Err(); err != nil {
			return projectRecipe{}, err
		}
		contents, err := reads.readFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			err = fmt.Errorf("read %s: %w", path, err)
		}
		recipe.files[name] = recipeFile{contents: contents, err: err}
	}
	return recipe, nil
}

// projectToolsMissing is what one recipe checkout still needs, from mise's
// own status commands.
type projectToolsMissing struct {
	root string
	// files are the recipe files present in the checkout.
	files []string
	// tools are `tool@version` requests that are not installed.
	tools []string
	// packages are `manager:package` entries of `[bootstrap.packages]` that
	// are missing.
	packages []string
	// statusFailure is set when a status command failed, or when the recipe
	// could not be checked for a postinstall hook; the message then names the
	// recipe files instead of guessing tool names.
	statusFailure *string
	// hook is the recipe file whose `[hooks] postinstall` still has to run.
	hook *string
}

func (m *projectToolsMissing) isEmpty() bool {
	return len(m.tools) == 0 && len(m.packages) == 0 && m.statusFailure == nil && m.hook == nil
}

func (m *projectToolsMissing) describe() string {
	files := strings.Join(m.files, ", ")
	items := slices.Clone(m.tools)
	items = append(items, m.packages...)
	if m.hook != nil {
		items = append(items, fmt.Sprintf("the postinstall hook in %s", *m.hook))
	}
	if m.statusFailure != nil || len(items) == 0 {
		return fmt.Sprintf("everything the recipe in %s declares (%s; it is not known what is missing)", m.root, files)
	}
	return fmt.Sprintf("%s (from %s in %s)", strings.Join(items, ", "), files, m.root)
}

// projectToolsInstall is the fast part of project tools, finished before the
// harness starts: mise is present, the session environment is applied, and
// mise has said what is missing.
type projectToolsInstall struct {
	current     atomic.Pointer[installCommand]
	mise        string
	environment map[string]string
	missing     []projectToolsMissing
	// launchMs is unique per worker start, so a resumed session's messages
	// are never mistaken for an earlier launch's already-delivered ones.
	launchMs int64
}

// The installer owns this snapshot from spawn until the command returns.
type installCommand struct {
	pid  uint32
	root string
}

// miseCommand runs mise on the checkout root. mise changes to root itself. If
// it were command.Dir, the forked child would, and this process can start no
// other child until that one has: one on a file system that does not answer
// would stop every later command of the worker.
func miseCommand(mise string, root string, environment map[string]string, args []string) *exec.Cmd {
	command := exec.Command(mise, append([]string{"--cd=" + root}, args...)...)
	command.Dir = filepath.VolumeName(mise) + string(filepath.Separator)
	command.Env = workerRuntimeEnvironmentList(environment)
	return command
}

func projectToolsStatusOutput(ctx context.Context, mise string, root string, environment map[string]string, args []string) ([]byte, error) {
	joined := strings.Join(args, " ")
	// The preparation does not wait for a command it gave up on, so the worker
	// may exit first.
	output, err := core.CaptureUntilOwnerExits(ctx, miseCommand(mise, root, environment, args), math.MaxInt)
	if err != nil {
		return nil, fmt.Errorf("mise %s: %w", joined, err)
	}
	if !output.Status.Success() {
		return nil, fmt.Errorf("mise %s failed: %s: %s", joined, workFactsExitStatus(output.Status),
			strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
	}
	return output.Stdout, nil
}

func projectToolsStatus(ctx context.Context, mise string, root string, environment map[string]string, args []string) (any, error) {
	output, err := projectToolsStatusOutput(ctx, mise, root, environment, args)
	if err != nil {
		return nil, err
	}
	value, err := jsonvalue.Parse(output)
	if err != nil {
		return nil, fmt.Errorf("read mise %s output: %w", strings.Join(args, " "), err)
	}
	return value, nil
}

// projectToolsStatusIn asks mise which tools and packages root still needs.
func projectToolsStatusIn(ctx context.Context, mise string, root string, environment map[string]string) (projectToolsMissing, error) {
	missing := projectToolsMissing{root: root}
	// `mise ls --missing --json`: an object keyed by tool name whose records
	// list the requested versions that are not installed.
	// `mise bootstrap packages status --json`: see unsatisfiedPackages.
	//
	// `ls --missing` silently omits a request mise cannot resolve (an
	// unknown tool); a dry run fails for it, and the failure then makes
	// the installation run so the broken recipe is reported.
	if _, err := projectToolsStatusOutput(ctx, mise, root, environment, []string{"install", "--dry-run"}); err != nil {
		return projectToolsMissing{}, err
	}
	tools, err := projectToolsStatus(ctx, mise, root, environment, []string{"ls", "--missing", "--json"})
	if err != nil {
		return projectToolsMissing{}, err
	}
	if object, ok := tools.(jsonvalue.Object); ok {
		for _, member := range object {
			records, _ := member.Value.([]any)
			for _, record := range records {
				if installed := projectToolsIndex(record, "installed"); installed != false {
					continue
				}
				version := "latest"
				if requested, ok := projectToolsIndex(record, "requested_version").(string); ok {
					version = requested
				} else if fallback, ok := projectToolsIndex(record, "version").(string); ok {
					version = fallback
				}
				missing.tools = append(missing.tools, fmt.Sprintf("%s@%s", member.Key, version))
			}
		}
	}
	if !containerProjectTools {
		return missing, nil
	}
	packages, err := projectToolsStatus(ctx, mise, root, environment, []string{"bootstrap", "packages", "status", "--json"})
	if err != nil {
		return projectToolsMissing{}, err
	}
	missing.packages = unsatisfiedPackages(packages)
	return missing, nil
}

// projectToolsIndex is serde_json's `value[key]`: the member of an object,
// nil (JSON null) for anything else.
func projectToolsIndex(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

// pendingPostinstallHook: a global `[hooks] postinstall` runs on every
// `mise install`, and no status command says whether it is satisfied. An
// image built from exactly this recipe ran it at build time; anywhere else
// (a stale image, or a container whose earlier install stopped during the
// hook) it still has to run. Returns the recipe file that declares the hook
// in that case.
//
// image is asked only when the checkout declares a hook.
func pendingPostinstallHook(checkout projectRecipe, image func() (projectRecipe, error)) (*string, error) {
	if err := checkout.readError(); err != nil {
		return nil, err
	}
	var hook *string
	for _, file := range checkout.names() {
		if !strings.HasSuffix(file, ".toml") || file == "rust-toolchain.toml" {
			continue
		}
		var table map[string]any
		var err error
		contents := checkout.files[file].contents
		if utf8.Valid(contents) {
			table, err = core.TOMLTableFromStr(string(contents))
		}
		if !utf8.Valid(contents) || err != nil {
			return nil, fmt.Errorf("parse %s", filepath.Join(checkout.root, file))
		}
		if hooks, ok := table["hooks"].(map[string]any); ok {
			if _, ok := hooks["postinstall"]; ok && hook == nil {
				declared := file
				hook = &declared
			}
		}
	}
	if hook == nil {
		return nil, nil
	}
	built, err := image()
	if err != nil {
		return nil, err
	}
	if maps.EqualFunc(checkout.files, built.files, func(a, b recipeFile) bool { return bytes.Equal(a.contents, b.contents) }) {
		return nil, nil
	}
	return hook, nil
}

// unsatisfiedPackages are the `[bootstrap.packages]` entries that `mise
// bootstrap packages apply` would change, from `mise bootstrap packages
// status --json`: package managers whose packages carry a `state` of
// "installed", "missing" or "version_mismatch". mise 2026.11.9 reports a `*`
// request as a version mismatch whatever version is installed, so that one
// mismatch counts as satisfied.
func unsatisfiedPackages(status any) []string {
	unsatisfied := []string{}
	object, _ := status.(jsonvalue.Object)
	for _, member := range object {
		packages, _ := projectToolsIndex(member.Value, "packages").([]any)
		for _, pkg := range packages {
			requested, ok := projectToolsIndex(pkg, "requested_version").(string)
			if !ok {
				requested = "latest"
			}
			needed := projectToolsIndex(pkg, "desired_state") == "present"
			if needed {
				state, _ := projectToolsIndex(pkg, "state").(string)
				switch state {
				case "installed":
					needed = false
				case "version_mismatch":
					needed = requested != "*"
				}
			}
			if !needed {
				continue
			}
			name, ok := projectToolsIndex(pkg, "package").(string)
			if !ok {
				name = "?"
			}
			switch requested {
			case "latest", "*":
				unsatisfied = append(unsatisfied, fmt.Sprintf("%s:%s", member.Key, name))
			default:
				unsatisfied = append(unsatisfied, fmt.Sprintf("%s:%s=%s", member.Key, name, requested))
			}
		}
	}
	return unsatisfied
}

// projectToolsPlan installs mise if the image has none, applies the session
// environment and asks mise what each recipe checkout is missing. nil when
// there is nothing to install.
//
// A status command that does not answer in time is killed and left behind, so
// it does not keep the preparation gate. What it would have said is unknown, so
// nothing is installed in that checkout: an installation could get stuck in the
// same place.
func projectToolsPlan(ctx context.Context, workerRoot string, recipes []projectRecipe, environment map[string]string, status *async.WatchCell[preparationSnapshot], relay *RelayCell, reads harnessPreparationReads) (*projectToolsInstall, error) {
	roots := make([]string, len(recipes))
	for index, recipe := range recipes {
		if recipe.err != nil {
			return nil, recipe.err
		}
		roots[index] = recipe.root
	}
	// Installing mise itself (when the image has none) has its own limits.
	if _, err := preparationStep(ctx, workerRoot, status, projectToolsInstallStep, 0); err != nil {
		return nil, err
	}
	mise, err := harnessinstall.EnsureMiseRuntime(ctx, environment)
	if err != nil {
		return nil, fmt.Errorf("install mise runtime: %w", err)
	}
	if err := projectToolsApplyEnvironment(environment, roots, &mise); err != nil {
		return nil, err
	}
	budget, err := preparationStep(ctx, workerRoot, status, "project-tools-status", reads.workspaceTimeout)
	if err != nil {
		return nil, err
	}
	// A command may outlive this call, so it works on its own copy.
	commandEnvironment := maps.Clone(environment)
	reported := readDirectories(ctx, &budget, roots, func(ctx context.Context, root string, _ func(string)) (projectToolsMissing, error) {
		return projectToolsStatusIn(ctx, mise, root, commandEnvironment)
	})
	install := &projectToolsInstall{
		mise:        mise,
		environment: maps.Clone(environment),
		launchMs:    time.Now().UnixMilli(),
	}
	// Nothing here may fail for another reason than cancellation: what follows
	// decides whether the launch goes on.
	var answered, recheck []int
	var unanswered []string
	for index, root := range roots {
		err := reported[index].err
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			slog.Warn("mise did not answer in time; installing no project tools in this checkout",
				"checkout", root, "error", budget.deadlineError())
			unanswered = append(unanswered, root)
			recheck = append(recheck, index)
			continue
		}
		if err != nil {
			failure := err.Error()
			reported[index].value = projectToolsMissing{root: root, statusFailure: &failure}
		}
		answered = append(answered, index)
		if reported[index].value.isEmpty() {
			recheck = append(recheck, index)
		}
	}
	current := slices.Clone(recipes)
	if len(recheck) != 0 {
		// mise may have been stuck on the checkout. If the checkout does not
		// answer now either, refuse the launch rather than start the harness
		// there. An answer does not prove that the checkout is well.
		//
		// Where mise found nothing missing, only a postinstall hook decides
		// whether to install, and it may have been edited since the first read.
		again := make([]string, len(recheck))
		for position, index := range recheck {
			again[position] = roots[index]
		}
		read, err := readCheckoutRecipes(ctx, workerRoot, status, "project-tools-recheck", again, reads)
		if err != nil {
			return nil, err
		}
		for position, index := range recheck {
			current[index] = read[position]
		}
	}
	if len(unanswered) != 0 {
		if err := install.tellSkipped(relay, unanswered); err != nil {
			return nil, err
		}
	}
	// Read at most once, also when that fails.
	image := sync.OnceValues(func() (projectRecipe, error) {
		if !containerProjectTools {
			return projectRecipe{}, nil
		}
		return readImageRecipe(ctx, workerRoot, status, reads)
	})
	for _, index := range answered {
		found := reported[index].value
		found.files = recipes[index].names()
		if found.isEmpty() {
			hook, err := pendingPostinstallHook(current[index], image)
			if ctx.Err() != nil {
				return nil, cmp.Or(err, ctx.Err())
			}
			if err != nil {
				// Somebody may be writing the file. Install, so that mise reads
				// it again and reports what is wrong with it.
				failure := err.Error()
				found.statusFailure = &failure
			} else {
				found.files, found.hook = current[index].names(), hook
			}
		}
		if !found.isEmpty() {
			install.missing = append(install.missing, found)
		}
	}
	if len(install.missing) == 0 {
		return nil, nil
	}
	return install, nil
}

const projectToolsMessageSource = "project-tools"

// projectToolsInstallStep is the step that installs mise itself.
const projectToolsInstallStep = "Install project tools"

// tellSkipped tells the user and the agent that nothing is installed in roots,
// where mise did not say what is missing.
func (i *projectToolsInstall) tellSkipped(relay *RelayCell, roots []string) error {
	return RelayWriteValue(relay, func(owner *DurableRelay) error {
		for index, root := range roots {
			notice := l10n.Msg("mise did not answer in time in %s, so Mjolnir did not install the project tools of that checkout. The session continues. To install them, run `mise bootstrap packages apply --yes` and then `mise install` in that checkout.", root)
			if !containerProjectTools {
				notice = l10n.Msg("mise did not answer in time in %s, so Mjolnir did not install the project tools of that checkout. The session continues. To install them, run `mise install` in that checkout.", root)
			}
			if _, err := owner.RecordObservation(core.RelayObservationNotice{Message: notice.English(), Words: &notice}); err != nil {
				return err
			}
			text := "Mjolnir: " + notice.English()
			if containerProjectTools {
				text = fmt.Sprintf("Mjolnir: mise did not say in time which project tools are missing in %s, so nothing is being installed there. "+
					"Commands that need those tools may fail, or run a different version the image already has. "+
					"To install them, run `mise bootstrap packages apply --yes` and then `mise install` in that checkout.", root)
			}
			key := fmt.Sprintf("project-tools-%d-skipped-%d", i.launchMs, index)
			if err := owner.DeliverAgentMessage(projectToolsMessageSource, key, text); err != nil {
				return err
			}
		}
		return nil
	})
}

// tellAgentStarted tells the agent, before it starts, what is being
// installed.
func (i *projectToolsInstall) tellAgentStarted(relay *RelayCell) error {
	descriptions := make([]string, len(i.missing))
	for index := range i.missing {
		descriptions[index] = i.missing[index].describe()
	}
	source := "image"
	if !containerProjectTools {
		source = "Windows account"
	}
	text := fmt.Sprintf("Mjolnir: this session's project tools are being installed in the background: %s. "+
		"Until Mjolnir sends a second message saying the install finished, commands that need those tools may wait, fail, "+
		"or run a different version the %s already has, so hold off on builds and tests that depend on them.",
		strings.Join(descriptions, "; "), source)
	key := fmt.Sprintf("project-tools-%d-started", i.launchMs)
	return RelayWriteValue(relay, func(owner *DurableRelay) error {
		return owner.DeliverAgentMessage(projectToolsMessageSource, key, text)
	})
}

// run runs the installation with no deadline, then tells the agent the
// result. Cancelling ctx terminates the running command's process group.
func (i *projectToolsInstall) run(ctx context.Context, workerRoot string, relay *RelayCell) {
	key := fmt.Sprintf("project-tools-%d-finished", i.launchMs)
	logPath := filepath.Join(workerRoot, projectToolsLogFile)
	notices, failures, err := i.install(ctx, workerRoot)
	// Cancellation is Rust's abort of the task: nothing more is said.
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		failure := fmt.Sprintf("project tools installation could not run: %v", err)
		notices = []string{fmt.Sprintf("Project tools: %s. See %s. The session will continue.", failure, logPath)}
		failures = []string{failure}
	}
	text := "Mjolnir: the project tools finished installing. Everything listed in the message about this installation is now available."
	if len(failures) > 0 {
		repair := "`mise install`"
		if containerProjectTools {
			repair += " (and `mise bootstrap packages apply --yes` for package failures)"
		}
		text = fmt.Sprintf("Mjolnir: the project tools did not finish installing: %s. Output is in %s. "+
			"The session is otherwise unaffected: repair the recipe and rerun %s in the checkout.",
			strings.Join(failures, "; "), logPath, repair)
	}
	relay.Write(func(owner *DurableRelay) {
		for _, message := range notices {
			if _, err := owner.RecordObservation(core.RelayObservationNotice{Message: message}); err != nil {
				slog.Warn("record project tools failure notice", "error", err)
			}
		}
		if err := owner.DeliverAgentMessage(projectToolsMessageSource, key, text); err != nil {
			// The agent cannot be told, so the user is.
			slog.Warn("queue project tools result for the agent", "error", err)
			if _, err := owner.RecordObservation(core.RelayObservationNotice{Message: text}); err != nil {
				slog.Warn("record project tools result notice", "error", err)
			}
		}
	})
}

// install returns the notices for the user and the failures for the agent.
func (i *projectToolsInstall) install(ctx context.Context, workerRoot string) ([]string, []string, error) {
	logPath := filepath.Join(workerRoot, projectToolsLogFile)
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	if err != nil {
		return nil, nil, fmt.Errorf("open project tools log: %w", err)
	}
	// The log is a record of the install, not its result: a failure to close
	// it is reported without hiding what the install did.
	defer func() {
		if err := log.Close(); err != nil {
			slog.Warn("could not finish writing the project tools log; its tail may be missing",
				"path", logPath, "error", err.Error())
		}
	}()
	var commands [][]string
	if containerProjectTools {
		commands = append(commands, []string{"bootstrap", "packages", "apply", "--yes"})
	}
	commands = append(commands, []string{"install"})
	var notices, failures []string
	for _, missing := range i.missing {
		if missing.statusFailure != nil {
			text := fmt.Sprintf("\ncould not tell what is missing in %s: %s\n", missing.root, *missing.statusFailure)
			if _, err := log.WriteString(text); err != nil {
				return nil, nil, err
			}
		}
		for _, args := range commands {
			label := fmt.Sprintf("mise %s (in %s)", strings.Join(args, " "), missing.root)
			if _, err := log.WriteString(fmt.Sprintf("\n$ %s\n", label)); err != nil {
				return nil, nil, err
			}
			status, err := core.RunToFileAsync(ctx, miseCommand(i.mise, missing.root, i.environment, args), log, func(pid int) {
				i.current.Store(&installCommand{pid: uint32(pid), root: missing.root})
			})
			i.current.Store(nil)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			var failure *string
			switch {
			case err != nil:
				text := fmt.Sprintf("%s failed: %v", label, err)
				failure = &text
			case !status.Success():
				text := fmt.Sprintf("%s failed: %s", label, workFactsExitStatus(status))
				failure = &text
			}
			if failure == nil {
				continue
			}
			if _, err := log.WriteString(*failure + "\n"); err != nil {
				return nil, nil, err
			}
			notices = append(notices, fmt.Sprintf("Project tools: %s. See %s. The session will continue; repair the recipe and rerun the command.", *failure, logPath))
			failures = append(failures, *failure)
			// A broken package recipe must not block independent tool
			// installs.
		}
	}
	return notices, failures, nil
}

// backgroundInstall is the background installation, owned by the running
// harness: stopping or releasing it cancels the task, which terminates the
// running command's process group.
type backgroundInstall struct {
	install *projectToolsInstall
	cancel  context.CancelFunc
	task    *core.JoinHandle[struct{}]
}

func backgroundInstallSpawn(install *projectToolsInstall, workerRoot string, relay *RelayCell) *backgroundInstall {
	ctx, cancel := context.WithCancel(context.Background())
	task := core.Spawn(func() struct{} {
		install.run(ctx, workerRoot, relay)
		return struct{}{}
	})
	return &backgroundInstall{install: install, cancel: cancel, task: task}
}

func (b *backgroundInstall) progress() core.SuspendProgress {
	if b == nil || b.install == nil {
		return core.SuspendProgress{}
	}
	command := b.install.current.Load()
	if command == nil {
		return core.SuspendProgress{}
	}
	progress := core.SuspendProgress{InstallRoot: command.root, RemainingPids: []uint32{command.pid}}
	if processInKernelWait(command.pid) {
		progress.KernelWaitPids = []uint32{command.pid}
	}
	// The command may have finished during the lookup.
	if command != b.install.current.Load() {
		return core.SuspendProgress{}
	}
	return progress
}

// stop stops a running installation and waits until its task, and with it
// the command's process group, is gone.
func (b *backgroundInstall) stop(ctx context.Context) {
	b.cancel()
	if _, err := b.task.Join(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("project tools installation panicked", "error", err)
	}
}

// Release is Rust's Drop: it cancels the installation without waiting.
func (b *backgroundInstall) Release() {
	b.cancel()
}

// prepareProjectTools is the fast part of project tools. Whatever mise
// reports missing is installed by the returned projectToolsInstall in the background;
// the agent has already been told, so the harness starts at once. Returns
// whether the project tools environment was applied. A failure is a notice and
// the session continues, except when a checkout does not answer: that refuses
// the launch, before a reload commits.
func prepareProjectTools(ctx context.Context, root string, roots []string, config *core.WorkerLaunchConfig, baseEnvironment map[string]string, status *async.WatchCell[preparationSnapshot], relay *RelayCell, reads harnessPreparationReads) (bool, *projectToolsInstall, error) {
	spec := AcpSupervisorSpec{
		Environment:         config.Environment,
		ExcludedEnvironment: launchExcludedEnvironment(config, baseEnvironment),
	}
	environment := supervisorEnvironment(&spec, baseEnvironment)
	removeEnvKey(environment, core.SessionProjectToolsRoots)
	applied := false
	install, err := func() (*projectToolsInstall, error) {
		recipes, err := readCheckoutRecipes(ctx, root, status, "project-tools-recipes", roots, reads)
		if err != nil {
			return nil, err
		}
		for _, recipe := range recipes {
			if len(recipe.files) == 0 && recipe.err != nil {
				return nil, recipe.err
			}
		}
		recipes = slices.DeleteFunc(recipes, func(recipe projectRecipe) bool { return len(recipe.files) == 0 })
		if len(recipes) == 0 {
			// Without a recipe the image's own environment (its Rust homes,
			// PATH and tools) is left exactly as it was.
			return nil, nil
		}
		// Pin the data directory before adding shims. On Windows use the
		// account's data home, before Muse or OpenCode staged XDG_DATA_HOME.
		if data, _ := core.LookupEnvironment(environment, "MISE_DATA_DIR"); data == "" {
			data = "/var/lib/hel/mise"
			if !containerProjectTools {
				account := environment
				if config.Harness.NestedHome() {
					account = baseEnvironment
				}
				data = harnessinstall.MiseDataDirectory(core.ThisMachineOS(), account)
				if data == "" {
					return nil, errors.New("mise needs a data directory or a user profile")
				}
			}
			core.SetEnvironmentForTarget(environment, "MISE_DATA_DIR", data, core.ThisMachineOS())
		}
		if err := projectToolsApplyEnvironment(environment, roots, nil); err != nil {
			return nil, err
		}
		config.Environment = maps.Clone(environment)
		applied = true
		if status == nil {
			if _, err := preparationStep(ctx, root, nil, projectToolsInstallStep, 0); err != nil {
				return nil, err
			}
			// The running worker already owns any install in progress.
			// Resolve the same mise runtime and PATH without starting
			// another install.
			mise, err := harnessinstall.EnsureMiseRuntime(ctx, environment)
			if err != nil {
				return nil, err
			}
			if err := projectToolsApplyEnvironment(environment, roots, &mise); err != nil {
				return nil, err
			}
			config.Environment = environment
			return nil, nil
		}
		// Installing mise and asking what is missing are short; the installation
		// proper runs after the harness starts. The preparation owner cancels
		// this on close.
		install, err := projectToolsPlan(ctx, root, recipes, environment, status, relay, reads)
		if err != nil {
			return nil, err
		}
		config.Environment = maps.Clone(environment)
		if install != nil {
			if err := install.tellAgentStarted(relay); err != nil {
				return nil, err
			}
		}
		return install, nil
	}()
	var stalled projectRecipesStalled
	if err != nil && (ctx.Err() != nil || errors.As(err, &stalled)) {
		return false, nil, err
	}
	if err != nil {
		logPath := filepath.Join(root, projectToolsLogFile)
		message := fmt.Sprintf("Project tools preparation failed: %s. See %s. The session will continue.", err, logPath)
		log, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
		if openErr != nil {
			slog.Warn("open project tools failure log", "error", openErr)
		} else {
			if _, err := log.WriteString(message + "\n"); err != nil {
				slog.Warn("write project tools failure log", "error", err)
			}
			_ = log.Close()
		}
		var err error
		relay.Write(func(guard *DurableRelay) {
			_, err = guard.RecordObservation(core.RelayObservationNotice{Message: message})
		})
		if err != nil {
			return false, nil, err
		}
		install = nil
	}
	return applied, install, nil
}
