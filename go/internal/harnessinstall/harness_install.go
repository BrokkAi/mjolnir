// Port of mj-harness-install/src/harness_install.rs.

// Exact, target-local harness installations, including container fallbacks.

package harnessinstall

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/http/httpproxy"
)

const (
	installLockFile    = ".install.lock"
	installLockTimeout = 15 * time.Minute
	// Bounds a harness command that hangs, including version probes; a slow
	// container start must not fail preparation, and the user can cancel it.
	harnessCommandTimeout   = 10 * time.Minute
	managedInstallTimeout   = 15 * time.Minute
	defaultNodeDistURL      = NodeDistURL
	artifactDownloadTimeout = 10 * time.Minute
	maxArtifactBytes        = 512 * 1024 * 1024
	maxArtifactRedirects    = 10
	harnessInstallUserAgent = "mj/" + core.PackageVersion
	artifactConnectTimeout  = 30 * time.Second
	lockFilePollInterval    = 25 * time.Millisecond
	managedGCInterval       = 30 * time.Second
	extractChunkBytes       = 1 << 20
)

// artifactStallTimeout bounds a large download by progress instead of by
// artifactDownloadTimeout, which a slow link cannot meet for a file of a
// couple of hundred megabytes: the download fails when no byte arrives for
// this long. No measured limit stands behind two minutes. It is there because
// a connection that stays open and silent is reported by nothing else, and
// everyone waiting for the install would wait on it. A variable so a test
// can observe a stall without waiting for one.
var artifactStallTimeout = 2 * time.Minute

var (
	//go:embed assets/harnesses/codex/package.json
	codexPackageJSON []byte
	//go:embed assets/harnesses/codex/package-lock.json
	codexPackageLock []byte
	//go:embed assets/harnesses/claude/package.json
	claudePackageJSON []byte
	//go:embed assets/harnesses/claude/package-lock.json
	claudePackageLock []byte
	//go:embed assets/harnesses/mcode/package.json
	mcodePackageJSON []byte
	//go:embed assets/harnesses/mcode/package-lock.json
	mcodePackageLock []byte
	//go:embed assets/harnesses/muse/package.json
	musePackageJSON []byte
	//go:embed assets/harnesses/muse/package-lock.json
	musePackageLock []byte
	//go:embed assets/harnesses/dsh/package.json
	dshPackageJSON []byte
	//go:embed assets/harnesses/dsh/package-lock.json
	dshPackageLock []byte
	//go:embed assets/antigravity/runtime.json
	antigravityRuntimeJSON []byte
	//go:embed assets/muse/runtime.json
	museRuntimeJSON []byte
	//go:embed assets/opencode/runtime.json
	opencodeRuntimeJSON []byte
	//go:embed assets/node/runtime.json
	nodeRuntimeJSON []byte
	//go:embed assets/kimi/runtime.json
	kimiRuntimeJSON []byte
	//go:embed assets/grok/runtime.json
	grokRuntimeJSON []byte
	//go:embed assets/copilot/runtime.json
	copilotRuntimeJSON []byte

	//go:embed assets/vibe/runtime.json
	vibeRuntimeJSON []byte
)

type ManagedHarness struct {
	Command     string
	Args        []string
	Environment map[string]string
	// Entrypoint is the installed harness executable itself. For an adapter
	// that is launched through a shell bootstrap, this is the native harness
	// or ACP binary the bootstrap would exec; login fallbacks use it directly.
	Entrypoint string
	// CLIEntrypoint is the harness command-line program installed beside an
	// ACP adapter.
	CLIEntrypoint string
	// LeasePath and CacheRoot are nil for a baked installation, which holds
	// no lease and lives outside any cache.
	LeasePath   *string
	CacheRoot   *string
	lease       *core.FileLock
	managedNode *ManagedNodeRuntime
	// installRoot is this launch's install directory with symlinks
	// resolved (resolvedInstallRoot): the directory the lease file sits
	// in for a leased install, the baked directory otherwise. The
	// managed Node.js runtime is installed separately and is never
	// under it.
	installRoot string
}

// resolvedInstallRoot is install with symlinks resolved: the work-facts
// scan compares it against /proc/<pid>/exe, which reports the resolved
// executable path, so a configured cache path behind a symlink would
// never prefix-match the real helper. "" when resolution fails — then
// no root is recorded and the provenance proof stays inactive rather
// than judging against a path the kernel never reports.
func resolvedInstallRoot(install string) string {
	resolved, err := core.EvalSymlinks(install)
	if err != nil {
		slog.Warn("could not resolve the harness install root; lazy-helper provenance is off for this launch", "path", install, "error", err)
		return ""
	}
	return resolved
}

// InstallRoot is the directory this launch's harness executables were
// installed under, or "" when the launch names none.
func (m *ManagedHarness) InstallRoot() string {
	if m == nil {
		return ""
	}
	return m.installRoot
}

// Release is Rust's Drop: it releases the installation's lease and the
// managed Node.js lease it holds.
func (m *ManagedHarness) Release() {
	if m.lease != nil {
		m.lease.Drop()
	}
	if m.managedNode != nil {
		m.managedNode.Release()
	}
}

// NodeRuntimeSource describes the selected toolchain's owner.
type NodeRuntimeSource string

const (
	NodeRuntimeManaged NodeRuntimeSource = "managed"
	NodeRuntimeBaked   NodeRuntimeSource = "baked"
	NodeRuntimeAmbient NodeRuntimeSource = "ambient"
	NodeRuntimeImage   NodeRuntimeSource = "image"
)

// ManagedNodeRuntime holds the selected toolchain and any managed cache lease.
type ManagedNodeRuntime struct {
	Source    NodeRuntimeSource
	Node      string
	Npm       string
	Npx       string
	path      string
	leasePath *string
	lease     *core.FileLock
}

func newNodeRuntime(source NodeRuntimeSource, root string) *ManagedNodeRuntime {
	bin := nodeBinDir(root)
	if runtime.GOOS == "windows" {
		return &ManagedNodeRuntime{Source: source, Node: filepath.Join(bin, "node.exe"), Npm: filepath.Join(bin, "node_modules", "npm", "bin", "npm-cli.js"), Npx: filepath.Join(bin, "node_modules", "npm", "bin", "npx-cli.js"), path: root}
	}
	return &ManagedNodeRuntime{Source: source, Node: filepath.Join(bin, "node"), Npm: filepath.Join(bin, "npm"), Npx: filepath.Join(bin, "npx"), path: root}
}

// Release is Rust's Drop: it releases the installation's lease.
func (r *ManagedNodeRuntime) Release() {
	if r.lease != nil {
		r.lease.Drop()
	}
}

type ManagedNodeHealthKind int

const (
	ManagedNodeHealthMissing ManagedNodeHealthKind = iota
	ManagedNodeHealthUsable
	ManagedNodeHealthUnusable
)

// ManagedNodeHealth is Rust's private enum; Reason is set only for Unusable.
type ManagedNodeHealth struct {
	Kind   ManagedNodeHealthKind
	Reason string
}

func (h ManagedNodeHealth) unusableReason() (string, bool) {
	if h.Kind == ManagedNodeHealthUnusable {
		return h.Reason, true
	}
	return "", false
}

func (r *ManagedNodeRuntime) Path() string { return r.path }

// LeasePath is nil for a baked runtime, which holds no lease.
func (r *ManagedNodeRuntime) LeasePath() *string { return r.leasePath }

// SpawnGCOn starts the periodic collection of obsolete installations of
// harness under root. It stops when ctx is cancelled; the returned channel
// closes when it has stopped.
func SpawnGCOn(ctx context.Context, root string, harness core.HarnessKind) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(managedGCInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			collected, err := core.SpawnBlocking(func() error {
				return collectObsoleteInstalls(filepath.Join(root, harness.ID()), core.Pin(harness).InstallID)
			}).Join(ctx)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || core.IsRuntimeShuttingDown(err) {
					slog.Debug("managed harness garbage collection task stopped", "error", err, "harness", harness.ID())
					return
				}
				slog.Error("managed harness garbage collection task failed", "error", err, "harness", harness.ID())
				return
			}
			if collected != nil {
				slog.Warn("managed harness garbage collection failed", "error", collected, "harness", harness.ID())
			}
		}
	}()
	return done
}

// Located is the launch Locate selected for one harness.
type Located struct {
	Command string
	Args    []string
	// Environment holds the variables the launch adds to the harness
	// environment.
	Environment map[string]string
	// Entrypoint is the harness or ACP executable the launch runs, when
	// Mjolnir chose it. Nil for a target's own launch command, whose programs
	// Mjolnir does not name.
	Entrypoint *string
	// CLIEntrypoint is the harness command-line program beside that
	// executable, under the same condition.
	CLIEntrypoint *string
	// Managed is the managed installation the launch runs, which holds its
	// lease. Always nil under HarnessRuntimePolicyImage.
	Managed *ManagedHarness
	// Node owns a toolchain lease when the chosen bridge is ambient.
	Node *ManagedNodeRuntime
}

// Release drops all resources owned by a standalone location.
func (l *Located) Release() {
	if l.Managed != nil {
		l.Managed.Release()
		l.Managed = nil
	}
	if l.Node != nil {
		l.Node.Release()
		l.Node = nil
	}
}

func locatedManaged(managed *ManagedHarness) Located {
	entrypoint, cliEntrypoint := managed.Entrypoint, managed.CLIEntrypoint
	environment := make(map[string]string, len(managed.Environment))
	for name, value := range managed.Environment {
		environment[name] = value
	}
	return Located{
		Command:       managed.Command,
		Args:          append([]string(nil), managed.Args...),
		Environment:   environment,
		Entrypoint:    &entrypoint,
		CLIEntrypoint: &cliEntrypoint,
		Managed:       managed,
	}
}

func locatedUnchosen(command string, args []string) Located {
	return Located{
		Command:     command,
		Args:        append([]string(nil), args...),
		Environment: map[string]string{},
	}
}

// Locate selects the harness launch for policy. This is the one place that
// decides where a harness comes from; sessions, the model-discovery probe,
// `mj login` and quota checks all ask it.
//
// environment is already resolved: worker callers include the account's login
// environment, while interactive login callers pass their terminal
// environment. This function never starts a login shell. command and args are
// the launch the controller described. A command that is not Mjolnir's
// built-in launch (FallbackLaunch or a bare npm bridge name) is the profile's
// own and is kept as given.
//
//   - HarnessRuntimePolicyManaged runs the managed installation.
//   - HarnessRuntimePolicyAmbient runs the target's bridge when it is present
//     and compatible, and otherwise the managed installation.
//   - HarnessRuntimePolicyImage runs the image's pinned programs. A missing or
//     incompatible one is an error; nothing is installed and no managed cache
//     is consulted.
//
// IsBuiltInHarnessLaunch identifies launch descriptions owned by Mjolnir.
func IsBuiltInHarnessLaunch(harness core.HarnessKind, executionPolicy core.ExecutionPolicy, command string, args []string) bool {
	bridge, hasBridge := core.NpmBridgeFor(harness)
	return (hasBridge && bridge.MatchesLauncher(command, args)) || core.IsFallbackLaunch(harness, executionPolicy, command, args)
}

func Locate(ctx context.Context, policy core.HarnessRuntimePolicy, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, command string, args []string, environment map[string]string) (Located, error) {
	builtIn := IsBuiltInHarnessLaunch(harness, executionPolicy, command, args)
	if !builtIn && (policy != core.HarnessRuntimePolicyManaged || harness == core.HarnessKindDsh) {
		located := locatedUnchosen(command, args)
		if policy == core.HarnessRuntimePolicyImage {
			path, found, err := FindCommand(command, environment)
			if err != nil {
				return Located{}, err
			}
			if found {
				entrypoint, err := ReadNodeEntrypoint(path)
				if err != nil {
					return Located{}, err
				}
				if entrypoint.Uses {
					located.Node, err = SelectNodeRuntimeFor(ctx, harness, environment, policy, NodeInterpreter, false)
					if err != nil {
						return Located{}, err
					}
					if key, value, ok := core.LookupEnvironmentKey(environment, "PATH"); ok {
						located.Environment[key] = value
					}
				}
			}
		}
		return located, nil
	}
	var node *ManagedNodeRuntime
	if policy.MayInstall() && core.HarnessUsesNodeRuntime(harness) {
		var err error
		node, err = SelectNodeRuntimeFor(ctx, harness, environment, policy, NodeToolchain, true)
		if err != nil {
			return Located{}, err
		}
	}
	located, err := locateWithNode(ctx, policy, harness, executionPolicy, command, args, environment, node)
	if err != nil {
		if node != nil {
			node.Release()
		}
		return Located{}, err
	}
	if located.Managed != nil {
		located.Managed.managedNode = node
	} else if node != nil {
		located.Node = node
	}
	if located.Node != nil {
		node = located.Node
	}
	if node != nil {
		if key, path, ok := core.LookupEnvironmentKey(environment, "PATH"); ok {
			located.Environment[key] = path
		}
	}
	return located, nil
}

// LocateWithNode reuses the caller-owned toolchain for this launch.
func LocateWithNode(ctx context.Context, policy core.HarnessRuntimePolicy, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, command string, args []string, environment map[string]string, node *ManagedNodeRuntime) (Located, error) {
	return locateWithNode(ctx, policy, harness, executionPolicy, command, args, environment, node)
}

func locateWithNode(ctx context.Context, policy core.HarnessRuntimePolicy, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, command string, args []string, environment map[string]string, node *ManagedNodeRuntime) (Located, error) {
	bridge, hasBridge := core.NpmBridgeFor(harness)
	builtIn := IsBuiltInHarnessLaunch(harness, executionPolicy, command, args)
	if !builtIn {
		hasBridge = false
	}
	if (harness == core.HarnessKindAntigravity || harness == core.HarnessKindDsh) && !builtIn {
		return locatedUnchosen(command, args), nil
	}
	if builtIn {
		bridge, hasBridge = core.NpmBridgeFor(harness)
	}
	managed := func() (Located, error) {
		resolved, err := resolveWithEnvironmentUsingNode(ctx, harness, executionPolicy, environment, node)
		if err != nil {
			return Located{}, err
		}
		return locatedManaged(resolved), nil
	}
	switch {
	case policy == core.HarnessRuntimePolicyImage && builtIn:
		return locateInImage(ctx, harness, executionPolicy, environment, node)
	case policy == core.HarnessRuntimePolicyImage:
		return locatedUnchosen(command, args), nil
	case policy == core.HarnessRuntimePolicyManaged:
		return managed()
	case !builtIn:
		return locatedUnchosen(command, args), nil
	case harness == core.HarnessKindAntigravity:
		program, found, err := FindAntigravityProgram(ctx, environment)
		if err != nil {
			return Located{}, err
		}
		if found {
			matches, err := antigravityMatchesPin(ctx, program, environment)
			if err != nil {
				return Located{}, err
			}
			if matches {
				acpArgs, err := nativeACPArgs(harness, executionPolicy, environment)
				if err != nil {
					return Located{}, err
				}
				entrypoint, cli := program, program
				return Located{
					Command:       program,
					Args:          acpArgs,
					Environment:   map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "true"},
					Entrypoint:    &entrypoint,
					CLIEntrypoint: &cli,
				}, nil
			}
		}
		return managed()
	case harness == core.HarnessKindGrok:
		type lookup struct {
			program string
			found   bool
			err     error
		}
		search := maps2Clone(environment)
		result, err := core.SpawnBlockingIn(ctx, func() lookup {
			program, found, err := findGrokProgram(search)
			return lookup{program, found, err}
		}).Join(ctx)
		if err != nil {
			return Located{}, fmt.Errorf("find target grok task failed: %w", err)
		}
		if result.err != nil {
			return Located{}, result.err
		}
		if result.found {
			matches, err := grokMatchesPin(ctx, result.program, environment)
			if err != nil {
				return Located{}, err
			}
			if matches {
				acpArgs, err := nativeACPArgs(harness, executionPolicy, environment)
				if err != nil {
					return Located{}, err
				}
				entrypoint, cli := result.program, result.program
				return Located{
					Command:       result.program,
					Args:          acpArgs,
					Environment:   grokRuntimeEnvironment(result.program, environment),
					Entrypoint:    &entrypoint,
					CLIEntrypoint: &cli,
				}, nil
			}
			slog.Info("target grok is not the pinned version; preparing the pinned installation", "program", result.program)
		}
		return managed()
	}
	if hasBridge {
		search := maps2Clone(environment)
		type lookup struct {
			path string
			ok   bool
			err  error
		}
		found, err := core.SpawnBlockingIn(ctx, func() lookup {
			path, ok, err := FindCommand(bridge.Command, search)
			return lookup{path, ok, err}
		}).Join(ctx)
		if err != nil {
			return Located{}, fmt.Errorf("find target bridge task failed: %w", err)
		}
		if found.err != nil {
			if !isNotFound(found.err) {
				return Located{}, found.err
			}
			slog.Info("target bridge disappeared during selection", "harness", harness.ID(), "error", found.err.Error())
			found.ok = false
		}
		if found.ok {
			compatible, err := compatibleBridge(ctx, harness, bridge, found.path, environment, policy, node)
			if err != nil {
				return Located{}, err
			}
			if compatible {
				located := locatedUnchosen(found.path, nil)
				if harness == core.HarnessKindDsh {
					launchEnvironment, err := core.DshLaunchEnvironment(environment)
					if err != nil {
						return Located{}, err
					}
					located.Environment = launchEnvironment
					entrypoint, cli := found.path, found.path
					located.Entrypoint = &entrypoint
					located.CLIEntrypoint = &cli
				}
				return located, nil
			}
		}
		slog.Info("target bridge is missing or incompatible; preparing the pinned installation", "harness", harness.ID())
	} else {
		search := maps2Clone(environment)
		type availability struct {
			ok  bool
			err error
		}
		result, err := core.SpawnBlockingIn(ctx, func() availability {
			ok, err := targetNativeHarnessIsAvailable(harness, search)
			return availability{ok, err}
		}).Join(ctx)
		if err != nil {
			return Located{}, fmt.Errorf("find target-native harness task failed: %w", err)
		}
		if result.err != nil {
			return Located{}, result.err
		}
		if result.ok {
			return locatedUnchosen(command, args), nil
		}
		slog.Info("installing the pinned harness in the target instead of relying on missing image-provided tools", "harness", harness.ID())
	}
	return managed()
}

// maps2Clone copies an environment map.
func maps2Clone(environment map[string]string) map[string]string {
	copied := make(map[string]string, len(environment))
	for name, value := range environment {
		copied[name] = value
	}
	return copied
}

func nativeACPArgs(harness core.HarnessKind, policy core.ExecutionPolicy, environment map[string]string) ([]string, error) {
	args := append([]string(nil), harness.BridgeArgs(policy)...)
	home, err := harness.HomeCLIArgsFromEnvironment(environment)
	if err != nil {
		return nil, err
	}
	return append(args, home...), nil
}

func antigravityMatchesPin(ctx context.Context, program string, environment map[string]string) (bool, error) {
	command := exec.Command(program, "--version")
	probeEnvironment := maps2Clone(environment)
	probeEnvironment["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	command.Env = harnessEnvironmentList(probeEnvironment)
	output, err := core.CaptureUntilOwnerExits(ctx, command, math.MaxInt)
	if err != nil {
		return false, fmt.Errorf("check target agy version: %w", err)
	}
	return output.Status != nil && output.Status.Success() &&
		strings.TrimSpace(string(output.Stdout)) == core.AntigravityVersion, nil
}

// imagePrograms is the image's own programs for harness, by the names the
// older daemon images provided on `PATH`: the ACP bridge, the native harness the
// launch runs, and the harness's command-line program.
func imagePrograms(harness core.HarnessKind) (string, string, string) {
	switch harness {
	case core.HarnessKindCodex:
		return "codex-acp", "codex-acp", "codex"
	case core.HarnessKindClaude:
		return "claude-agent-acp", "claude-agent-acp", "claude"
	case core.HarnessKindMuse:
		return "muse-acp", "muse", "muse"
	case core.HarnessKindMuseNative:
		return "muse", "muse", "muse"
	case core.HarnessKindKimi:
		return "kimi", "kimi", "kimi"
	case core.HarnessKindGrok:
		return "grok", "grok", "grok"
	case core.HarnessKindOpenCode:
		return "opencode", "opencode", "opencode"
	case core.HarnessKindAntigravity:
		return "agy", "agy", "agy"
	case core.HarnessKindDsh:
		return "dsh-acp", "dsh-acp", "dsh-acp"
	case core.HarnessKindMcode:
		return "mcode", "mcode", "mcode"
	case core.HarnessKindVibe:
		return "vibe-acp", "vibe-acp", "vibe-acp"
	case core.HarnessKindCopilot:
		return "copilot", "copilot", "copilot"
	}
	panic(fmt.Sprintf("unknown harness kind %v", harness))
}

func opencodeLaunch(path string) (string, []string) {
	return "sh", []string{"-c", `opencode="$1"; shift; ` + core.OpencodeACPScript(), "mj-opencode", path}
}

func locateInImage(ctx context.Context, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string, node *ManagedNodeRuntime) (Located, error) {
	bridgeName, entryName, cliName := imagePrograms(harness)
	missing := func(name string) error {
		return fmt.Errorf("the daemon's image does not provide %s for %s; this launch spec requires the harness bundled in the daemon image", name, harness.DisplayName())
	}
	search := maps2Clone(environment)
	names := []string{bridgeName, entryName, cliName}
	type lookup struct {
		paths []string
		found []bool
		err   error
	}
	result, err := core.SpawnBlockingIn(ctx, func() lookup {
		var found lookup
		for _, name := range names {
			path, ok, err := FindCommand(name, search)
			if err != nil {
				return lookup{err: err}
			}
			found.paths = append(found.paths, path)
			found.found = append(found.found, ok)
		}
		return found
	}).Join(ctx)
	if err != nil {
		return Located{}, fmt.Errorf("find the image's harness programs task failed: %w", err)
	}
	if result.err != nil {
		return Located{}, result.err
	}
	for index, name := range names {
		if !result.found[index] {
			return Located{}, missing(name)
		}
	}
	bridge, entrypoint, cli := result.paths[0], result.paths[1], result.paths[2]
	ownedNode := false
	if node == nil {
		needed := core.HarnessUsesNodeRuntime(harness)
		if !needed {
			for _, path := range result.paths {
				entrypoint, err := ReadNodeEntrypoint(path)
				if err != nil {
					return Located{}, err
				}
				needed = needed || entrypoint.Uses
			}
		}
		if needed {
			node, err = SelectNodeRuntimeFor(ctx, harness, environment, core.HarnessRuntimePolicyImage, NodeInterpreter, core.HarnessUsesNodeRuntime(harness))
			if err != nil {
				return Located{}, err
			}
			ownedNode = true
		}
	}
	defer func() {
		if ownedNode && node != nil {
			node.Release()
		}
	}()
	if npm, ok := core.NpmBridgeFor(harness); ok {
		compatible, err := compatibleBridge(ctx, harness, npm, bridge, environment, core.HarnessRuntimePolicyImage, node)
		if err != nil {
			return Located{}, err
		}
		if !compatible {
			return Located{}, fmt.Errorf("the daemon's image carries an incompatible bridge %s for %s; it needs %s %s",
				bridge, harness.DisplayName(), npm.Package, npm.Version)
		}
	}
	var command string
	var args []string
	switch harness {
	case core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindMuse, core.HarnessKindDsh:
		command, args = bridge, []string{}
	case core.HarnessKindOpenCode:
		command, args = opencodeLaunch(bridge)
	case core.HarnessKindAntigravity:
		matches, err := antigravityMatchesPin(ctx, bridge, environment)
		if err != nil {
			return Located{}, err
		}
		if !matches {
			return Located{}, fmt.Errorf("the daemon's image must provide agy %s for this launch spec", core.AntigravityVersion)
		}
		command = bridge
		if args, err = nativeACPArgs(harness, executionPolicy, environment); err != nil {
			return Located{}, err
		}
	case core.HarnessKindGrok:
		matches, err := grokMatchesPin(ctx, bridge, environment)
		if err != nil {
			return Located{}, err
		}
		if !matches {
			return Located{}, fmt.Errorf("the daemon's image must provide grok %s for this launch spec", core.GrokVersion)
		}
		command = bridge
		if args, err = nativeACPArgs(harness, executionPolicy, environment); err != nil {
			return Located{}, err
		}
	case core.HarnessKindKimi, core.HarnessKindMcode, core.HarnessKindMuseNative,
		core.HarnessKindCopilot, core.HarnessKindVibe:
		command = bridge
		if args, err = nativeACPArgs(harness, executionPolicy, environment); err != nil {
			return Located{}, err
		}
	}
	launchEnvironment := map[string]string{}
	if harness == core.HarnessKindDsh {
		if launchEnvironment, err = core.DshLaunchEnvironment(environment); err != nil {
			return Located{}, err
		}
	} else if harness == core.HarnessKindAntigravity {
		launchEnvironment["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	} else if harness == core.HarnessKindGrok {
		launchEnvironment = grokRuntimeEnvironment(bridge, environment)
	} else if harness == core.HarnessKindCopilot {
		launchEnvironment["COPILOT_AUTO_UPDATE"] = "false"
	}
	// The Muse adapter looks `muse` up on PATH when it starts, after the
	// project's tool shims have returned to the front, so name the image's
	// Muse here and the worker holds it to the selected Node if it needs one.
	// A MUSE_CLI the environment sets stays: custom images are told to set
	// it, as they set CODEX_PATH. The Codex and Claude bridges, left alone,
	// run the provider their own package ships (Codex under the bridge's
	// Node, Claude natively); pointing them at the image's CLI would only
	// swap in one whose version nothing checks.
	if harness == core.HarnessKindMuse {
		if named, ok := core.LookupEnvironment(environment, "MUSE_CLI"); !ok || named == "" {
			launchEnvironment["MUSE_CLI"] = entrypoint
		}
	}
	var selectedNode *ManagedNodeRuntime
	if ownedNode {
		selectedNode = node
		if key, path, ok := core.LookupEnvironmentKey(environment, "PATH"); ok {
			launchEnvironment[key] = path
		}
		ownedNode = false
	}
	return Located{
		Command:       command,
		Args:          args,
		Environment:   launchEnvironment,
		Entrypoint:    &entrypoint,
		CLIEntrypoint: &cli,
		Node:          selectedNode,
	}, nil
}

// shebangLimit is how much of a script's first line the kernel reads to find
// its interpreter (BINPRM_BUF_SIZE, 256 bytes since Linux 5.1).
const shebangLimit = 256

// NodeEntrypoint is what an entrypoint's shebang says about running it with
// Node.
type NodeEntrypoint struct {
	// Uses is whether the script asks `env` for node.
	Uses bool
	// Flags are the interpreter flags the shebang passes to node.
	Flags []string
}

// Argv is the arguments that run script with args through a selected node:
// the shebang's flags come first, as they do when the kernel starts the script.
func (e NodeEntrypoint) Argv(script string, args ...string) []string {
	argv := make([]string, 0, len(e.Flags)+1+len(args))
	argv = append(argv, e.Flags...)
	argv = append(argv, script)
	return append(argv, args...)
}

// ReadNodeEntrypoint reads path's shebang. A missing file does not use Node.
//
// It recognizes `#!/usr/bin/env node` and `#!/usr/bin/env -S node FLAGS...`,
// with LF or CRLF line ends. Flags are split on blanks, as env -S does without
// quoting. Any other shebang that names node through env, such as a quoted or
// escaped -S string, is not recognized and runs as it always has.
func ReadNodeEntrypoint(path string) (NodeEntrypoint, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NodeEntrypoint{}, nil
	}
	if err != nil {
		return NodeEntrypoint{}, fmt.Errorf("read runtime entrypoint %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	prefix, err := io.ReadAll(io.LimitReader(file, shebangLimit))
	if err != nil {
		return NodeEntrypoint{}, err
	}
	line, _, found := bytes.Cut(prefix, []byte("\n"))
	if !found {
		return NodeEntrypoint{}, nil
	}
	fields := strings.Fields(string(line))
	if len(fields) < 2 || fields[0] != "#!/usr/bin/env" {
		return NodeEntrypoint{}, nil
	}
	fields = fields[1:]
	splitting := fields[0] == "-S"
	if splitting {
		fields = fields[1:]
	}
	if len(fields) == 0 || fields[0] != "node" {
		if slices.Contains(fields, "node") {
			slog.Debug("entrypoint shebang names node in a form Mjolnir does not read; it runs with the PATH's node", "path", path)
		}
		return NodeEntrypoint{}, nil
	}
	if (!splitting && len(fields) != 1) || strings.ContainsAny(strings.Join(fields, ""), "\"'\\$") {
		slog.Debug("entrypoint shebang names node in a form Mjolnir does not read; it runs with the PATH's node", "path", path)
		return NodeEntrypoint{}, nil
	}
	return NodeEntrypoint{Uses: true, Flags: slices.Clone(fields[1:])}, nil
}

func compatibleBridge(ctx context.Context, harness core.HarnessKind, bridge core.NpmBridge, selected string, environment map[string]string, policy core.HarnessRuntimePolicy, node *ManagedNodeRuntime) (bool, error) {
	if harness != core.HarnessKindCodex && harness != core.HarnessKindClaude && harness != core.HarnessKindDsh {
		return true, nil
	}
	// The version probe needs no session or home files. Use a stable cwd so
	// a missing HOME cannot look like a missing executable or interpreter.
	cwd := "/"
	probe := exec.Command(selected, "--version")
	if node != nil {
		entrypoint, err := ReadNodeEntrypoint(selected)
		if err != nil {
			return false, err
		}
		if entrypoint.Uses {
			probe = exec.Command(node.Node, entrypoint.Argv(selected, "--version")...)
		}
	}
	probe.Dir = cwd
	probe.Env = harnessEnvironmentList(environment)
	output, err := captureInstallCommand(ctx, probe, 64*1024, harnessCommandTimeout)
	if err != nil {
		err = fmt.Errorf("check installed %s bridge version at %s in working directory %s: %w",
			harness.DisplayName(), selected, cwd, err)
		if policy == core.HarnessRuntimePolicyAmbient && core.IsProgramNotFound(err) {
			slog.Info("target bridge could not start", "error", err.Error())
			return false, nil
		}
		return false, err
	}
	if harness == core.HarnessKindDsh {
		return output.Status != nil && output.Status.Success() &&
			core.DshACPVersionSupported(strings.ToValidUTF8(string(output.Stdout), "�")), nil
	}
	expected := bridge.Package + " " + bridge.Version
	if harness == core.HarnessKindClaude {
		expected = bridge.Version
	}
	return output.Status != nil && output.Status.Success() &&
		strings.TrimRight(strings.ToValidUTF8(string(output.Stdout), "�"), "\n") == expected, nil
}

// isNotFound reports whether err carries an operating-system "not found"
// error (Rust's io::ErrorKind::NotFound).
func isNotFound(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// targetNativeHarnessIsAvailable reports whether the target carries the
// native harness its built-in launch script looks for.
// Vibe always uses the managed pin on bare targets.
func targetNativeHarnessIsAvailable(harness core.HarnessKind, environment map[string]string) (bool, error) {
	home, hasHome := core.LookupEnvironment(environment, "HOME")
	home = core.LocalDirectory(home)
	var command string
	switch harness {
	case core.HarnessKindKimi:
		command = "kimi"
	case core.HarnessKindGrok:
		// One owner of Grok's lookup order.
		_, found, err := findGrokProgram(environment)
		return found, err
	case core.HarnessKindOpenCode:
		command = "opencode"
	case core.HarnessKindMuseNative:
		command = "muse"
	case core.HarnessKindCopilot:
		command = "copilot"
	default:
		return false, nil
	}
	if _, ok := core.LookupEnvironment(environment, "PATH"); !ok {
		return false, nil
	}
	if _, found, err := FindCommand(command, environment); err != nil {
		return false, err
	} else if found {
		return true, nil
	}
	homeSuffix := ""
	switch harness {
	case core.HarnessKindKimi:
		homeSuffix = ".kimi-code/bin/kimi"
	case core.HarnessKindOpenCode:
		homeSuffix = ".opencode/bin/opencode"
	case core.HarnessKindMuseNative:
		homeSuffix = ".local/bin/muse"
	case core.HarnessKindCopilot:
		// GitHub's install script puts `copilot` here.
		homeSuffix = ".local/bin/copilot"
	default:
	}
	if hasHome && homeSuffix != "" && EntrypointIsExecutable(filepath.Join(home, homeSuffix)) {
		return true, nil
	}
	return false, nil
}

// FindCommand is the executable command names on the environment's `PATH`,
// canonicalized.
func FindCommand(command string, environment map[string]string) (string, bool, error) {
	selected, ok, err := FindCommandPath(command, environment)
	if err != nil || !ok {
		return "", false, err
	}
	absolute, err := core.AbsolutePath(selected)
	if err != nil {
		return "", false, fmt.Errorf("make runtime command %s absolute: %w", selected, err)
	}
	resolved, err := core.Canonicalize(absolute)
	if err != nil {
		return "", false, fmt.Errorf("resolve selected runtime command %s: %w", absolute, err)
	}
	return resolved, true, nil
}

// FindCommandPath is FindCommand without resolving symbolic links.
func FindCommandPath(command string, environment map[string]string) (string, bool, error) {
	selected := command
	if !filepath.IsAbs(command) {
		if harnessPathComponents(command) != 1 {
			return "", false, errors.New("relative runtime command is ambiguous")
		}
		path, ok := core.LookupEnvironment(environment, "PATH")
		if !ok {
			return "", false, errors.New("runtime PATH is unavailable")
		}
		if runtime.GOOS == "windows" {
			selected, found := FindExecutableOnPath(command, path, true)
			return selected, found, nil
		}
		selected = ""
		for _, directory := range filepath.SplitList(path) {
			if candidate := filepath.Join(directory, command); EntrypointIsExecutable(candidate) {
				selected = candidate
				break
			}
		}
		if selected == "" {
			return "", false, nil
		}
	}
	if !EntrypointIsExecutable(selected) {
		return "", false, nil
	}
	return selected, true, nil
}

// harnessPathComponents counts a relative path's components as Rust's
// Path::components does: empty and `.` segments after the first vanish.
func harnessPathComponents(path string) int {
	count := 0
	for index, part := range strings.FieldsFunc(path, func(r rune) bool { return os.IsPathSeparator(uint8(r)) }) {
		if part == "." && index > 0 {
			continue
		}
		count++
	}
	return count
}

// resolveAt is Rust's test-only blocking resolve_at.
func resolveAt(root string, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string) (*ManagedHarness, error) {
	return resolveAtAsync(context.Background(), root, harness, executionPolicy, environment)
}

// resolveWithEnvironment installs or reuses the exact managed harness for
// kind from a fully resolved environment. It does not start the account's
// login shell; the caller already merged the login environment into
// environment.
func resolveWithEnvironment(ctx context.Context, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string) (*ManagedHarness, error) {
	return resolveWithEnvironmentUsingNode(ctx, harness, executionPolicy, environment, nil)
}

func resolveWithEnvironmentUsingNode(ctx context.Context, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string, borrowed *ManagedNodeRuntime) (*ManagedHarness, error) {
	root, cacheErr := core.ManagedHarnessCacheRoot(environment)
	if cacheErr == nil {
		return resolveAtAsyncUsingNode(ctx, root, harness, executionPolicy, environment, borrowed)
	}
	// Without a cache, a baked install is the only managed one.
	environment = maps2Clone(environment)
	managedNode := borrowed
	if managedNode == nil && core.HarnessUsesNodeRuntime(harness) {
		var err error
		if managedNode, err = EnsureNodeRuntimeFor(ctx, harness, environment); err != nil {
			return nil, err
		}
	}
	baked, err := tryBakedHarness(harness, executionPolicy, environment, &managedNode)
	if managedNode != nil && borrowed == nil {
		managedNode.Release()
	}
	if baked != nil && borrowed != nil {
		baked.managedNode = nil
	}
	if err != nil {
		return nil, err
	}
	if baked == nil {
		return nil, cacheErr
	}
	return baked, nil
}

func resolveAtAsync(ctx context.Context, root string, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string) (*ManagedHarness, error) {
	return resolveAtAsyncUsingNode(ctx, root, harness, executionPolicy, environment, nil)
}

func resolveAtAsyncUsingNode(ctx context.Context, root string, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string, borrowed *ManagedNodeRuntime) (*ManagedHarness, error) {
	environment = maps2Clone(environment)
	managedNode := borrowed
	if managedNode == nil && core.HarnessUsesNodeRuntime(harness) {
		var err error
		if managedNode, err = EnsureNodeRuntimeFor(ctx, harness, environment); err != nil {
			return nil, err
		}
	}
	keepNode := false
	defer func() {
		if !keepNode && managedNode != nil && borrowed == nil {
			managedNode.Release()
		}
	}()
	selected := core.Pin(harness)
	install := core.ManagedHarnessInstallDir(root, harness)
	cachedComplete, err := completePublishedInstall(install, harness, selected)
	if err != nil {
		return nil, err
	}
	if !cachedComplete {
		baked, err := tryBakedHarness(harness, executionPolicy, environment, &managedNode)
		if err != nil {
			return nil, err
		}
		if baked != nil {
			if borrowed != nil {
				baked.managedNode = nil
			}
			return baked, nil
		}
	}
	harnessRoot := filepath.Join(root, harness.ID())
	if err := os.MkdirAll(harnessRoot, 0o777); err != nil {
		return nil, fmt.Errorf("create managed %s cache: %w", harness.DisplayName(), err)
	}
	installLockFileHandle, err := openLock(filepath.Join(harnessRoot, installLockFile))
	if err != nil {
		return nil, err
	}
	installLock, err := lockFile(ctx, installLockFileHandle, false, "managed harness installer")
	if err != nil {
		return nil, err
	}
	defer installLock.Drop()
	if err := removeAbandonedStaging(harnessRoot); err != nil {
		return nil, err
	}

	complete, err := completePublishedInstall(install, harness, selected)
	if err != nil {
		return nil, err
	}
	if complete {
		if runtime.GOOS == "windows" {
			slog.Info("managed harness cache hit", "target", "mj_harness_install", "harness", harness.ID(), "path", install)
		}
	} else {
		baked, err := tryBakedHarness(harness, executionPolicy, environment, &managedNode)
		if err != nil {
			return nil, err
		}
		if baked != nil {
			if borrowed != nil {
				baked.managedNode = nil
			}
			installLock.Drop()
			return baked, nil
		}
		if _, err := os.Lstat(install); err == nil {
			oldLease, err := repairLocked(install, harnessRoot, "managed harness", func() error {
				return fmt.Errorf("managed harness repair deferred: %s is still in use", install)
			}, "lock invalid managed harness for repair")
			if err != nil {
				return nil, err
			}
			if oldLease != nil {
				defer oldLease.Drop()
			}
		}
		if err := installInto(ctx, harnessRoot, install, harness, selected, environment, managedNode); err != nil {
			return nil, err
		}
	}
	if err := gcHarnessRoot(harnessRoot, selected.InstallID); err != nil {
		return nil, err
	}

	leasePath := filepath.Join(install, core.LeaseFile)
	leaseFile, err := openPublishedLease(leasePath)
	if err != nil {
		return nil, err
	}
	lease, err := lockFile(ctx, leaseFile, true, "managed harness lease")
	if err != nil {
		return nil, err
	}
	installLock.Drop()

	cacheRoot := root
	managed, err := buildManagedHarness(install, harness, executionPolicy, environment, managedNode, &leasePath, &cacheRoot, lease)
	if err != nil {
		return nil, err
	}
	keepNode = true
	if borrowed != nil {
		managed.managedNode = nil
	}
	return managed, nil
}

// tryBakedHarness is the launch of the image's complete baked install of
// harness, nil when there is none. On success it takes managedNode.
func tryBakedHarness(harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string, managedNode **ManagedNodeRuntime) (*ManagedHarness, error) {
	root, ok := bakedHarnessStoreRoot(environment)
	if !ok {
		return nil, nil
	}
	baked := core.BakedHarnessInstallDir(root, harness)
	complete, err := completeInstall(baked, harness, core.Pin(harness))
	if err != nil || !complete {
		return nil, err
	}
	managed, err := buildManagedHarness(baked, harness, executionPolicy, environment, *managedNode, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	*managedNode = nil
	return managed, nil
}

// windowsRunsNpmBridge reports whether a managed Windows launch runs this
// harness's npm package with the managed Node.js. Npm's own `.bin` entry is a
// shell shim there, which Windows cannot start directly.
func windowsRunsNpmBridge(harness core.HarnessKind) bool {
	switch harness {
	case core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindMcode, core.HarnessKindMuse, core.HarnessKindDsh:
		return true
	default:
		return false
	}
}

// windowsRunsProvider reports whether a managed Windows launch starts this
// harness's own executable (windowsManagedProvider) as the ACP server. Every
// harness is either this or an npm bridge.
func windowsRunsProvider(harness core.HarnessKind) bool {
	return !windowsRunsNpmBridge(harness)
}

// windowsBridgeScript resolves the exact npm package bin, not npm's cmd shim.
func windowsBridgeScript(install string, harness core.HarnessKind) (string, error) {
	var pkg, bin string
	switch harness {
	case core.HarnessKindCodex:
		pkg, bin = "@brokkai/codex-acp", "codex-acp"
	case core.HarnessKindClaude:
		pkg, bin = "@agentclientprotocol/claude-agent-acp", "claude-agent-acp"
	case core.HarnessKindMcode:
		pkg, bin = "@minimax-ai/code", "mcode"
	case core.HarnessKindMuse:
		pkg, bin = "@brokkai/muse-acp", "muse-acp"
	case core.HarnessKindDsh:
		pkg, bin = "@brokkai/dsh-acp", "dsh-acp"
	default:
		return "", fmt.Errorf("%s has no npm bridge", harness.DisplayName())
	}
	root := filepath.Join(install, "node_modules", filepath.FromSlash(pkg))
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return "", err
	}
	var manifest struct {
		Bin json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", err
	}
	var script string
	if json.Unmarshal(manifest.Bin, &script) != nil {
		var bins map[string]string
		if err := json.Unmarshal(manifest.Bin, &bins); err != nil {
			return "", err
		}
		script = bins[bin]
	}
	if !filepath.IsLocal(filepath.FromSlash(script)) {
		return "", fmt.Errorf("invalid npm bin for %s: %q", pkg, script)
	}
	return filepath.Join(root, filepath.FromSlash(script)), nil
}

func windowsManagedProvider(install string, harness core.HarnessKind) string {
	switch harness {
	case core.HarnessKindClaude:
		return filepath.Join(install, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	case core.HarnessKindCodex:
		return filepath.Join(install, "node_modules", "@openai", "codex-win32-x64", "vendor", "x86_64-pc-windows-msvc", "bin", "codex.exe")
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return filepath.Join(install, "bin", "muse.exe")
	case core.HarnessKindKimi:
		return filepath.Join(install, "bin", "kimi.exe")
	case core.HarnessKindGrok:
		return filepath.Join(install, "bin", "grok.exe")
	case core.HarnessKindVibe:
		return filepath.Join(install, "vibe-acp.exe")
	case core.HarnessKindCopilot:
		return filepath.Join(install, "bin", "copilot.exe")
	case core.HarnessKindOpenCode:
		return filepath.Join(install, "opencode.exe")
	case core.HarnessKindAntigravity:
		return filepath.Join(install, "bin", "agy.exe")
	default:
		return ""
	}
}

// buildManagedHarness is the launch of the installation at install; lease,
// leasePath and cacheRoot are nil for a baked installation. On failure it
// releases lease but not managedNode, which the caller owns.
func buildManagedHarness(install string, harness core.HarnessKind, executionPolicy core.ExecutionPolicy, environment map[string]string, managedNode *ManagedNodeRuntime, leasePath, cacheRoot *string, lease *core.FileLock) (*ManagedHarness, error) {
	selected := core.Pin(harness)
	dropLease := func() {
		if lease != nil {
			lease.Drop()
		}
	}
	launchEnvironment := map[string]string{}
	if harness == core.HarnessKindDsh {
		dshEnvironment, err := core.DshLaunchEnvironment(environment)
		if err != nil {
			dropLease()
			return nil, err
		}
		maps.Copy(launchEnvironment, dshEnvironment)
	}
	if managedNode != nil {
		key, path, ok := core.LookupEnvironmentKey(environment, "PATH")
		if !ok {
			dropLease()
			return nil, errors.New("managed Node runtime did not produce PATH")
		}
		launchEnvironment[key] = path
	}
	// The managed Muse install provides only the native server; the adapter
	// itself comes from its pinned npm package.
	if harness == core.HarnessKindMuse {
		launchEnvironment["MUSE_CLI"] = filepath.Join(install, selected.Entrypoint)
	}
	cliEntrypoint := filepath.Join(install, selected.CLIEntrypoint)
	if runtime.GOOS == "windows" {
		if provider := windowsManagedProvider(install, harness); provider != "" {
			cliEntrypoint = provider
			if harness == core.HarnessKindMuse {
				launchEnvironment["MUSE_CLI"] = provider
			}
		}
	}
	// Point each bridge at the separately pinned CLI.
	switch harness {
	case core.HarnessKindCodex:
		launchEnvironment["CODEX_PATH"] = cliEntrypoint
	case core.HarnessKindClaude:
		launchEnvironment["CLAUDE_CODE_EXECUTABLE"] = cliEntrypoint
	default:
	}
	// The pinned installation is not the release channel, so its downloader
	// must never fetch a replacement under a running session.
	if harness == core.HarnessKindOpenCode {
		launchEnvironment["OPENCODE_DISABLE_AUTOUPDATE"] = "1"
	}
	if harness == core.HarnessKindAntigravity {
		launchEnvironment["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	}
	if harness == core.HarnessKindGrok {
		launchEnvironment["GROK_AGENT_HOST_RUNTIME_DIR"] = filepath.Join(install, "runtime")
		launchEnvironment["GROK_DISABLE_AUTOUPDATER"] = "1"
	}
	if harness == core.HarnessKindCopilot {
		launchEnvironment["COPILOT_AUTO_UPDATE"] = "false"
	}
	// Muse launches its adapter the way the other npm bridges do: the target's
	// own `muse-acp` when present, otherwise npx fetches the pinned package.
	var command string
	var args []string
	switch {
	case runtime.GOOS == "windows" && windowsRunsNpmBridge(harness):
		script, err := windowsBridgeScript(install, harness)
		if err != nil {
			dropLease()
			return nil, err
		}
		if managedNode == nil {
			dropLease()
			return nil, errors.New("managed Node runtime is missing")
		}
		node := managedNode.Node
		slog.Info("selected managed Windows bridge", "target", "mj_harness_install", "node", node, "script", script)
		bridgeArgs, err := nativeACPArgs(harness, executionPolicy, environment)
		if err != nil {
			dropLease()
			return nil, err
		}
		entrypoint, err := ReadNodeEntrypoint(script)
		if err != nil {
			dropLease()
			return nil, err
		}
		command, args = node, entrypoint.Argv(script, bridgeArgs...)
	case runtime.GOOS == "windows" && windowsRunsProvider(harness):
		command = cliEntrypoint
		var err error
		if args, err = nativeACPArgs(harness, executionPolicy, environment); err != nil {
			dropLease()
			return nil, err
		}
	case harness == core.HarnessKindMuse && EntrypointIsExecutable(filepath.Join(install, "node_modules/.bin/muse-acp")):
		command, args = filepath.Join(install, "node_modules/.bin/muse-acp"), []string{}
	case harness == core.HarnessKindMuse:
		bridge, ok := core.NpmBridgeFor(harness)
		if !ok {
			panic("Muse installs its adapter from npm")
		}
		command, args = "sh", []string{"-c", bridge.BootstrapScriptWithArgs(), "mj-muse"}
	case harness == core.HarnessKindOpenCode:
		command, args = opencodeLaunch(filepath.Join(install, selected.Entrypoint))
	default:
		command = filepath.Join(install, selected.Entrypoint)
		var err error
		if args, err = nativeACPArgs(harness, executionPolicy, environment); err != nil {
			dropLease()
			return nil, err
		}
	}
	entrypoint := filepath.Join(install, selected.Entrypoint)
	if runtime.GOOS == "windows" && windowsRunsProvider(harness) {
		entrypoint = cliEntrypoint
	}
	return &ManagedHarness{
		Command:       command,
		Args:          args,
		Environment:   launchEnvironment,
		Entrypoint:    entrypoint,
		CLIEntrypoint: cliEntrypoint,
		LeasePath:     leasePath,
		CacheRoot:     cacheRoot,
		lease:         lease,
		managedNode:   managedNode,
		installRoot:   resolvedInstallRoot(install),
	}, nil
}

// repairLocked takes the exclusive lease of the unusable installation at
// install and sets it aside; busy explains a lease another process holds.
func repairLocked(install, parent, what string, busy func() error, lockFailure string) (*core.FileLock, error) {
	leaseFile, err := openPublishedLease(filepath.Join(install, core.LeaseFile))
	if runtime.GOOS == "windows" && errors.Is(err, fs.ErrNotExist) {
		if err := core.RemoveDirAllChecked(install); err != nil {
			return nil, fmt.Errorf("remove unpublished %s %s: %w", what, install, err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	locked, err := harnessTryLock(leaseFile, false)
	if err != nil {
		leaseFile.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("%s: %w", lockFailure, err)
	}
	if !locked {
		leaseFile.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, busy()
	}
	lease := core.NewFileLock(leaseFile)
	if runtime.GOOS == "windows" {
		if err := lease.Release(); err != nil {
			return nil, fmt.Errorf("release invalid %s lease: %w", what, err)
		}
	}
	if err := setAsideIncomplete(parent, install, what); err != nil {
		lease.Drop()
		return nil, err
	}
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	return lease, nil
}

func lockFile(ctx context.Context, file *os.File, shared bool, purpose string) (*core.FileLock, error) {
	started := time.Now()
	cancellation := core.PreparationCancellation(ctx)
	for {
		if cancellation.Err() != nil {
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return nil, core.PreparationCancelled{}
		}
		locked, err := harnessTryLock(file, shared)
		if err != nil {
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return nil, fmt.Errorf("lock %s: %w", purpose, err)
		}
		if locked {
			return core.NewFileLock(file), nil
		}
		if time.Since(started) >= installLockTimeout {
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return nil, fmt.Errorf("timed out after %d seconds waiting to lock %s", int(installLockTimeout.Seconds()), purpose)
		}
		select {
		case <-time.After(lockFilePollInterval):
		case <-cancellation.Done():
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return nil, core.PreparationCancelled{}
		}
	}
}

// removeAbandonedStaging deletes the staging and set-aside directories
// earlier installers and repairs left in harnessRoot. The caller holds the
// install lock, so no installer is still writing into them, except the last
// command of one that just crashed, which its guard is stopping
// (captureInstallCommand). A directory that
// will not go is reported and retried by the next resolution; it must not
// block a launch, because nothing but this sweep ever looks at it.
func removeAbandonedStaging(harnessRoot string) error {
	// Collect before deleting: unlinking during a streaming readdir shifts
	// offsets on fuse-overlayfs and can skip later abandoned installs
	// (os.ReadDir reads the whole directory before returning).
	entries, err := os.ReadDir(harnessRoot)
	if err != nil {
		return fmt.Errorf("scan managed harness staging in %s: %w", harnessRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) || !strings.HasPrefix(name, ".install-") || !entry.IsDir() {
			continue
		}
		path := filepath.Join(harnessRoot, name)
		outcome, err := core.RemoveDirAll(path)
		warnLeftoverTree(path, "abandoned harness staging", outcome, err)
	}
	return nil
}

// warnLeftoverTree reports a best-effort tree removal without failing the
// caller. These caches and staging trees are collected again by the next
// install or sweep, so a tree that still has entries is left for that pass.
func warnLeftoverTree(path, what string, outcome core.RemoveOutcome, err error) {
	switch {
	case err != nil:
		slog.Warn("could not remove item", "item", what, "path", path, "error", err)
	case outcome.IsLeftovers():
		slog.Warn("could not empty item; the next sweep will retry", "item", what, "path", outcome.LeftoversPath)
	}
}

// setAsideIncomplete takes an unusable installation out of the way so a fresh
// one can be published at install. The caller holds the install lock and the
// installation's exclusive lease, except on Windows where that lease is
// released under the install lock before unlinking. The directory is renamed
// on POSIX to a unique sibling that
// removeAbandonedStaging owns, then deleted; rename is atomic, so nothing else
// that still names install (an older release's collector, for one) can reach
// the tree being deleted. A directory that cannot be deleted now is left for
// the next sweep.
var removeManagedLease = os.Remove

func setAsideIncomplete(parent, install, what string) error {
	if runtime.GOOS == "windows" {
		// Remove the published lease name first. A failed cleanup cannot leave
		// a partially deleted installation available to a new supervisor.
		if err := removeManagedLease(filepath.Join(install, core.LeaseFile)); err != nil {
			return fmt.Errorf("unpublish incomplete %s lease: %w", what, err)
		}
		if err := core.RemoveDirAllChecked(install); err != nil {
			return fmt.Errorf("remove incomplete %s %s: %w", what, install, err)
		}
		return nil
	}
	aside, err := os.MkdirTemp(parent, ".install-abandoned-")
	if err != nil {
		return fmt.Errorf("create set-aside directory in %s: %w", parent, err)
	}
	if err := harnessRename(install, aside); err != nil {
		return fmt.Errorf("set aside incomplete %s %s as %s: %w", what, install, aside, err)
	}
	outcome, err := core.RemoveDirAll(aside)
	warnLeftoverTree(aside, "incomplete "+what, outcome, err)
	return nil
}

func installInto(ctx context.Context, harnessRoot, finalPath string, harness core.HarnessKind, selected core.HarnessPin, environment map[string]string, managedNode *ManagedNodeRuntime) error {
	staging, err := os.MkdirTemp(harnessRoot, ".install-")
	if err != nil {
		return fmt.Errorf("create staging directory in %s: %w", harnessRoot, err)
	}
	kept := false
	defer func() {
		if !kept {
			core.RemoveAllLeftover(staging, core.LeftoverScratch)
		}
	}()
	switch harness {
	case core.HarnessKindCodex:
		err = installNpm(ctx, staging, codexPackageJSON, codexPackageLock, harness, environment, managedNode)
	case core.HarnessKindClaude:
		err = installNpm(ctx, staging, claudePackageJSON, claudePackageLock, harness, environment, managedNode)
	case core.HarnessKindKimi:
		err = installKimi(ctx, staging, environment)
	case core.HarnessKindGrok:
		err = installGrok(ctx, staging, environment)
	case core.HarnessKindVibe:
		err = installVibe(ctx, staging, environment)
	case core.HarnessKindCopilot:
		err = installCopilot(ctx, staging, environment)
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		err = installMuseBinary(ctx, staging, environment)
		if err == nil && runtime.GOOS == "windows" && harness == core.HarnessKindMuse {
			err = installNpm(ctx, staging, musePackageJSON, musePackageLock, harness, environment, managedNode)
		}
	case core.HarnessKindOpenCode:
		err = installOpencode(ctx, staging, environment)
	case core.HarnessKindAntigravity:
		err = installAntigravity(ctx, staging, environment)
	case core.HarnessKindMcode:
		err = installNpm(ctx, staging, mcodePackageJSON, mcodePackageLock, harness, environment, managedNode)
	case core.HarnessKindDsh:
		err = installNpm(ctx, staging, dshPackageJSON, dshPackageLock, harness, environment, managedNode)
	}
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := relativizeInternalLinks(staging, staging); err != nil {
			return err
		}
	}
	if err := validateEntrypoint(staging, selected, harness); err != nil {
		return fmt.Errorf("install managed %s package: %w", harness.DisplayName(), err)
	}
	if harness == core.HarnessKindCodex || harness == core.HarnessKindClaude || harness == core.HarnessKindDsh {
		cli := filepath.Join(staging, selected.CLIEntrypoint)
		if runtime.GOOS == "windows" {
			// DSH's command-line program is the bridge itself.
			if cli = windowsManagedProvider(staging, harness); cli == "" {
				if cli, err = windowsBridgeScript(staging, harness); err != nil {
					return err
				}
			}
		}
		probe, err := nodeEntrypointCommand(cli, []string{"--version"}, environment, managedNode)
		if err != nil {
			return err
		}
		probe.Dir = staging
		probe.Env = harnessEnvironmentList(environment)
		if err := runBoundedCommandChecked(ctx, probe,
			fmt.Sprintf("verify pinned %s CLI %s after npm package installation", harness.DisplayName(), cli),
			harnessCommandTimeout); err != nil {
			return err
		}
	}
	if harness == core.HarnessKindAntigravity && runtime.GOOS == "linux" {
		// Run it, so a target without a suitable glibc fails here with the
		// requirement and not when a session starts.
		probeEnvironment := maps2Clone(environment)
		probeEnvironment["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
		probe := harnessCommand(filepath.Join(staging, selected.CLIEntrypoint), []string{"--version"}, probeEnvironment)
		probe.Dir = staging
		if err := runBoundedCommandChecked(ctx, probe,
			fmt.Sprintf("verify that Antigravity %s runs on this target (it %s)", selected.DisplayVersion, antigravityLinuxRequirement),
			harnessCommandTimeout); err != nil {
			return err
		}
	}
	leaseFile, err := openLock(filepath.Join(staging, core.LeaseFile))
	if err != nil {
		return err
	}
	leaseFile.Close() //nolint:errcheck // lease file: only created here; nothing is written
	manifest := core.ManagedHarnessManifestForInstall(harness, selected.InstallID)
	body, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	// The receipt goes in before the rename: a published directory is always
	// complete, so nothing can observe or collect a half-installed tree.
	if err := core.AtomicWriteOrdinaryExisting(filepath.Join(staging, core.ManifestFile), body); err != nil {
		return err
	}
	kept = true
	renameErr := publishRename(ctx, staging, finalPath)
	if renameErr == nil {
		if err := validateEntrypoint(finalPath, selected, harness); err != nil {
			return fmt.Errorf("validate relocated managed harness: %w", err)
		}
		return nil
	}
	if core.IsPreparationCancelled(renameErr) || ctx.Err() != nil {
		// The staging tree is left to removeAbandonedStaging.
		return renameErr
	}
	if _, err := os.Lstat(finalPath); err == nil {
		outcome, err := core.RemoveDirAll(staging)
		warnLeftoverTree(staging, "losing harness staging", outcome, err)
		complete, err := completePublishedInstall(finalPath, harness, selected)
		if err != nil {
			return err
		}
		if complete {
			return nil
		}
	}
	return fmt.Errorf("publish managed harness %s: %w", finalPath, renameErr)
}

// publishRename moves a complete staging tree to its published name. On
// Windows it waits while another process has a file of the tree open, as a
// scanner does just after the files are written (renameWhenReleased). A
// refusal names the OS error code, the destination's state and, on Windows,
// the processes that hold a file of either tree open, because Windows' error
// alone does not say whose handle stopped it. Cancellation comes back as it
// is.
func publishRename(ctx context.Context, source, destination string) error {
	holders, renameErr := renameWhenReleased(ctx, source, destination)
	if renameErr == nil || core.IsPreparationCancelled(renameErr) || ctx.Err() != nil {
		return renameErr
	}
	details := []string{}
	var errno syscall.Errno
	if errors.As(renameErr, &errno) {
		details = append(details, fmt.Sprintf("OS error code %d", uintptr(errno)))
	}
	switch _, err := os.Lstat(destination); {
	case err == nil:
		details = append(details, "the destination exists")
	case errors.Is(err, fs.ErrNotExist):
		details = append(details, "the destination does not exist")
	default:
		details = append(details, fmt.Sprintf("the destination cannot be read: %v", err))
	}
	if holders != "" {
		details = append(details, holders)
	}
	return fmt.Errorf("%w (%s)", renameErr, strings.Join(details, "; "))
}

// relativizeInternalLinks makes installer-generated absolute links inside
// staging survive its rename. Do not follow directory links or rewrite links
// to external tools.
func relativizeInternalLinks(root, directory string) error {
	// Replacing links while the parent readdir is streaming can shift
	// offsets on fuse-overlayfs; snapshot this level first (os.ReadDir reads
	// it whole).
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		switch {
		case entry.IsDir():
			if err := relativizeInternalLinks(root, path); err != nil {
				return err
			}
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(target) {
				continue
			}
			inside, ok := harnessStripPrefix(target, root)
			if !ok {
				continue
			}
			parent, ok := harnessStripPrefix(directory, root)
			if !ok {
				return fmt.Errorf("%s is not inside %s", directory, root)
			}
			var relative []string
			for range harnessComponents(parent) {
				relative = append(relative, "..")
			}
			relative = append(relative, harnessComponents(inside)...)
			if err := os.Remove(path); err != nil {
				return err
			}
			if err := os.Symlink(filepath.Join(relative...), path); err != nil {
				return fmt.Errorf("relocate managed harness link %s: %w", path, err)
			}
		}
	}
	return nil
}

// harnessComponents splits a path into its normal components, as Rust's
// Path::components does for a path without a root.
func harnessComponents(path string) []string {
	var parts []string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return os.IsPathSeparator(uint8(r)) }) {
		if part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

// harnessStripPrefix is Rust's Path::strip_prefix: whole components only.
func harnessStripPrefix(path, prefix string) (string, bool) {
	pathParts := harnessComponents(path)
	prefixParts := harnessComponents(prefix)
	if filepath.IsAbs(path) != filepath.IsAbs(prefix) || len(prefixParts) > len(pathParts) {
		return "", false
	}
	if !slices.Equal(pathParts[:len(prefixParts)], prefixParts) {
		return "", false
	}
	return filepath.Join(pathParts[len(prefixParts):]...), true
}

func installNpm(ctx context.Context, staging string, packageJSON, packageLock []byte, harness core.HarnessKind, environment map[string]string, managedNode *ManagedNodeRuntime) error {
	if managedNode == nil {
		return errors.New("a selected Node.js toolchain is required to install an npm harness")
	}
	if err := os.WriteFile(filepath.Join(staging, "package.json"), packageJSON, 0o666); err != nil {
		return fmt.Errorf("write managed harness package.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(staging, "package-lock.json"), packageLock, 0o666); err != nil {
		return fmt.Errorf("write managed harness package-lock.json: %w", err)
	}
	parent := filepath.Dir(staging)
	if parent == staging {
		parent = staging
	}
	npmCache, err := os.MkdirTemp(parent, ".install-npm-cache-")
	if err != nil {
		return err
	}
	defer core.RemoveAllLeftover(npmCache, core.LeftoverScratch)
	npmEnvironment := maps2Clone(environment)
	npmEnvironment["npm_config_cache"] = npmCache
	command, err := npmCommand([]string{"ci", "--omit=dev", "--no-audit", "--no-fund", "--cache", npmCache}, npmEnvironment, managedNode)
	if err != nil {
		return err
	}
	command.Dir = staging
	if err := runBoundedCommandChecked(ctx, command, "install exact managed npm harness", managedInstallTimeout); err != nil {
		return err
	}
	return verifyInstallScriptsRan(ctx, staging, harness, npmEnvironment, managedNode)
}

// verifyInstallScriptsRan: npm 12 and later refuse dependency install scripts
// unless the package is listed in the root `allowScripts` field. A refused
// script is only a warning, so report it before probing the CLI, which may
// still be the package's "not installed" stub.
func verifyInstallScriptsRan(ctx context.Context, staging string, harness core.HarnessKind, environment map[string]string, node *ManagedNodeRuntime) error {
	command, err := npmCommand([]string{"install-scripts", "ls", "--json"}, environment, node)
	if err != nil {
		return err
	}
	command.Dir = staging
	output, err := captureInstallCommand(ctx, command, 1024*1024, harnessCommandTimeout)
	if err != nil {
		return fmt.Errorf("read managed harness install-script status: %w", err)
	}
	stdout := strings.ToValidUTF8(string(output.Stdout), "�")
	stderr := strings.ToValidUTF8(string(output.Stderr), "�")
	if output.Status == nil || !output.Status.Success() {
		// npm versions that do not gate install scripts have no such command.
		if strings.Contains(stderr, "Unknown command") || strings.Contains(stdout, "Unknown command") {
			return nil
		}
		return fmt.Errorf("read managed harness install-script status failed: %s", outputSummary(&output))
	}
	pending, err := pendingInstallScripts(stdout)
	if err != nil {
		return fmt.Errorf("read managed harness install-script status: %w", err)
	}
	if len(pending) == 0 {
		return nil
	}
	return fmt.Errorf("managed %s npm package installation skipped install scripts for %s because the bundled allowScripts policy did not approve them",
		harness.DisplayName(), strings.Join(pending, ", "))
}

// pendingInstallScripts collects the `pkg@version` keys npm reports as
// waiting for approval.
func pendingInstallScripts(stdout string) ([]string, error) {
	var status any
	if err := json.Unmarshal([]byte(stdout), &status); err != nil {
		return nil, err
	}
	var groups []any
	switch status := status.(type) {
	case map[string]any:
		groups, _ = status["allowScripts"].([]any)
	case []any:
		groups = status
	default:
		return nil, errors.New("unexpected install-script status")
	}
	pending := []string{}
	for _, group := range groups {
		object, _ := group.(map[string]any)
		changes, ok := object["changes"].([]any)
		if !ok {
			continue
		}
		for _, change := range changes {
			fields, _ := change.(map[string]any)
			if kind, _ := fields["change"].(string); kind != "pending" {
				continue
			}
			if key, ok := fields["key"].(string); ok {
				pending = append(pending, key)
			}
		}
	}
	return pending, nil
}

// antigravityLinuxRequirement completes "it ..." in the errors that report an
// Antigravity runtime the target cannot run. The version is the newest GLIBC
// symbol the pinned Linux builds import.
const antigravityLinuxRequirement = "needs glibc 2.26 or later, so use a system such as Debian, Ubuntu or Fedora instead of Alpine"

// installAntigravity: the Linux artifacts are the glibc builds from Google's
// GitHub release and do not run on musl targets; Google withdrew its static
// musl builds (#2215).
func installAntigravity(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("antigravity")
	if err != nil {
		return err
	}
	return installAntigravityFromMetadata(ctx, staging, environment, metadata)
}

// harnessPlatformKey is Rust's `{OS}-{ARCH}` with std::env::consts names.
func harnessPlatformKey() string {
	return harnessOSName() + "-" + harnessArchName()
}

// harnessArchName is Rust's std::env::consts::ARCH.
func harnessArchName() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	}
	return runtime.GOARCH
}

// harnessMetadataPlatform reads metadata["platforms"][key] for the running
// platform; ok is false when the metadata has none.
func harnessMetadataPlatform(metadata any) (map[string]any, string, bool) {
	key := harnessPlatformKey()
	object, _ := metadata.(map[string]any)
	platforms, _ := object["platforms"].(map[string]any)
	platform, ok := platforms[key]
	if !ok {
		return nil, key, false
	}
	fields, _ := platform.(map[string]any)
	if fields == nil {
		fields = map[string]any{}
	}
	return fields, key, true
}

// harnessMetadataString reports whether metadata[name] is the string want.
func harnessMetadataString(metadata any, name, want string) bool {
	object, _ := metadata.(map[string]any)
	value, ok := object[name].(string)
	return ok && value == want
}

// installAntigravityFromMetadata takes metadata as decoded JSON (a
// map[string]any tree).
func installAntigravityFromMetadata(ctx context.Context, staging string, environment map[string]string, metadata any) error {
	if !harnessMetadataString(metadata, "version", core.AntigravityVersion) {
		return errors.New("Antigravity download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("antigravity", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// Google publishes the Windows build as the bare executable, of about
		// 300 MB.
		executable := windowsManagedProvider(staging, core.HarnessKindAntigravity)
		if err := os.MkdirAll(filepath.Dir(executable), 0o777); err != nil {
			return err
		}
		return downloadLargeVerifiedAsync(ctx, artifact.URL, executable, artifact.Sha256, environment)
	}
	archive := filepath.Join(staging, "agy.tar.gz")
	if err := downloadVerifiedAsync(ctx, artifact.URL, archive, artifact.Sha256, environment); err != nil {
		return err
	}
	bin := filepath.Join(staging, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	executable := filepath.Join(bin, "agy")
	cancellation := core.PreparationCancellation(ctx)
	extracted, err := core.SpawnBlockingIn(ctx, func() error {
		return extractArchiveFile(cancellation, archive, "antigravity", executable)
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("Antigravity extraction task failed: %w", err)
	}
	if extracted != nil {
		return extracted
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	return os.Chmod(executable, 0o755)
}

// installMuseBinary installs the native Muse server a managed Muse session
// drives, for either ACP adapter. The `@brokkai/muse-acp` adapter comes from
// its pinned npm package and carries the adapter only; the `muse` executable
// keeps its own verified download. The native adapter runs that executable
// directly.
func installMuseBinary(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("muse")
	if err != nil {
		return err
	}
	if !harnessMetadataString(metadata, "muse_version", core.MuseVersion) {
		return errors.New("Muse download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("muse", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	return installMuseArtifact(ctx, staging, artifact, environment)
}

func installMuseArtifact(ctx context.Context, staging string, artifact RuntimeArtifact, environment map[string]string) error {
	bin := filepath.Join(staging, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	name := "muse"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	muse := filepath.Join(bin, name)
	if err := downloadVerifiedAsync(ctx, artifact.URL, muse, artifact.Sha256, environment); err != nil {
		return err
	}
	return os.Chmod(muse, 0o755)
}

// installOpencode installs the pinned OpenCode release from the per-platform
// npm package its official installer downloads. OpenCode 2 publishes no other
// archive: each `@opencode/cli-<target>` tarball holds the executable at
// `package/bin/opencode` (`package/bin/opencode.exe` on Windows).
func installOpencode(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("opencode")
	if err != nil {
		return err
	}
	if !harnessMetadataString(metadata, "version", core.OpencodeVersion) {
		return errors.New("OpenCode download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("opencode", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	archive := filepath.Join(staging, "opencode.tgz")
	if err := downloadVerifiedAsync(ctx, artifact.URL, archive, artifact.Sha256, environment); err != nil {
		return err
	}
	entrypointName := "opencode"
	if runtime.GOOS == "windows" {
		entrypointName += ".exe"
	}
	entrypoint := filepath.Join(staging, entrypointName)
	cancellation := core.PreparationCancellation(ctx)
	extracted, err := core.SpawnBlockingIn(ctx, func() error {
		return extractArchiveFile(cancellation, archive, "package/bin/"+entrypointName, entrypoint)
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("OpenCode extraction task failed: %w", err)
	}
	if extracted != nil {
		return extracted
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	return os.Chmod(entrypoint, 0o755)
}

// harnessArchivePathEqual compares archive entry paths as Rust's Path
// equality does: by components, ignoring repeated separators and interior
// `.` segments.
func harnessArchivePathEqual(left, right string) bool {
	normalize := func(path string) []string {
		var parts []string
		for index, part := range strings.Split(path, "/") {
			if part == "" || (part == "." && index > 0) {
				continue
			}
			parts = append(parts, part)
		}
		return parts
	}
	return strings.HasPrefix(left, "/") == strings.HasPrefix(right, "/") &&
		slices.Equal(normalize(left), normalize(right))
}

// harnessTarIsFile is the tar crate's EntryType::is_file.
func harnessTarIsFile(header *tar.Header) bool {
	return header.Typeflag == tar.TypeReg || header.Typeflag == '\x00' || header.Typeflag == tar.TypeCont
}

// extractArchiveFile: extraction runs on a goroutine that cancellation cannot
// interrupt, so the installer awaits it and it checks cancellation between
// entries (and between chunks of one file): staging and the install lock are
// released only after the writer has stopped. One entry or chunk is written
// to completion.
func extractArchiveFile(cancellation context.Context, archive, wanted, destination string) error {
	archiveFile, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open archive %s: %w", archive, err)
	}
	defer archiveFile.Close() //nolint:errcheck // read-only handle
	decoder, err := gzip.NewReader(bufio.NewReader(archiveFile))
	if err != nil {
		return fmt.Errorf("read archive %s: %w", archive, err)
	}
	reader := tar.NewReader(decoder)
	for {
		if cancellation.Err() != nil {
			return fmt.Errorf("while extracting: %w", core.PreparationCancelled{})
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive %s: %w", archive, err)
		}
		if !harnessArchivePathEqual(header.Name, wanted) {
			continue
		}
		if !harnessTarIsFile(header) {
			return fmt.Errorf("archive entry %s is not a regular file", wanted)
		}
		if err := harnessUnpackFile(reader, header, destination); err != nil {
			return fmt.Errorf("extract %s to %s: %w", wanted, destination, err)
		}
		return nil
	}
	return fmt.Errorf("archive %s did not contain %s", archive, wanted)
}

// harnessUnpackFile writes one regular tar entry to destination with the
// entry's permission bits and modification time, as the tar crate's unpack
// does.
func harnessUnpackFile(reader io.Reader, header *tar.Header, destination string) error {
	os.Remove(destination) //nolint:errcheck // clears the way; the create below reports a path that could not be replaced
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fs.FileMode(header.Mode)&0o777)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, reader); err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	if err := os.Chmod(destination, fs.FileMode(header.Mode)&0o777); err != nil {
		return err
	}
	if !header.ModTime.IsZero() {
		return os.Chtimes(destination, header.ModTime, header.ModTime)
	}
	return nil
}

func downloadVerifiedAsync(ctx context.Context, rawURL, destination, expected string, environment map[string]string) error {
	return downloadVerifiedBounded(ctx, rawURL, destination, expected, environment, false)
}

// downloadLargeVerifiedAsync is downloadVerifiedAsync for an artifact too
// large for one whole-request time limit: it may take as long as it keeps
// making progress (see artifactStallTimeout).
func downloadLargeVerifiedAsync(ctx context.Context, rawURL, destination, expected string, environment map[string]string) error {
	return downloadVerifiedBounded(ctx, rawURL, destination, expected, environment, true)
}

func downloadVerifiedBounded(ctx context.Context, rawURL, destination, expected string, environment map[string]string, byProgress bool) error {
	cancellation := core.PreparationCancellation(ctx)
	if cancellation.Err() != nil {
		return core.PreparationCancelled{}
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(cancellation, cancel)
	defer stop()
	// The download writes destination from its own goroutine, which Go
	// cannot drop as Rust drops the download future. A cancellation stops
	// it through workCtx and then waits for it, so destination is removed
	// only once nothing writes it, and the step that called this still
	// runs (and is counted by its preparation) until the writer is gone.
	result := make(chan error, 1)
	go func() {
		result <- func() error {
			if err := downloadVerifiedInner(workCtx, rawURL, destination, environment, byProgress); err != nil {
				return err
			}
			// Hashing reads the whole artifact; keep it off the goroutines
			// that serve the daemon's clients. It only reads, so a
			// cancellation that abandons it is safe.
			type hashed struct {
				digest string
				err    error
			}
			actual, err := core.SpawnBlockingIn(ctx, func() hashed {
				digest, err := harnessFileSHA256(destination)
				return hashed{digest, err}
			}).Join(workCtx)
			if err != nil {
				return fmt.Errorf("hash downloaded artifact task failed: %w", err)
			}
			if actual.err != nil {
				return actual.err
			}
			if actual.digest != expected {
				return fmt.Errorf("harness runtime checksum mismatch for %s: expected %s, got %s", destination, expected, actual.digest)
			}
			return nil
		}()
	}()
	var err error
	select {
	case err = <-result:
	case <-cancellation.Done():
		cancel()
		// Wait only until nothing writes destination.
		<-result //nolint:errcheck // the cancellation supersedes the download's result
		err = core.PreparationCancelled{}
	}
	if err != nil {
		core.RemoveLeftover(destination, core.LeftoverScratch)
	}
	return err
}

// harnessFileSHA256 is Rust's hex::file_sha256: the lowercase SHA-256 of a
// file, read in 1 MiB chunks.
func harnessFileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open file for checksum %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	digest := sha256.New()
	if _, err := io.CopyBuffer(digest, file, make([]byte, 1024*1024)); err != nil {
		return "", fmt.Errorf("hash file %s: %w", path, err)
	}
	return core.LowerHex(digest.Sum(nil)), nil
}

// harnessWithoutURL drops the URL net/http puts in its errors: after
// redirects it can be a signed URL with a token in its query; the caller's
// URL is the validated one.
func harnessWithoutURL(err error) error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return urlError.Err
	}
	return err
}

func downloadVerifiedInner(ctx context.Context, rawURL, destination string, environment map[string]string, byProgress bool) (err error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		if err == nil {
			err = errors.New("relative URL without a base")
		}
		return fmt.Errorf("parse artifact URL %s: %w", debugString(rawURL), err)
	}
	if !artifactURLIsAllowed(parsed) {
		return fmt.Errorf("artifact downloads require HTTPS: %s", rawURL)
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: artifactConnectTimeout}).DialContext,
		TLSHandshakeTimeout: artifactConnectTimeout,
		Proxy:               nil,
	}
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		proxy, _ := core.LookupEnvironment(environment, name)
		if proxy == "" {
			continue
		}
		if _, err := url.Parse(proxy); err != nil {
			return fmt.Errorf("configure artifact download proxy from %s: %w", name, err)
		}
		noProxy, ok := core.LookupEnvironment(environment, "NO_PROXY")
		if !ok {
			noProxy, _ = core.LookupEnvironment(environment, "no_proxy")
		}
		config := httpproxy.Config{HTTPProxy: proxy, HTTPSProxy: proxy, NoProxy: noProxy}
		proxyFor := config.ProxyFunc()
		transport.Proxy = func(request *http.Request) (*url.URL, error) { return proxyFor(request.URL) }
		break
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       artifactDownloadTimeout,
		CheckRedirect: artifactRedirectPolicy(),
	}
	// stalled stops a download bounded by progress; nil for one bounded as
	// a whole.
	var stalled *time.Timer
	if byProgress {
		client.Timeout = 0
		var stop context.CancelFunc
		ctx, stop = context.WithCancel(ctx)
		defer stop()
		stalled = time.AfterFunc(artifactStallTimeout, stop)
		defer stalled.Stop()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("request artifact %s: %w", rawURL, err)
	}
	request.Header.Set("User-Agent", harnessInstallUserAgent)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("request artifact %s: %w", rawURL, harnessWithoutURL(err))
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		kind := "client"
		if response.StatusCode >= 500 {
			kind = "server"
		}
		return fmt.Errorf("download artifact %s: HTTP status %s error (%s)", rawURL, kind, response.Status)
	}
	if response.ContentLength > maxArtifactBytes {
		return fmt.Errorf("artifact %s is larger than the %d byte download limit", rawURL, maxArtifactBytes)
	}
	file, err := os.Create(destination)
	if err != nil {
		return fmt.Errorf("create artifact file %s: %w", destination, err)
	}
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close artifact file %s: %w", destination, closeErr)
		}
	}()
	received := int64(0)
	buffer := make([]byte, 64*1024)
	for {
		count, readErr := response.Body.Read(buffer)
		if count > 0 {
			if stalled != nil && !stalled.Reset(artifactStallTimeout) {
				// The timer fired between this read and its reset: the
				// download is already being stopped.
				return fmt.Errorf("download artifact %s: no data for %s", rawURL, artifactStallTimeout)
			}
			received += int64(count)
			if received > maxArtifactBytes {
				return fmt.Errorf("artifact %s exceeded the %d byte download limit", rawURL, maxArtifactBytes)
			}
			if _, err := file.Write(buffer[:count]); err != nil {
				return fmt.Errorf("write artifact file %s: %w", destination, err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if stalled != nil && !stalled.Stop() {
				return fmt.Errorf("download artifact %s: no data for %s", rawURL, artifactStallTimeout)
			}
			return fmt.Errorf("read artifact %s: %w", rawURL, harnessWithoutURL(readErr))
		}
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("flush artifact file %s: %w", destination, err)
	}
	if received == 0 {
		return fmt.Errorf("artifact %s was empty", rawURL)
	}
	return nil
}

func artifactURLIsAllowed(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	if !testing.Testing() || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

func artifactRedirectPolicy() func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if len(via) >= maxArtifactRedirects {
			return errors.New("too many artifact download redirects")
		}
		if !artifactURLIsAllowed(request.URL) {
			return errors.New("artifact download redirected away from HTTPS")
		}
		return nil
	}
}

// The default Windows shims need mise-shim.exe beside mise.exe.
func miseExecutableReady(executable, name string) bool {
	if !EntrypointIsExecutable(executable) {
		return false
	}
	if name == "mise.exe" {
		return EntrypointIsExecutable(filepath.Join(filepath.Dir(executable), "mise-shim.exe"))
	}
	return true
}

// EnsureMiseRuntime prefers an existing mise and otherwise installs the verified pin.
func EnsureMiseRuntime(ctx context.Context, environment map[string]string) (string, error) {
	name := "mise"
	if runtime.GOOS == "windows" {
		// CreateProcess needs the native binary. PATHEXT also admits batch files.
		name = "mise.exe"
		path, _ := core.LookupEnvironment(environment, "PATH")
		for _, dir := range filepath.SplitList(path) {
			if candidate := filepath.Join(dir, name); dir != "" && miseExecutableReady(candidate, name) {
				return core.AbsolutePath(candidate)
			}
		}
	} else if command, ok, err := FindCommandPath(name, environment); err != nil || ok {
		return command, err
	}
	artifact, err := pinnedMise(harnessOSName(), harnessArchName())
	if err != nil {
		return "", err
	}
	return installManagedMise(ctx, environment, artifact, name)
}

func installManagedMise(ctx context.Context, environment map[string]string, artifact MiseArtifact, name string) (string, error) {
	cacheRoot, err := core.ManagedHarnessCacheRoot(environment)
	if err != nil {
		return "", err
	}
	root := filepath.Join(filepath.Dir(cacheRoot), "mise")
	if err := os.MkdirAll(root, 0o777); err != nil {
		return "", err
	}
	lockHandle, err := openLock(filepath.Join(root, installLockFile))
	if err != nil {
		return "", err
	}
	lock, err := lockFile(ctx, lockHandle, false, "managed mise installer")
	if err != nil {
		return "", err
	}
	defer lock.Drop()
	install := filepath.Join(root, core.MiseVersion)
	executable := filepath.Join(install, name)
	if miseExecutableReady(executable, name) {
		return executable, nil
	}
	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return "", err
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
	downloaded := filepath.Join(staging, "download")
	if err := downloadVerifiedAsync(ctx, artifact.URL, downloaded, artifact.Sha256, environment); err != nil {
		return "", err
	}
	if name == "mise.exe" {
		if err := extractRuntimeZip(ctx, downloaded, staging, "mise"); err != nil {
			return "", err
		}
		// Publish the pair in one rename so other workers never see half an install.
		bin := filepath.Join(staging, "mise", "bin")
		for _, file := range []string{name, "mise-shim.exe"} {
			if info, err := os.Stat(filepath.Join(bin, file)); err != nil || !info.Mode().IsRegular() {
				return "", fmt.Errorf("mise archive missing %s", file)
			}
		}
		// An incomplete cache entry cannot be replaced by a directory rename.
		if err := core.RemoveDirAllChecked(install); err != nil {
			return "", fmt.Errorf("remove incomplete managed mise: %w", err)
		}
		if err := publishRename(ctx, bin, install); err != nil {
			return "", fmt.Errorf("publish managed mise: %w", err)
		}
		return executable, nil
	}
	if err := os.Chmod(downloaded, 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(install, 0o777); err != nil {
		return "", err
	}
	if err := harnessRename(downloaded, executable); err != nil {
		return "", fmt.Errorf("publish managed mise executable: %w", err)
	}
	return executable, nil
}

// harnessOSName is Rust's std::env::consts::OS.
func harnessOSName() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return runtime.GOOS
}

// EnsureNodeRuntime selects a Node.js runtime for an ACP launch.
//
// It returns the chosen executable paths and any managed-cache lease. Cached
// and baked distributions precede an ambient toolchain; installation is the
// final option.
func EnsureNodeRuntime(ctx context.Context, environment map[string]string) (*ManagedNodeRuntime, error) {
	return ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion)
}

// EnsureNodeRuntimeFor is EnsureNodeRuntime for a harness whose Node.js floor
// may be higher than the default.
func EnsureNodeRuntimeFor(ctx context.Context, harness core.HarnessKind, environment map[string]string) (*ManagedNodeRuntime, error) {
	return SelectNodeRuntimeFor(ctx, harness, environment, core.HarnessRuntimePolicyManaged, NodeToolchain, true)
}

// NodeRequirement says whether a launch needs npm and npx as well as Node.
type NodeRequirement bool

const (
	NodeInterpreter NodeRequirement = false
	NodeToolchain   NodeRequirement = true
)

// SelectNodeRuntimeFor chooses one runtime, respecting image-only launches.
func SelectNodeRuntimeFor(ctx context.Context, harness core.HarnessKind, environment map[string]string, policy core.HarnessRuntimePolicy, requirement NodeRequirement, enforceRange bool) (*ManagedNodeRuntime, error) {
	var maximumMajorExclusive, excludedMajor *uint64
	if harness == core.HarnessKindMcode {
		maximum, excluded := uint64(27), uint64(23)
		maximumMajorExclusive, excludedMajor = &maximum, &excluded
	}
	minimum := core.HarnessNodeMinimumVersion(harness)
	if !enforceRange {
		minimum, maximumMajorExclusive, excludedMajor = "0.0.0", nil, nil
	}
	return selectNodeRuntime(ctx, environment, minimum, maximumMajorExclusive, excludedMajor, policy == core.HarnessRuntimePolicyImage, requirement)
}

// bakedHarnessRootForTests is set by this package's own tests, as Rust's
// cfg(test) is on only for the crate's own tests; other packages' tests read
// the real root.
var bakedHarnessRootForTests bool

// bakedHarnessStoreRoot is where a session image bakes harnesses; this
// package's tests point it at a fixture with MJ_TEST_BAKED_HARNESS_ROOT, or
// have none.
func bakedHarnessStoreRoot(environment map[string]string) (string, bool) {
	if bakedHarnessRootForTests {
		root, _ := core.LookupEnvironment(environment, "MJ_TEST_BAKED_HARNESS_ROOT")
		return root, root != ""
	}
	return core.BakedHarnessRoot, true
}

// bakedNodeDir is where the image would bake the pinned Node.js for this
// platform, if it bakes one.
func bakedNodeDir(environment map[string]string, metadata any) (string, bool, error) {
	root, ok := bakedHarnessStoreRoot(environment)
	if !ok {
		return "", false, nil
	}
	object, _ := metadata.(map[string]any)
	platforms, _ := object["platforms"].(map[string]any)
	platform, _ := platforms[harnessPlatformKey()].(map[string]any)
	target, ok := platform["target"].(string)
	if !ok {
		return "", false, nil
	}
	path := core.BakedNodeInstallDir(root, fmt.Sprintf("node-v%s-%s", core.NodeVersion, target))
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect baked Node.js %s: %w", path, err)
	}
	return path, info.IsDir(), nil
}

func bakedNodeIsUsable(path, minimum string, metadata any) (bool, error) {
	matches, err := core.BakedNodeManifestMatches(path, core.NodeVersion)
	if err != nil {
		return false, err
	}
	if !matches || !core.NodeVersionIsAtLeast(core.NodeVersion, minimum) {
		return false, nil
	}
	for _, name := range []string{"node", "npm", "npx"} {
		if !EntrypointIsExecutable(filepath.Join(path, "bin", name)) {
			return false, nil
		}
	}
	object, _ := metadata.(map[string]any)
	platforms, _ := object["platforms"].(map[string]any)
	return ensureNodeArtifactPlatform(platforms[harnessPlatformKey()]) == nil, nil
}

func ensureNodeRuntimeWithMinimum(ctx context.Context, environment map[string]string, minimumVersion string) (*ManagedNodeRuntime, error) {
	return ensureNodeRuntimeWithRange(ctx, environment, minimumVersion, nil, nil)
}

func ensureNodeRuntimeWithRange(ctx context.Context, environment map[string]string, minimumVersion string, maximumMajorExclusive, excludedMajor *uint64) (*ManagedNodeRuntime, error) {
	return selectNodeRuntime(ctx, environment, minimumVersion, maximumMajorExclusive, excludedMajor, false, NodeToolchain)
}

func selectNodeRuntime(ctx context.Context, environment map[string]string, minimumVersion string, maximumMajorExclusive, excludedMajor *uint64, image bool, requirement NodeRequirement) (*ManagedNodeRuntime, error) {
	metadata, err := runtimeManifest("node")
	if err != nil {
		return nil, err
	}
	root, cacheErr := core.ManagedNodeCacheRoot(environment)
	insideCache := func(path string) bool {
		return cacheErr == nil && nodePathIsInCache(path, root)
	}
	if !image && cacheErr == nil {
		cached, err := tryCachedNode(ctx, root, environment, metadata, minimumVersion)
		if err != nil {
			return nil, err
		}
		if cached != nil {
			if err := prependPath(environment, nodeBinDir(cached.path)); err != nil {
				cached.Release()
				return nil, err
			}
			return cached, nil
		}
	}
	if image || runtime.GOOS != "windows" {
		if !image {
			if baked, ok, err := bakedNodeDir(environment, metadata); err == nil && ok {
				if usable, err := bakedNodeIsUsable(baked, minimumVersion, metadata); err == nil && usable {
					if err := prependPath(environment, nodeBinDir(baked)); err != nil {
						return nil, err
					}
					return newNodeRuntime(NodeRuntimeBaked, baked), nil
				}
			}
		}
		path, ok := core.LookupEnvironment(environment, "PATH")
		shim, found := FindExecutableOnPath("node", path, ok)
		if found {
			shim, err = filepath.Abs(shim)
			if err == nil && !insideCache(shim) {
				interpreter, version, ok := probeNodeInterpreter(ctx, environment, shim)
				if ok && !insideCache(interpreter) && EntrypointIsExecutable(interpreter) {
					compatible := nodeVersionCompatible(version, minimumVersion, maximumMajorExclusive, excludedMajor)
					npm, npx := "", ""
					if compatible && requirement == NodeToolchain {
						var npmOK, npxOK bool
						npm, npmOK = FindExecutableOnPath("npm", filepath.Dir(interpreter), true)
						npx, npxOK = FindExecutableOnPath("npx", filepath.Dir(interpreter), true)
						compatible = npmOK && npxOK && (!insideCache(npm) && !insideCache(npx)) && nodeCompanionsWork(ctx, environment, interpreter, npm, npx)
					}
					if compatible {
						source := NodeRuntimeAmbient
						if image {
							source = NodeRuntimeImage
						}
						if err := prependPath(environment, filepath.Dir(interpreter)); err != nil {
							return nil, err
						}
						return &ManagedNodeRuntime{Source: source, Node: interpreter, Npm: npm, Npx: npx}, nil
					}
				}
			}
		}
	}
	if image {
		if requirement == NodeInterpreter {
			return nil, errors.New("the image does not provide a compatible Node.js interpreter")
		}
		return nil, errors.New("the image does not provide a compatible Node.js, npm and npx toolchain")
	}
	if requirement == NodeInterpreter {
		return nil, errors.New("no usable Node.js interpreter on PATH")
	}
	if cacheErr != nil {
		return nil, fmt.Errorf("Node.js cache, baked runtime and ambient toolchain unavailable: %w", cacheErr)
	}
	node, err := installManagedNode(ctx, root, environment, metadata, minimumVersion)
	if err != nil {
		return nil, fmt.Errorf("Node.js cache, baked runtime and ambient toolchain unavailable; managed install failed: %w", err)
	}
	return node, nil
}

func tryCachedNode(ctx context.Context, root string, environment map[string]string, metadata any, minimumVersion string) (*ManagedNodeRuntime, error) {
	artifact, err := runtimeArtifactFromMetadata("node", metadata, harnessPlatformKey())
	if err != nil {
		return nil, nil
	}
	install := filepath.Join(root, fmt.Sprintf("node-v%s-%s", core.NodeVersion, artifact.Target))
	if _, err := os.Stat(install); err != nil {
		return nil, nil
	}
	file, err := harnessOpenExistingLock(filepath.Join(root, installLockFile))
	if err != nil {
		return nil, nil
	}
	lock, err := lockFile(ctx, file, false, "managed Node.js installer")
	if err != nil {
		if core.IsPreparationCancelled(err) {
			return nil, err
		}
		return nil, nil
	}
	defer lock.Drop()
	if err := removeAbandonedStaging(root); err != nil {
		if core.IsPreparationCancelled(err) || ctx.Err() != nil || core.PreparationCancellation(ctx).Err() != nil {
			return nil, core.PreparationCancelled{}
		}
		slog.Warn("could not sweep managed Node.js staging", "path", root, "error", err)
	}
	health, err := managedNodePublishedHealth(ctx, install, environment, minimumVersion)
	if err != nil || health.Kind != ManagedNodeHealthUsable {
		if core.IsPreparationCancelled(err) {
			return nil, err
		}
		return nil, nil
	}
	leasePath := filepath.Join(install, core.LeaseFile)
	leaseFile, err := openPublishedLease(leasePath)
	if err != nil {
		return nil, nil
	}
	lease, err := lockFile(ctx, leaseFile, true, "managed Node.js lease")
	if err != nil {
		if core.IsPreparationCancelled(err) {
			return nil, err
		}
		return nil, nil
	}
	if err := gcNodeRoot(root, filepath.Base(install)); err != nil {
		if core.IsPreparationCancelled(err) || ctx.Err() != nil || core.PreparationCancellation(ctx).Err() != nil {
			lease.Drop()
			return nil, core.PreparationCancelled{}
		}
		slog.Warn("could not collect obsolete managed Node.js installs", "path", root, "error", err)
	}
	node := newNodeRuntime(NodeRuntimeManaged, install)
	node.leasePath, node.lease = &leasePath, lease
	return node, nil
}

// A node selected from the managed cache must be probed under its install lock.
func nodePathIsInCache(node, root string) bool {
	absolute, err := filepath.Abs(node)
	if err != nil {
		return false
	}
	if core.IsWithin(absolute, root) {
		return true
	}
	resolvedNode, nodeErr := core.EvalSymlinks(absolute)
	resolvedRoot, rootErr := core.EvalSymlinks(root)
	return nodeErr == nil && rootErr == nil && core.IsWithin(resolvedNode, resolvedRoot)
}

func installManagedNode(ctx context.Context, root string, environment map[string]string, metadata any, minimumVersion string) (*ManagedNodeRuntime, error) {
	if !harnessMetadataString(metadata, "version", core.NodeVersion) {
		return nil, errors.New("Node.js download metadata does not match the managed runtime pin")
	}
	platform, key, ok := harnessMetadataPlatform(metadata)
	if !ok {
		return nil, fmt.Errorf("Node.js does not have a managed runtime for %s", key)
	}
	artifact, err := runtimeArtifactFromMetadata("node", metadata, key)
	if err != nil {
		return nil, err
	}
	folder := fmt.Sprintf("node-v%s-%s", core.NodeVersion, artifact.Target)
	install := filepath.Join(root, folder)
	if err := ensureNodeArtifactPlatform(platform); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(root, 0o777); err != nil {
		return nil, fmt.Errorf("create managed Node.js cache %s: %w", root, err)
	}
	lockHandle, err := openLock(filepath.Join(root, installLockFile))
	if err != nil {
		return nil, err
	}
	installLock, err := lockFile(ctx, lockHandle, false, "managed Node.js installer")
	if err != nil {
		return nil, err
	}
	defer installLock.Drop()
	if err := removeAbandonedStaging(root); err != nil {
		return nil, err
	}

	cached, err := managedNodePublishedHealth(ctx, install, environment, minimumVersion)
	if err != nil {
		return nil, err
	}
	if cached.Kind != ManagedNodeHealthUsable {
		if _, err := os.Lstat(install); err == nil {
			reason, unusable := cached.unusableReason()
			if !unusable {
				reason = "the installation is missing or incomplete"
			}
			oldLease, err := repairLocked(install, root, "managed Node.js", func() error {
				return fmt.Errorf("managed Node.js repair deferred: %s is still in use; the cached installation is unusable: %s", install, reason)
			}, "lock invalid managed Node.js for repair")
			if err != nil {
				return nil, err
			}
			if oldLease != nil {
				defer oldLease.Drop()
			}
		}
		if err := publishManagedNode(ctx, root, install, folder, artifact, environment, minimumVersion); err != nil {
			return nil, err
		}
	}
	leasePath := filepath.Join(install, core.LeaseFile)
	leaseFile, err := openPublishedLease(leasePath)
	if err != nil {
		return nil, err
	}
	lease, err := lockFile(ctx, leaseFile, true, "managed Node.js lease")
	if err != nil {
		return nil, err
	}
	if err := gcNodeRoot(root, folder); err != nil {
		lease.Drop()
		return nil, err
	}
	installLock.Drop()

	if err := prependPath(environment, nodeBinDir(install)); err != nil {
		lease.Drop()
		return nil, err
	}
	node := newNodeRuntime(NodeRuntimeManaged, install)
	node.leasePath, node.lease = &leasePath, lease
	return node, nil
}

// publishManagedNode downloads, verifies and extracts the pinned Node.js
// into a staging directory and publishes it at install.
func publishManagedNode(ctx context.Context, root, install, folder string, artifact RuntimeArtifact, environment map[string]string, minimumVersion string) error {
	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return fmt.Errorf("create Node.js staging directory in %s: %w", root, err)
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
	file := artifact.Filename
	archive := filepath.Join(staging, file)
	url, err := nodeDistributionURL(environment, file)
	if err != nil {
		return err
	}
	if err := downloadVerifiedAsync(ctx, url, archive, artifact.Sha256, environment); err != nil {
		return err
	}
	cancellation := core.PreparationCancellation(ctx)
	extractedErr, err := core.SpawnBlockingIn(ctx, func() error {
		return extractRuntimeArchive(cancellation, archive, staging, folder)
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("Node.js extraction task failed: %w", err)
	}
	if extractedErr != nil {
		return extractedErr
	}
	extracted := filepath.Join(staging, folder)
	health, err := managedNodeHealth(ctx, extracted, environment, minimumVersion)
	if err != nil {
		return err
	}
	if reason, unusable := health.unusableReason(); unusable {
		return fmt.Errorf("downloaded Node.js archive is not usable: %s", reason)
	} else if info, err := os.Stat(extracted); err != nil || !info.IsDir() {
		return fmt.Errorf("downloaded Node.js archive did not contain %s", extracted)
	}
	leaseFile, err := openLock(filepath.Join(extracted, core.LeaseFile))
	if err != nil {
		return err
	}
	leaseFile.Close() //nolint:errcheck // lease file: only created here; nothing is written
	renameErr := publishRename(ctx, extracted, install)
	if renameErr == nil || core.IsPreparationCancelled(renameErr) || ctx.Err() != nil {
		return renameErr
	}
	if _, destinationErr := os.Lstat(install); destinationErr == nil {
		health, err := managedNodePublishedHealth(ctx, install, environment, minimumVersion)
		if err != nil {
			return err
		}
		if reason, unusable := health.unusableReason(); unusable {
			return fmt.Errorf("publish managed Node.js %s: %s: %w", install, reason, renameErr)
		}
		return nil
	}
	return fmt.Errorf("publish managed Node.js %s: %w", install, renameErr)
}

func gcNodeRoot(root, keep string) error {
	return gcLeasedDirectories(root, keep, "managed Node.js")
}

// gcLeasedDirectories removes every directory in root but keep (and hidden
// ones) whose lease no process holds. The caller holds root's install lock.
func gcLeasedDirectories(root, keep, what string) error {
	// Collect first so deleting an obsolete install cannot hide a later
	// entry from this scan on fuse-overlayfs (os.ReadDir reads the whole
	// directory before returning).
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("scan %s cache %s: %w", what, root, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) || name == keep || strings.HasPrefix(name, ".") || !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, name)
		leaseFile, err := openPublishedLease(filepath.Join(path, core.LeaseFile))
		if runtime.GOOS == "windows" && errors.Is(err, fs.ErrNotExist) {
			outcome, removeErr := core.RemoveDirAll(path)
			warnLeftoverTree(path, "unpublished "+what, outcome, removeErr)
			continue
		}
		if err != nil {
			slog.Warn("could not inspect obsolete item", "item", what, "error", err, "path", path)
			continue
		}
		locked, err := harnessTryLock(leaseFile, false)
		if err != nil {
			leaseFile.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			slog.Warn("could not lock obsolete item", "item", what, "error", err, "path", path)
			continue
		}
		if !locked {
			leaseFile.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			continue
		}
		lease := core.NewFileLock(leaseFile)
		if runtime.GOOS == "windows" {
			if err := lease.Release(); err != nil {
				slog.Warn("could not release obsolete lease", "lease", what, "error", err, "path", path)
				continue
			}
			if err := removeManagedLease(filepath.Join(path, core.LeaseFile)); err != nil {
				slog.Warn("could not unpublish obsolete lease", "lease", what, "error", err, "path", path)
				continue
			}
		}
		outcome, err := core.RemoveDirAll(path)
		warnLeftoverTree(path, "obsolete "+what, outcome, err)
		lease.Drop()
	}
	return nil
}

func nodeDistributionURL(environment map[string]string, file string) (string, error) {
	// The first setting present wins, even when empty: an explicitly empty
	// NODEJS_ORG_MIRROR selects the official distribution over an inherited
	// NVM_NODEJS_ORG_MIRROR.
	setting, base := "the default mirror", defaultNodeDistURL
	for _, name := range []string{"NODEJS_ORG_MIRROR", "NVM_NODEJS_ORG_MIRROR"} {
		if value, ok := core.LookupEnvironment(environment, name); ok {
			if value != "" {
				setting, base = name, value
			}
			break
		}
	}
	// Errors name the setting and the rule, never any part of the URL: a
	// rejected value can hold credentials anywhere (a missing "https://" turns
	// "user:secret@host" into a scheme and path), and these errors reach the
	// daemon log.
	parsed, err := url.Parse(base)
	if err == nil && parsed.Scheme == "" {
		err = errors.New("relative URL without a base")
	}
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return "", fmt.Errorf("%s is not a valid Node.js download mirror URL: %v", setting, err)
	}
	if !artifactURLIsAllowed(parsed) {
		return "", fmt.Errorf("%s must name an HTTPS Node.js download mirror", setting)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(base, "#") {
		return "", fmt.Errorf("%s must be a plain HTTPS base URL without credentials, a query, or a fragment", setting)
	}
	return fmt.Sprintf("%s/v%s/%s", strings.TrimRight(base, "/"), core.NodeVersion, file), nil
}

// ensureNodeArtifactPlatform takes the platform entry of the decoded Node.js
// metadata.
func ensureNodeArtifactPlatform(platform any) error {
	fields, _ := platform.(map[string]any)
	interpreter, ok := fields["interpreter"].(string)
	if !ok {
		return nil
	}
	if info, err := os.Stat(interpreter); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("Mjolnir's pinned Node.js for this target is a glibc build, but the required program interpreter %s is missing. Install a supported Node.js with npm and npx on the target PATH", interpreter)
	}
	return nil
}

// nodeMajorVersion is the major version of `node --version` output: the text
// before the first dot, after the optional `v`, parsed as Rust's
// `str::parse::<u64>` does (decimal digits with an optional leading `+`).
func nodeMajorVersion(version string) (uint64, bool) {
	version = strings.TrimLeft(strings.TrimSpace(version), "v")
	part, _, _ := strings.Cut(version, ".")
	part = strings.TrimPrefix(part, "+")
	if part == "" || part[0] < '0' || part[0] > '9' {
		return 0, false
	}
	major, err := strconv.ParseUint(part, 10, 64)
	return major, err == nil
}

func probeNodeInterpreter(ctx context.Context, environment map[string]string, node string) (string, string, bool) {
	probe := harnessCommand(node, []string{"-p", `JSON.stringify({version:process.version,execPath:process.execPath})`}, environment)
	probe.Dir = "/"
	output, err := boundedCommandOutput(ctx, probe)
	if err != nil || output.Status == nil || !output.Status.Success() {
		return "", "", false
	}
	var result struct {
		Version  string `json:"version"`
		ExecPath string `json:"execPath"`
	}
	if json.Unmarshal(output.Stdout, &result) != nil || result.Version == "" || !filepath.IsAbs(result.ExecPath) {
		return "", "", false
	}
	return result.ExecPath, result.Version, true
}

func nodeCompanionsWork(ctx context.Context, environment map[string]string, node, npm, npx string) bool {
	probeEnvironment := maps2Clone(environment)
	if err := prependPath(probeEnvironment, filepath.Dir(node)); err != nil {
		return false
	}
	for _, selected := range []string{npm, npx} {
		probe, err := nodeEntrypointCommand(selected, []string{"--version"}, probeEnvironment, &ManagedNodeRuntime{Node: node})
		if err != nil {
			return false
		}
		probe.Dir = "/"
		output, err := boundedCommandOutput(ctx, probe)
		if err != nil || output.Status == nil || !output.Status.Success() {
			return false
		}
	}
	return true
}

func nodeVersionCompatible(version, minimum string, maximumMajorExclusive, excludedMajor *uint64) bool {
	major, hasMajor := nodeMajorVersion(version)
	return core.NodeVersionIsAtLeast(version, minimum) &&
		(maximumMajorExclusive == nil || (hasMajor && major < *maximumMajorExclusive)) &&
		(excludedMajor == nil || !hasMajor || major != *excludedMajor)
}

func managedNodePublishedHealth(ctx context.Context, install string, environment map[string]string, minimumVersion string) (ManagedNodeHealth, error) {
	if runtime.GOOS == "windows" {
		published, err := hasPublishedLease(install)
		if err != nil {
			return ManagedNodeHealth{}, err
		}
		if !published {
			return ManagedNodeHealth{Kind: ManagedNodeHealthMissing}, nil
		}
	}
	return managedNodeHealth(ctx, install, environment, minimumVersion)
}

func managedNodeHealth(ctx context.Context, install string, environment map[string]string, minimumVersion string) (ManagedNodeHealth, error) {
	info, err := os.Stat(install)
	if err != nil {
		return ManagedNodeHealth{Kind: ManagedNodeHealthMissing}, nil
	}
	if !info.IsDir() {
		return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("%s is not a directory", install)}, nil
	}
	bin := nodeBinDir(install)
	names := []string{"node", "npm", "npx"}
	if runtime.GOOS == "windows" {
		names = []string{"node.exe", "node_modules/npm/bin/npm-cli.js", "node_modules/npm/bin/npx-cli.js"}
	}
	for _, name := range names {
		if path := filepath.Join(bin, name); !nodeRuntimeFileExists(path) {
			return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("%s is missing or not executable", path)}, nil
		}
	}
	probeEnvironment := maps2Clone(environment)
	if err := prependPath(probeEnvironment, bin); err != nil {
		return ManagedNodeHealth{}, err
	}
	output, err := boundedEnvOutput(ctx, filepath.Join(bin, nodeExecutableName()), []string{"--version"}, probeEnvironment)
	if err != nil {
		// A probe cut short by cancellation says nothing about the install,
		// which the caller would otherwise remove.
		if core.IsPreparationCancelled(err) {
			return ManagedNodeHealth{}, err
		}
		return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("node --version could not run: %v", err)}, nil
	}
	version := strings.TrimSpace(strings.ToValidUTF8(string(output.Stdout), "�"))
	if output.Status == nil || !output.Status.Success() {
		return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("node --version exited with %s", harnessExitStatus(output.Status))}, nil
	}
	if !core.NodeVersionIsAtLeast(version, minimumVersion) {
		return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("node reports unsupported version %s", debugString(version))}, nil
	}
	for _, name := range []string{"npm", "npx"} {
		program := filepath.Join(bin, name)
		args := []string{"--version"}
		if runtime.GOOS == "windows" {
			program = filepath.Join(bin, "node.exe")
			args = append([]string{filepath.Join(bin, "node_modules", "npm", "bin", name+"-cli.js")}, args...)
		}
		probe, err := nodeEntrypointCommand(program, args, probeEnvironment, newNodeRuntime(NodeRuntimeManaged, install))
		if err != nil {
			return ManagedNodeHealth{}, err
		}
		output, err := boundedCommandOutput(ctx, probe)
		if err != nil {
			if core.IsPreparationCancelled(err) {
				return ManagedNodeHealth{}, err
			}
			return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("%s --version could not run: %v", name, err)}, nil
		}
		if output.Status == nil || !output.Status.Success() {
			return ManagedNodeHealth{Kind: ManagedNodeHealthUnusable, Reason: fmt.Sprintf("%s --version exited with %s", name, harnessExitStatus(output.Status))}, nil
		}
	}
	return ManagedNodeHealth{Kind: ManagedNodeHealthUsable}, nil
}

// harnessCommand builds a command that runs with exactly environment. A bare
// program name is found on that environment's PATH, as Rust's Command does
// when the child's PATH is set.
func harnessCommand(program string, args []string, environment map[string]string) *exec.Cmd {
	resolved := program
	if !strings.ContainsRune(program, os.PathSeparator) && !strings.ContainsRune(program, '/') {
		if path, ok := core.LookupEnvironment(environment, "PATH"); ok {
			if found, ok := FindExecutableOnPath(program, path, true); ok {
				resolved = found
			}
		}
	}
	command := exec.Command(resolved, args...)
	if resolved != program {
		command.Args[0] = program
	}
	command.Env = harnessEnvironmentList(environment)
	return command
}

// harnessEnvironmentList is an environment map as exec.Cmd.Env takes it,
// sorted. An empty map is a non-nil empty list, so nothing is inherited.
func harnessEnvironmentList(environment map[string]string) []string {
	list := make([]string, 0, len(environment))
	for name, value := range environment {
		list = append(list, name+"="+value)
	}
	sort.Strings(list)
	return list
}

// harnessExitStatus formats a process exit as Rust's ExitStatus Display
// does.
func harnessExitStatus(state *os.ProcessState) string {
	if state == nil {
		return "unknown status"
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return fmt.Sprintf("signal: %d (%s)", int(status.Signal()), status.Signal())
	}
	return fmt.Sprintf("exit status: %d", state.ExitCode())
}

// boundedEnvOutput runs command with exactly environment, through the
// shared subprocess helpers.
func boundedEnvOutput(ctx context.Context, program string, args []string, environment map[string]string) (*core.ProcessOutput, error) {
	return boundedCommandOutput(ctx, harnessCommand(program, args, environment))
}

// boundedCommandOutput is boundedEnvOutput for a command the caller built,
// such as one that runs in a fixed working directory.
func boundedCommandOutput(ctx context.Context, command *exec.Cmd) (*core.ProcessOutput, error) {
	output, err := captureInstallCommand(ctx, command, 64*1024, harnessCommandTimeout)
	if err != nil {
		return nil, fmt.Errorf("probe Node.js runtime: %w", err)
	}
	return &output, nil
}

func nodeBinDir(install string) string {
	if runtime.GOOS == "windows" {
		return install
	}
	return filepath.Join(install, "bin")
}
func nodeExecutableName() string {
	if runtime.GOOS == "windows" {
		return "node.exe"
	}
	return "node"
}
func nodeRuntimeFileExists(path string) bool {
	if runtime.GOOS == "windows" {
		info, err := os.Stat(path)
		return err == nil && info.Mode().IsRegular()
	}
	return EntrypointIsExecutable(path)
}
func nodeEntrypointCommand(program string, args []string, environment map[string]string, node *ManagedNodeRuntime) (*exec.Cmd, error) {
	if node != nil {
		entrypoint, err := ReadNodeEntrypoint(program)
		if err != nil {
			return nil, err
		}
		if entrypoint.Uses {
			return harnessCommand(node.Node, entrypoint.Argv(program, args...), environment), nil
		}
	}
	return harnessCommand(program, args, environment), nil
}

func npmCommand(args []string, environment map[string]string, node *ManagedNodeRuntime) (*exec.Cmd, error) {
	if runtime.GOOS == "windows" {
		return harnessCommand(node.Node, append([]string{node.Npm}, args...), environment), nil
	}
	return nodeEntrypointCommand(node.Npm, args, environment, node)
}
func environmentPath(environment map[string]string) (string, bool) {
	return core.LookupEnvironment(environment, "PATH")
}

// PrependNodePath gives a harness the interpreter chosen by its toolchain.
func PrependNodePath(environment map[string]string, node *ManagedNodeRuntime) error {
	return prependPath(environment, filepath.Dir(node.Node))
}

func prependPath(environment map[string]string, bin string) error {
	if runtime.GOOS == "windows" {
		key, path, ok := core.LookupEnvironmentKey(environment, "PATH")
		if !ok {
			key = "PATH"
		}
		entry, err := core.JoinPathListForTarget([]string{bin}, core.SshHostOsWindows)
		if err != nil {
			return fmt.Errorf("construct managed Node.js PATH: %w", err)
		}
		first := path
		if len(path) >= len(entry) && strings.EqualFold(path[:len(entry)], entry) && (len(path) == len(entry) || path[len(entry)] == ';') {
			first = entry
		}
		if strings.EqualFold(first, entry) {
			return nil
		}
		value := entry
		if path != "" {
			value += ";" + path
		}
		if !utf8.ValidString(value) {
			return errors.New("managed Node.js PATH is not UTF-8")
		}
		environment[key] = value
		return nil
	}
	var existing []string
	if path, ok := environmentPath(environment); ok {
		existing = filepath.SplitList(path)
	}
	if len(existing) > 0 && filepath.Clean(existing[0]) == filepath.Clean(bin) {
		return nil
	}
	for _, entry := range append([]string{bin}, existing...) {
		if strings.ContainsRune(entry, os.PathListSeparator) {
			return fmt.Errorf("construct managed Node.js PATH: path segment contains separator `%c`", os.PathListSeparator)
		}
	}
	path := strings.Join(append([]string{bin}, existing...), string(os.PathListSeparator))
	if !utf8.ValidString(path) {
		return errors.New("managed Node.js PATH is not UTF-8")
	}
	environment["PATH"] = path
	return nil
}

// nodeExtractionHooks is test-only synchronization with the Node.js
// extractor: a test registers a callback for a directory, and the extractor
// calls it before each entry it unpacks under that directory.
var nodeExtractionHooks struct {
	mu    sync.Mutex
	hooks []nodeExtractionHook
}

type nodeExtractionHook struct {
	root string
	hook func(index int)
}

func registerNodeExtractionHook(root string, hook func(index int)) {
	nodeExtractionHooks.mu.Lock()
	defer nodeExtractionHooks.mu.Unlock()
	nodeExtractionHooks.hooks = append(nodeExtractionHooks.hooks, nodeExtractionHook{root, hook})
}

func nodeExtractionEntryReached(destination string, index int) {
	if !testing.Testing() {
		return
	}
	nodeExtractionHooks.mu.Lock()
	var hook func(int)
	for _, registered := range nodeExtractionHooks.hooks {
		if _, ok := harnessStripPrefix(destination, registered.root); ok {
			hook = registered.hook
			break
		}
	}
	nodeExtractionHooks.mu.Unlock()
	if hook != nil {
		hook(index)
	}
}

// harnessTarEntryPath is where the tar crate's unpack_in writes an entry:
// the entry path with any root removed, or ok false for a path that would
// leave destination.
func harnessTarEntryPath(destination, name string) (string, bool) {
	var parts []string
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", false
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "", false
	}
	return filepath.Join(append([]string{destination}, parts...)...), true
}

// harnessUnpackIn writes one tar entry under destination, as the tar
// crate's unpack_in does for the entry types a Node.js archive holds.
func harnessUnpackIn(reader io.Reader, header *tar.Header, destination string) error {
	path, ok := harnessTarEntryPath(destination, header.Name)
	if !ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	mode := fs.FileMode(header.Mode) & 0o777
	switch header.Typeflag {
	case tar.TypeDir:
		if err := os.MkdirAll(path, 0o777); err != nil {
			return err
		}
		return os.Chmod(path, mode)
	case tar.TypeSymlink:
		os.Remove(path) //nolint:errcheck // clears the way; the create below reports a path that could not be replaced
		return os.Symlink(header.Linkname, path)
	case tar.TypeLink:
		target, ok := harnessTarEntryPath(destination, header.Linkname)
		if !ok {
			return fmt.Errorf("hard link %s escapes the archive", header.Linkname)
		}
		os.Remove(path) //nolint:errcheck // clears the way; the create below reports a path that could not be replaced
		return os.Link(target, path)
	}
	if !harnessTarIsFile(header) {
		return nil
	}
	return harnessUnpackFile(reader, header, path)
}

type cancellationReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r cancellationReader) Read(p []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, core.PreparationCancelled{}
	}
	return r.reader.Read(p)
}

// extractRuntimeZip rejects paths and links that could escape the staging directory.
func extractRuntimeZip(cancellation context.Context, archive, destination, folder string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close() //nolint:errcheck // read-only handle
	for index, entry := range z.File {
		nodeExtractionEntryReached(destination, index)
		if cancellation.Err() != nil {
			return core.PreparationCancelled{}
		}
		name := entry.Name
		if strings.HasPrefix(name, "/") || strings.ContainsAny(name, `\:`) || slices.Contains(strings.Split(name, "/"), "..") || (entry.Mode()&os.ModeSymlink != 0) || (!entry.FileInfo().IsDir() && !entry.Mode().IsRegular()) {
			return fmt.Errorf("unsafe zip entry %q", name)
		}
		path := filepath.Join(destination, filepath.FromSlash(name))
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0777); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
			return err
		}
		src, err := entry.Open()
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
		if err != nil {
			src.Close()
			return err
		}
		_, copyErr := io.Copy(dst, cancellationReader{cancellation, src})
		closeErr := dst.Close()
		src.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if info, err := os.Stat(filepath.Join(destination, folder)); err != nil || !info.IsDir() {
		return fmt.Errorf("runtime archive did not extract the expected directory %s", folder)
	}
	return nil
}

// extractRuntimeArchive checks cancellation while unpacking.
func extractRuntimeArchive(cancellation context.Context, archive, destination, folder string) error {
	if strings.HasSuffix(archive, ".zip") {
		return extractRuntimeZip(cancellation, archive, destination, folder)
	}
	archiveFile, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open runtime archive %s: %w", archive, err)
	}
	defer archiveFile.Close() //nolint:errcheck // read-only handle
	if err := os.MkdirAll(destination, 0o777); err != nil {
		return fmt.Errorf("create %s: %w", destination, err)
	}
	decoder, err := gzip.NewReader(bufio.NewReader(archiveFile))
	if err != nil {
		return fmt.Errorf("read runtime archive: %w", err)
	}
	defer decoder.Close() //nolint:errcheck // read-only handle
	reader := tar.NewReader(cancellationReader{cancellation, decoder})
	// As the tar crate's unpack does: directory entries (which carry no data)
	// are applied last, deepest first, so a read-only directory's mode is set
	// only after its contents exist. Unpacking creates missing parents itself.
	var directories []*tar.Header
	for index := 0; ; index++ {
		nodeExtractionEntryReached(destination, index)
		if cancellation.Err() != nil {
			return fmt.Errorf("while extracting: %w", core.PreparationCancelled{})
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read runtime archive entry: %w", err)
		}
		if header.Typeflag == tar.TypeDir {
			directories = append(directories, header)
			continue
		}
		if err := harnessUnpackIn(reader, header, destination); err != nil {
			return fmt.Errorf("extract runtime archive into %s: %w", destination, err)
		}
	}
	sort.Slice(directories, func(i, j int) bool { return directories[i].Name > directories[j].Name })
	for _, directory := range directories {
		if err := harnessUnpackIn(nil, directory, destination); err != nil {
			return fmt.Errorf("extract runtime archive into %s: %w", destination, err)
		}
	}
	extracted := filepath.Join(destination, folder)
	if info, err := os.Stat(extracted); err != nil || !info.IsDir() {
		return fmt.Errorf("runtime archive did not extract the expected directory %s", extracted)
	}
	return nil
}

func installKimi(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("kimi")
	if err != nil {
		return err
	}
	return installKimiFromMetadata(ctx, staging, environment, metadata)
}

func installKimiFromMetadata(ctx context.Context, staging string, environment map[string]string, metadata any) error {
	if !harnessMetadataString(metadata, "version", core.KimiVersion) {
		return errors.New("Kimi Code download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("kimi", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	filename := artifact.Filename
	destinations := []string{
		fmt.Sprintf("%s/%s/%s", strings.TrimRight(kimiArtifactBase(environment), "/"), core.KimiVersion, filename),
		kimiFallbackURL(filename),
	}
	bin := filepath.Join(staging, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	entrypoint := filepath.Join(bin, "kimi")
	if runtime.GOOS == "windows" {
		entrypoint += ".exe"
		archive := filepath.Join(staging, artifact.Filename)
		github := fmt.Sprintf("https://github.com/MoonshotAI/kimi-code/releases/download/%%40moonshot-ai/kimi-code%%40%s/%s", core.KimiVersion, artifact.Filename)
		if _, overridden := core.LookupEnvironment(environment, "MJ_TEST_KIMI_ARTIFACT_BASE"); overridden && testing.Testing() {
			destinations = destinations[:1]
		} else {
			destinations = []string{github}
		}
		if err := downloadVerifiedFirstAsync(ctx, destinations, archive, artifact.Sha256, environment); err != nil {
			return err
		}
		if err := extractKimiZip(core.PreparationCancellation(ctx), archive, entrypoint); err != nil {
			return err
		}
		return os.Remove(archive)
	}
	if err := downloadVerifiedFirstAsync(ctx, destinations, entrypoint, artifact.Sha256, environment); err != nil {
		return err
	}
	return os.Chmod(entrypoint, 0o755)
}

func extractKimiZip(ctx context.Context, archive, destination string) error {
	return extractSingleZipFile(ctx, archive, "kimi.exe", destination)
}

// installVibe keeps the PyInstaller runtime beside its executable.
func installVibe(ctx context.Context, staging string, environment map[string]string) error {
	artifact, err := runtimeArtifact("vibe", harnessPlatformKey())
	if err != nil {
		return err
	}
	archive := filepath.Join(staging, artifact.Filename)
	if err := downloadLargeVerifiedAsync(ctx, artifact.URL, archive, artifact.Sha256, environment); err != nil {
		return fmt.Errorf("download Mistral Vibe %s: %w", core.VibeVersion, err)
	}
	cancellation := core.PreparationCancellation(ctx)
	extracted, err := core.SpawnBlockingIn(ctx, func() error {
		return extractRuntimeArchive(cancellation, archive, staging, "_internal")
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("Mistral Vibe extraction task failed: %w", err)
	}
	if extracted != nil {
		return extracted
	}
	return os.Remove(archive)
}

// installCopilot installs the pinned Copilot CLI release: one archive per
// platform from GitHub, verified against the digest in
// `assets/copilot/runtime.json`, holding the single `copilot` executable
// (`copilot.exe` in the Windows zip). The archive is about 150 MB, so its
// download may take as long as it keeps making progress.
func installCopilot(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("copilot")
	if err != nil {
		return err
	}
	return installCopilotFromMetadata(ctx, staging, environment, metadata)
}

func installCopilotFromMetadata(ctx context.Context, staging string, environment map[string]string, metadata any) error {
	if !harnessMetadataString(metadata, "version", core.CopilotVersion) {
		return errors.New("Copilot CLI download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("copilot", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	source := artifact.URL
	if base, ok := core.LookupEnvironment(environment, "MJ_TEST_COPILOT_ARTIFACT_BASE"); ok && testing.Testing() {
		source = strings.TrimRight(base, "/") + "/" + artifact.Filename
	}
	archive := filepath.Join(staging, artifact.Filename)
	if err := downloadLargeVerifiedAsync(ctx, source, archive, artifact.Sha256, environment); err != nil {
		return fmt.Errorf("download Copilot CLI %s: %w", core.CopilotVersion, err)
	}
	bin := filepath.Join(staging, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	cancellation := core.PreparationCancellation(ctx)
	if runtime.GOOS == "windows" {
		entrypoint := filepath.Join(bin, "copilot.exe")
		extracted, err := core.SpawnBlockingIn(ctx, func() error {
			return extractSingleZipFile(cancellation, archive, "copilot.exe", entrypoint)
		}).Join(ctx)
		if err != nil {
			return fmt.Errorf("Copilot CLI extraction task failed: %w", err)
		}
		if extracted != nil {
			return extracted
		}
		return os.Remove(archive)
	}
	entrypoint := filepath.Join(bin, "copilot")
	extracted, err := core.SpawnBlockingIn(ctx, func() error {
		return extractArchiveFile(cancellation, archive, "copilot", entrypoint)
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("Copilot CLI extraction task failed: %w", err)
	}
	if extracted != nil {
		return extracted
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	return os.Chmod(entrypoint, 0o755)
}

// extractSingleZipFile writes the one regular file name in the zip archive
// to destination, refusing an archive that holds anything else.
func extractSingleZipFile(ctx context.Context, archive, name, destination string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close() //nolint:errcheck // read-only archive
	if len(z.File) != 1 || z.File[0].Name != name || !z.File[0].Mode().IsRegular() {
		return fmt.Errorf("archive %s does not contain exactly one regular %s", archive, name)
	}
	input, err := z.File[0].Open()
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only entry
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, cancellationReader{ctx, input})
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func installGrok(ctx context.Context, staging string, environment map[string]string) error {
	metadata, err := runtimeManifest("grok")
	if err != nil {
		return err
	}
	return installGrokFromMetadata(ctx, staging, environment, metadata)
}

func installGrokFromMetadata(ctx context.Context, staging string, environment map[string]string, metadata any) error {
	if !harnessMetadataString(metadata, "version", core.GrokVersion) {
		return errors.New("Grok download metadata does not match the managed runtime pin")
	}
	artifact, err := runtimeArtifactFromMetadata("grok", metadata, harnessPlatformKey())
	if err != nil {
		return err
	}
	filename := artifact.Filename
	destinations := []string{
		fmt.Sprintf("%s/%s", strings.TrimRight(grokArtifactBase(environment), "/"), filename),
		artifact.URL,
	}
	archive := filepath.Join(staging, filename)
	if err := downloadVerifiedFirstAsync(ctx, destinations, archive, artifact.Sha256, environment); err != nil {
		return err
	}
	bin := filepath.Join(staging, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return err
	}
	entrypoint := filepath.Join(bin, "grok")
	if runtime.GOOS == "windows" {
		entrypoint += ".exe"
	}
	cancellation := core.PreparationCancellation(ctx)
	extracted, err := core.SpawnBlockingIn(ctx, func() error {
		return extractZstdFile(cancellation, archive, entrypoint)
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("Grok extraction task failed: %w", err)
	}
	if extracted != nil {
		return extracted
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	if err := os.Chmod(entrypoint, 0o755); err != nil {
		return err
	}
	// Grok 2.0's one executable unpacks its agent-host runtime beside itself;
	// a private home keeps unpack and warm from touching the user's ~/.grok.
	runtimeDir := filepath.Join(staging, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o777); err != nil {
		return err
	}
	grokHome, err := os.MkdirTemp(staging, ".grok-home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(grokHome) //nolint:errcheck // scratch home inside staging; a leftover is removed with staging
	installEnvironment := maps2Clone(environment)
	for name, value := range map[string]string{
		"GROK_AGENT_HOST_RUNTIME_DIR": runtimeDir,
		"GROK_DISABLE_AUTOUPDATER":    "1",
		"GROK_HOME":                   grokHome,
		"HOME":                        grokHome,
		"USERPROFILE":                 grokHome,
	} {
		core.SetEnvironmentForTarget(installEnvironment, name, value, core.ThisMachineOS())
	}
	for _, step := range []struct{ verb, operation string }{
		{"unpack", "unpack Grok Build runtime"},
		{"warm", "warm Grok Build runtime"},
	} {
		command := harnessCommand(entrypoint, []string{"agent-host", step.verb}, installEnvironment)
		command.Dir = staging
		if err := runBoundedCommandChecked(ctx, command, step.operation, 0); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(grokHome); err != nil {
		return fmt.Errorf("remove Grok Build install scratch home: %w", err)
	}
	if !grokRuntimeDirReady(staging) {
		return fmt.Errorf("Grok Build runtime unpack left %s empty", runtimeDir)
	}
	return nil
}

// grokRuntimeDirReady reports whether install holds an unpacked Grok agent-host
// runtime: a runtime directory with at least one entry.
func grokRuntimeDirReady(install string) bool {
	entries, err := os.ReadDir(filepath.Join(install, "runtime"))
	return err == nil && len(entries) > 0
}

// grokMatchesPin reports whether program is the pinned Grok Build. Its
// version line reads `grok <version> (<commit>) [<channel>]`.
func grokMatchesPin(ctx context.Context, program string, environment map[string]string) (bool, error) {
	command := exec.Command(program, "--version")
	probeEnvironment := maps2Clone(environment)
	core.SetEnvironmentForTarget(probeEnvironment, "GROK_DISABLE_AUTOUPDATER", "1", core.ThisMachineOS())
	command.Env = harnessEnvironmentList(probeEnvironment)
	output, err := core.CaptureUntilOwnerExits(ctx, command, math.MaxInt)
	if err != nil {
		return false, fmt.Errorf("check target grok version: %w", err)
	}
	fields := strings.Fields(string(output.Stdout))
	return output.Status != nil && output.Status.Success() &&
		len(fields) >= 2 && fields[0] == "grok" && fields[1] == core.GrokVersion, nil
}

// grokRuntimeEnvironment is the launch environment for a Grok program the
// daemon did not install: no self-update, and the runtime unpacked beside it
// when the image or installation provides one. A runtime directory the
// environment already names stays.
func grokRuntimeEnvironment(program string, environment map[string]string) map[string]string {
	launch := map[string]string{"GROK_DISABLE_AUTOUPDATER": "1"}
	if named, ok := core.LookupEnvironment(environment, "GROK_AGENT_HOST_RUNTIME_DIR"); ok && named != "" {
		return launch
	}
	binDir := filepath.Dir(program)
	if filepath.Base(binDir) != "bin" {
		return launch
	}
	installDir := filepath.Dir(binDir)
	if grokRuntimeDirReady(installDir) {
		launch["GROK_AGENT_HOST_RUNTIME_DIR"] = filepath.Join(installDir, "runtime")
	}
	return launch
}

// findGrokProgram is the grok a built-in launch runs: PATH first, then
// $GROK_HOME/bin/grok, then $HOME/.grok/bin/grok, the order of the launch script
// in core.
func findGrokProgram(environment map[string]string) (string, bool, error) {
	if _, ok := core.LookupEnvironment(environment, "PATH"); !ok {
		return "", false, nil
	}
	if program, found, err := FindCommand("grok", environment); err != nil || found {
		return program, found, err
	}
	var homes []string
	if grokHome, _ := core.LookupEnvironment(environment, "GROK_HOME"); grokHome != "" {
		homes = append(homes, core.LocalDirectory(grokHome))
	}
	if home, ok := core.LookupEnvironment(environment, "HOME"); ok {
		homes = append(homes, filepath.Join(core.LocalDirectory(home), ".grok"))
	}
	for _, candidate := range homes {
		bin := filepath.Join(candidate, "bin")
		if program, ok := FindExecutableOnPath("grok", bin, true); ok {
			resolved, err := core.Canonicalize(program)
			if err != nil {
				return "", false, fmt.Errorf("resolve Grok Build executable: %w", err)
			}
			return resolved, true, nil
		}
	}
	return "", false, nil
}

// extractZstdFile copies in chunks so cancellation lands within one chunk;
// see extractArchiveFile.
func extractZstdFile(cancellation context.Context, archive, destination string) (err error) {
	input, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open Grok archive %s: %w", archive, err)
	}
	defer input.Close() //nolint:errcheck // read-only handle
	decoder, err := zstd.NewReader(bufio.NewReader(input))
	if err != nil {
		return fmt.Errorf("read Grok archive %s: %v", archive, err)
	}
	defer decoder.Close()
	output, err := os.Create(destination)
	if err != nil {
		return fmt.Errorf("create Grok executable %s: %w", destination, err)
	}
	defer func() {
		if closeErr := output.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("extract Grok executable to %s: %w", destination, closeErr)
		}
	}()
	chunk := make([]byte, extractChunkBytes)
	for {
		if cancellation.Err() != nil {
			return fmt.Errorf("while extracting: %w", core.PreparationCancelled{})
		}
		count, readErr := decoder.Read(chunk)
		if count > 0 {
			if _, err := output.Write(chunk[:count]); err != nil {
				return fmt.Errorf("extract Grok executable to %s: %w", destination, err)
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read Grok archive %s: %w", archive, readErr)
		}
	}
}

func kimiArtifactBase(environment map[string]string) string {
	if base, ok := core.LookupEnvironment(environment, "MJ_TEST_KIMI_ARTIFACT_BASE"); ok && testing.Testing() {
		return base
	}
	return KimiPrimaryBase
}

func grokArtifactBase(environment map[string]string) string {
	if base, ok := core.LookupEnvironment(environment, "MJ_TEST_GROK_ARTIFACT_BASE"); ok && testing.Testing() {
		return base
	}
	return GrokPrimaryBase
}

func downloadVerifiedFirstAsync(ctx context.Context, urls []string, destination, expected string, environment map[string]string) error {
	var failures []string
	for _, candidate := range urls {
		err := downloadVerifiedAsync(ctx, candidate, destination, expected, environment)
		if err == nil {
			return nil
		}
		failures = append(failures, fmt.Sprintf("%s: %v", candidate, err))
	}
	return fmt.Errorf("could not download a verified managed runtime from any configured source: %s", strings.Join(failures, "; "))
}

// captureInstallCommand runs a command of an installation or a version probe.
// The command ends with this process, however this process ends (#2350): a
// crash releases the install lock, and the next installer deletes this one's
// staging directory. Cancelling ctx or its preparation stops the command too,
// and so does more than maxBytes on stdout or stderr. A positive timeout also
// bounds the run; zero leaves timing to ctx and preparation cancellation.
func captureInstallCommand(ctx context.Context, command *exec.Cmd, maxBytes int, timeout time.Duration) (core.ProcessOutput, error) {
	preparation := core.PreparationCancellation(ctx)
	if preparation.Err() != nil {
		return core.ProcessOutput{}, core.PreparationCancelled{}
	}
	bounded := ctx
	if timeout > 0 {
		var stop context.CancelFunc
		bounded, stop = context.WithTimeoutCause(ctx, timeout, errors.New("subprocess timed out"))
		defer stop()
	}
	running, cancel := context.WithCancelCause(bounded)
	defer cancel(nil)
	defer context.AfterFunc(preparation, func() { cancel(core.PreparationCancelled{}) })()
	output, err := core.CaptureUntilOwnerExits(running, command, maxBytes)
	if err != nil && running.Err() != nil {
		err = context.Cause(running)
	}
	return output, err
}

// runBoundedCommandChecked runs a prepared command with Rust's
// run_bounded_checked bounds and failure text.
func runBoundedCommandChecked(ctx context.Context, command *exec.Cmd, operation string, timeout time.Duration) error {
	output, err := captureInstallCommand(ctx, command, 4*1024*1024, timeout)
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	if output.Status != nil && output.Status.Success() {
		return nil
	}
	return fmt.Errorf("%s failed: %s", operation, outputSummary(&output))
}

func outputSummary(output *core.ProcessOutput) string {
	stderr := strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "�"))
	stdout := strings.TrimSpace(strings.ToValidUTF8(string(output.Stdout), "�"))
	detail := stderr
	if detail == "" {
		detail = stdout
	}
	runes := []rune(detail)
	if len(runes) > 4_000 {
		runes = runes[len(runes)-4_000:]
	}
	return fmt.Sprintf("%s (%s)", harnessExitStatus(output.Status), string(runes))
}

// downloadVerified is Rust's test-only blocking download_verified.
func downloadVerified(rawURL, destination, expected string, environment map[string]string) error {
	return downloadVerifiedAsync(context.Background(), rawURL, destination, expected, environment)
}

func completeInstall(path string, harness core.HarnessKind, selected core.HarnessPin) (bool, error) {
	matches, err := core.ManagedHarnessManifestMatches(path, harness, selected.InstallID)
	if err != nil || !matches {
		return false, err
	}
	return validateEntrypoint(path, selected, harness) == nil, nil
}

// On Windows the lease name is the publication marker. A failed deletion
// leaves no marker, so a later resolver repairs instead of using partial files.
func hasPublishedLease(install string) (bool, error) {
	info, err := os.Stat(filepath.Join(install, core.LeaseFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func completePublishedInstall(path string, harness core.HarnessKind, selected core.HarnessPin) (bool, error) {
	if runtime.GOOS == "windows" {
		published, err := hasPublishedLease(path)
		if err != nil || !published {
			return false, err
		}
	}
	return completeInstall(path, harness, selected)
}

func validateEntrypoint(path string, selected core.HarnessPin, harness core.HarnessKind) error {
	if runtime.GOOS == "windows" && windowsRunsNpmBridge(harness) {
		script, err := windowsBridgeScript(path, harness)
		if err != nil {
			return err
		}
		if !EntrypointIsExecutable(script) {
			return fmt.Errorf("%s installer did not create %s", harness.DisplayName(), script)
		}
		if provider := windowsManagedProvider(path, harness); provider != "" && !EntrypointIsExecutable(provider) {
			return fmt.Errorf("%s installer did not create %s", harness.DisplayName(), provider)
		}
		return nil
	}
	if harness == core.HarnessKindGrok && !grokRuntimeDirReady(path) {
		return fmt.Errorf("%s installer did not unpack its runtime into %s", harness.DisplayName(), filepath.Join(path, "runtime"))
	}
	if runtime.GOOS == "windows" && windowsRunsProvider(harness) {
		provider := windowsManagedProvider(path, harness)
		if !EntrypointIsExecutable(provider) {
			return fmt.Errorf("%s installer did not create %s", harness.DisplayName(), provider)
		}
		return nil
	}
	entries := []string{selected.Entrypoint}
	if selected.CLIEntrypoint != selected.Entrypoint {
		entries = append(entries, selected.CLIEntrypoint)
	}
	for _, entry := range entries {
		entrypoint := filepath.Join(path, entry)
		if !EntrypointIsExecutable(entrypoint) {
			return fmt.Errorf("%s installer did not create executable %s", harness.DisplayName(), entrypoint)
		}
	}
	return nil
}

func EntrypointIsExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0)
}

func openLock(path string) (*os.File, error) {
	file, err := harnessOpenLock(path)
	if err != nil {
		return nil, fmt.Errorf("open managed harness lock %s: %w", path, err)
	}
	return file, nil
}

func openPublishedLease(path string) (*os.File, error) {
	if runtime.GOOS == "windows" {
		return harnessOpenExistingLock(path)
	}
	return openLock(path)
}

// collectObsoleteInstalls collects the obsolete installations in harnessRoot
// under the install lock, the same lock that publishes and repairs them, so a
// collector never removes an installation another process is publishing. It
// skips the pass when an installer holds the lock; the next tick collects.
func collectObsoleteInstalls(harnessRoot, keepInstallID string) error {
	if info, err := os.Stat(harnessRoot); err != nil || !info.IsDir() {
		return nil
	}
	lockHandle, err := openLock(filepath.Join(harnessRoot, installLockFile))
	if err != nil {
		return err
	}
	locked, err := harnessTryLock(lockHandle, false)
	if err != nil {
		lockHandle.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return fmt.Errorf("lock managed harness installer for collection: %w", err)
	}
	if !locked {
		lockHandle.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil
	}
	lock := core.NewFileLock(lockHandle)
	defer lock.Drop()
	return gcHarnessRoot(harnessRoot, keepInstallID)
}

// gcHarnessRoot: the caller holds the install lock for root.
func gcHarnessRoot(root, keepInstallID string) error {
	return gcLeasedDirectories(root, keepInstallID, "managed harness")
}

func AcquireSupervisorLease(path string) (*core.FileLock, error) {
	if runtime.GOOS == "windows" {
		// Serialize with repair and collection from opening the published lease
		// until its shared lock is held; a deleted directory cannot be leased.
		installRoot := filepath.Dir(filepath.Dir(path))
		file, err := openLock(filepath.Join(installRoot, installLockFile))
		if err != nil {
			return nil, err
		}
		lock, err := lockFile(context.Background(), file, false, "managed runtime installer")
		if err != nil {
			return nil, err
		}
		defer lock.Drop()
	}
	var lease *os.File
	var err error
	if runtime.GOOS == "windows" {
		lease, err = harnessOpenExistingLock(path)
	} else {
		lease, err = openLock(path)
	}
	if err != nil {
		return nil, err
	}
	if err := harnessLock(lease, true); err != nil {
		lease.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("lease managed harness for supervisor %s: %w", path, err)
	}
	return core.NewFileLock(lease), nil
}
