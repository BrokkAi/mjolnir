// Port of mj-controller/src/migrate/orchestrator.rs.

// Migration orchestration: preflight, streaming, and source cutover.

package controller

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// One `mj migrate` invocation, after argument parsing.
type MigrateOptions struct {
	Destination          string
	SourceHost           *string
	SourceMachineID      *string
	SourceSSHArg         []string
	SSHArg               []string
	DestInstance         *string
	DestDataDir          *string
	DestConfigDir        *string
	RemoteCommand        string
	DryRun               bool
	IncludeLogs          bool
	IncludeSessionwiki   bool
	SkipSessionwiki      bool
	OverwriteSessionwiki bool
	DisconnectLocal      bool
	NoAwsModify          bool
	NoStart              bool
}

// The daemon operations a migration needs from the host command-line
// adapter. The controller owns the cutover, so these hooks keep it from
// depending on `mj-cli`.
//
// A StartGuard that holds a lock implements `Drop()`; the controller calls it
// where Rust drops the guard (`Hooks::rollback`, `Hooks::activated`, and
// when the cutover hooks go out of scope).
type MigrationDaemonControl interface {
	// associated type StartGuard
	DaemonConfiguredForContainer(ctx context.Context) bool
	AcquireStartGuard(ctx context.Context, path string) (any /* Self::StartGuard */, error)
	StopInstanceHolding(ctx context.Context, guard any /* Self::StartGuard */, force bool) (bool, error)
	ConnectOrStartHolding(ctx context.Context, guard any /* Self::StartGuard */) error
}

// The directories where the installers put `mj`, but that OpenSSH's
// non-login `PATH` (`/usr/local/bin:/usr/bin:/bin`) omits: ~/.local/bin, and
// Cargo's bin, where an install from a checkout went before it moved to
// ~/.local/bin and may still be.
const installerBinDirs = "$HOME/.local/bin:$HOME/.cargo/bin"

// The remote command line for `mj migrate-receive`.
//
// A bare executable name is resolved by the remote shell, so add the
// installer directories after the session's own `PATH` entries and before
// running the command. The macOS `path_helper`/Homebrew block stays, because
// the receiver may run on a Mac. An explicit path needs no lookup and is
// passed through unchanged.
func MigrationRemoteCommandLine(remoteCommand string, args []string) string {
	if strings.Contains(remoteCommand, "/") {
		return core.RemoteCommandLine(args)
	}
	script := `PATH="$PATH:` + installerBinDirs + `"; if [ -x /usr/libexec/path_helper ]; then session=$PATH; eval "$(PATH= /usr/libexec/path_helper -s)"; PATH=${session:+$session:}$PATH:/opt/homebrew/bin:/opt/homebrew/sbin; fi; exec "$@"`
	command := []string{"/bin/sh", "-c", script, "sh"}
	command = append(command, args...)
	return core.JoinRemoteCommand(command)
}

// Serve one migration stream on stdin/stdout. The caller supplies the
// destination's daemon-start hook; publication test hooks are reached here.
func RunReceive(startDaemon StartDaemon) error {
	var hook PublicationHook
	if core.TestHooksEnabled() {
		hook = func(step PublicationStep) error {
			switch step {
			case PublicationStepBeforeStoreRename:
				return core.ReachTestHook("migrate_before_store_rename")
			case PublicationStepBeforeStorePlacement:
				return core.ReachTestHook("migrate_before_store_placement")
			default:
				return core.ReachTestHook("migrate_before_unfence")
			}
		}
	}
	data := core.CurrentDataLayout()
	home, ok := core.UserHome()
	if !ok {
		return errors.New("locate home directory")
	}
	sessionwikiDb, err := core.SessionIndexDBPath()
	if err != nil {
		return err
	}
	config := ReceiverConfig{
		DataDir:       data.Root(),
		ConfigDir:     core.CurrentConfigLayout().Root(),
		HomeDir:       home,
		SessionwikiDb: sessionwikiDb,
		StartDaemon:   startDaemon,
		Hook:          hook,
	}
	return RunReceiver(context.Background(), config, os.Stdin, os.Stdout)
}

func bytesToPath(bytesArg []byte) string {
	if runtime.GOOS == "windows" {
		return core.LossyUTF8(bytesArg)
	}
	return string(bytesArg)
}

func openDb(path string) (*store.Connection, error) {
	return store.OpenConnectionReadOnly(path)
}

func configFingerprint(path string) ([]byte, bool, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	digest := sha256.Sum256(contents)
	return digest[:], true, nil
}

// configFingerprintsEqual compares two `Option<[u8; 32]>` the way Rust does.
func configFingerprintsEqual(left *[]byte, right []byte, rightPresent bool) bool {
	if left == nil || !rightPresent {
		return left == nil && !rightPresent
	}
	return bytes.Equal(*left, right)
}

func copiedSSHCredentials(ssh *core.SshConnection, oldConfig string, oldHome string) (bool, error) {
	var identities []string
	if ssh.IdentityFile != nil {
		identities = append(identities, *ssh.IdentityFile)
	}
	identities = append(identities, core.ExtractSSHIdentityArgPaths(ssh.ExtraArgs)...)
	for _, path := range identities {
		path, err := core.ExpandHome(path, &oldHome)
		if err != nil {
			return false, err
		}
		if relative, ok := core.StripNormalPrefix(path, oldConfig); ok && !core.PathStartsWith(relative, "instances") {
			return true, nil
		}
		if _, ok := core.StripNormalPrefix(path, oldHome); ok {
			return true, nil
		}
	}
	for _, path := range core.ExtractSSHKnownHostsArgPaths(ssh.ExtraArgs) {
		path, err := core.ExpandHome(path, &oldHome)
		if err != nil {
			return false, err
		}
		if _, ok := core.StripNormalPrefix(path, core.PathPush(oldConfig, "ec2")); ok {
			return true, nil
		}
	}
	return false, nil
}

func sshTarget(ssh *core.SshConnection) core.SshTarget {
	sshArgs := slices.Clone(ssh.ExtraArgs)
	if ssh.IdentityFile != nil {
		sshArgs = append(sshArgs, "-i", *ssh.IdentityFile)
	}
	destination := ssh.Host
	if ssh.User != nil {
		destination = *ssh.User + "@" + ssh.Host
	}
	return core.SshTarget{Destination: destination, SSHArgs: sshArgs, Os: ssh.Os}
}

func templateSets(config *core.Config) (map[string]map[string]struct{}, map[string]struct{}) {
	local := map[string]map[string]struct{}{}
	remote := map[string]struct{}{}
	for id, target := range config.Targets {
		if localRuntimeTemplate(target) {
			local[id] = map[string]struct{}{target.KindName(): {}}
		} else {
			remote[id] = struct{}{}
		}
	}
	return local, remote
}

func localPlacementRequirements(inventory *store.StoreMigrationInventory) (bool, map[string]struct{}) {
	localKind := func(kind string) bool { return strings.HasPrefix(kind, "local-") || kind == "apple-container" }
	hasLocal := false
	for kind, count := range inventory.SessionTargetsByKind {
		if localKind(kind) && count > 0 {
			hasLocal = true
		}
	}
	for key, count := range inventory.EnvironmentWorkersByKindAndPhase {
		if localKind(key.Kind) && count > 0 {
			hasLocal = true
		}
	}
	engines := map[string]struct{}{}
	for _, candidate := range [][2]string{{"local-podman", "podman"}, {"local-docker", "docker"}} {
		kind, engine := candidate[0], candidate[1]
		used := inventory.SessionTargetsByKind[kind] > 0
		for key, count := range inventory.EnvironmentWorkersByKindAndPhase {
			if key.Kind == kind && count > 0 {
				used = true
			}
		}
		if used {
			engines[engine] = struct{}{}
		}
	}
	return hasLocal, engines
}

func checkMigrationSpace(label string, available *uint64, staged uint64, required uint64, resuming bool) error {
	if available == nil {
		return nil
	}
	total := *available + staged
	if total < staged {
		total = ^uint64(0)
	}
	if total >= required {
		return nil
	}
	if resuming {
		fmt.Fprintf(os.Stderr, "Warning: destination %s disk has %d bytes available and %d bytes staged, below the %d-byte estimate; continuing recovery\n", label, *available, staged, required)
		return nil
	}
	return fmt.Errorf("destination %s disk has %d bytes available and %d bytes staged, estimated %d required", label, *available, staged, required)
}

func defaultMachineID() (core.MachineID, error) {
	host := core.LocalHostName()
	var id strings.Builder
	for _, c := range host {
		switch {
		case c < utf8.RuneSelf && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'):
			id.WriteRune(c)
		case c < utf8.RuneSelf && c >= 'A' && c <= 'Z':
			id.WriteRune(c - 'A' + 'a')
		default:
			id.WriteByte('-')
		}
	}
	text := id.String()
	if len(text) > 64 {
		text = text[:64]
	}
	text = strings.Trim(text, "-")
	if text == "" || text == "local" {
		text = "source"
	}
	return core.NewMachineID(text)
}

func Run(ctx context.Context, args MigrateOptions, daemon MigrationDaemonControl) error {
	data := core.CurrentDataLayout()
	configLayout := core.CurrentConfigLayout()
	if err := core.EnsureMayControlStore(data.Root(), "migrate this Mjolnir store"); err != nil {
		return err
	}
	initialDigest, initialPresent, err := configFingerprint(configLayout.ConfigTOML())
	if err != nil {
		return err
	}
	var initialConfigSHA256 *[]byte
	if initialPresent {
		initialConfigSHA256 = &initialDigest
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	digest, present, err := configFingerprint(configLayout.ConfigTOML())
	if err != nil {
		return err
	}
	if !configFingerprintsEqual(initialConfigSHA256, digest, present) {
		return errors.New("config.toml changed while loading; re-run mj migrate")
	}
	if config.Daemon.Runtime == core.DaemonRuntimeSsh {
		return errors.New("run mj migrate on the daemon host")
	}
	if config.Daemon.Runtime == core.DaemonRuntimePodman || config.Daemon.Runtime == core.DaemonRuntimeDocker || daemon.DaemonConfiguredForContainer(ctx) {
		return errors.New("container-hosted daemons cannot migrate")
	}
	if strings.HasPrefix(args.Destination, "-") {
		return errors.New("SSH destination cannot start with '-'")
	}
	var dest core.SshTarget
	switch machine := config.Machines[core.MachineID(args.Destination)].(type) {
	case core.MachineSsh:
		dest = sshTarget(&machine.SSH)
	case nil:
		dest = core.SshTarget{Destination: args.Destination, SSHArgs: []string{}}
	default:
		return errors.New("destination machine is not an SSH host")
	}
	if strings.HasPrefix(dest.Destination, "-") {
		return errors.New("SSH destination cannot start with '-'")
	}
	dest.SSHArgs = append(dest.SSHArgs, args.SSHArg...)
	argv := []string{args.RemoteCommand}
	if args.DestInstance != nil {
		argv = append(argv, "--instance", *args.DestInstance)
	}
	argv = append(argv, "migrate-receive")
	if args.DestDataDir != nil {
		if !utf8.ValidString(*args.DestDataDir) {
			return errors.New("destination data path is not UTF-8")
		}
		argv = append(argv, "--data-dir", *args.DestDataDir)
	}
	if args.DestConfigDir != nil {
		if !utf8.ValidString(*args.DestConfigDir) {
			return errors.New("destination config path is not UTF-8")
		}
		argv = append(argv, "--config-dir", *args.DestConfigDir)
	}
	sshArgs := []string{
		"-T",
		"-o",
		"ClearAllForwardings=yes",
		"-o",
		"BatchMode=yes",
		"-o",
		"ControlMaster=no",
		"-o",
		"ControlPath=none",
	}
	if args.DryRun {
		// A dry run must not accept or update keys in the caller's home.
		sshArgs = append(sshArgs, "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no")
		fmt.Fprintln(os.Stderr, "Dry run uses existing SSH host keys and does not update them.")
	}
	sshArgs = append(sshArgs, dest.SSHArgs...)
	sshArgs = append(sshArgs, dest.Destination, MigrationRemoteCommandLine(args.RemoteCommand, argv))
	child, err := core.SupervisedPipeChildSpawn(exec.Command("ssh", sshArgs...))
	if err != nil {
		return err
	}
	// Rust drops the child on every exit: its process group goes with it.
	defer child.Close()
	stdout := child.TakeStdout()
	if stdout == nil {
		return errors.New("SSH stdout")
	}
	stdin := child.TakeStdin()
	if stdin == nil {
		return errors.New("SSH stdin")
	}
	stream := NewMigrationStream[io.Reader, io.Writer](stdout, stdin)
	result := runStream(ctx, &args, sourceSnapshot{
		config:              config,
		data:                data,
		configLayout:        configLayout,
		initialConfigSHA256: initialConfigSHA256,
	}, daemon, dest.Destination, stream)
	// The stream is consumed: closing both ends is what lets the SSH
	// process, and so the receiver, see the end of input.
	_ = stdin.Close()
	_ = stdout.Close()
	state, waitErr := child.Wait(ctx)
	stderr := strings.TrimSpace(core.LossyUTF8(child.Stderr()))
	if stderr != "" {
		fmt.Fprintln(os.Stderr, stderr)
	}
	if result != nil {
		return result
	}
	if waitErr != nil {
		return waitErr
	}
	if !state.Success() {
		return errors.New("SSH receiver exited unsuccessfully")
	}
	return nil
}

type probeRequest = struct {
	V0 string
	V1 *async.OneshotSender[async.Result[bool]]
}

func migrationFenceNote(stageID string) string {
	return "mj migrate stage=" + stageID
}

type sourceSnapshot struct {
	config              core.Config
	data                core.DataLayout
	configLayout        core.ConfigLayout
	initialConfigSHA256 *[]byte
}

func runStream(ctx context.Context, args *MigrateOptions, source sourceSnapshot, daemon MigrationDaemonControl, destinationSSH string, stream MigrationStream[io.Reader, io.Writer]) error {
	config := source.config
	data := source.data
	configLayout := source.configLayout
	initialConfigSHA256 := source.initialConfigSHA256
	hello, err := stream.Hello(ctx)
	if err != nil {
		return err
	}
	fence, err := store.ReadConfiguredStoreFence()
	if err != nil {
		return err
	}
	var resuming *store.StoreFenceRecord
	switch status := hello.DestinationStatus.(type) {
	case DestinationStatusResumablePublication:
		switch {
		case fence != nil && fence.MatchesSnapshot(&status.ExpectedFence):
			resuming = fence
		case fence != nil:
			return fence.Refusal(data.Root())
		default:
			fmt.Fprintln(os.Stderr, "Destination holds an unfinished migration attempt; it will be cleaned up before publishing.")
		}
	case DestinationStatusEmpty:
		if fence != nil {
			if fence.Destination == args.Destination && hello.StageID != nil && fence.Note != nil && *fence.Note == migrationFenceNote(*hello.StageID) {
				fmt.Fprintf(os.Stderr, "Source is already fenced for this migration staging %s; resuming cutover.\n", args.Destination)
				resuming = fence
			} else {
				return fence.Refusal(data.Root())
			}
		}
	default:
		if fence != nil {
			return fence.Refusal(data.Root())
		}
	}
	sourceHost := core.LocalHostName()
	if args.SourceHost != nil {
		sourceHost = *args.SourceHost
	}
	if strings.HasPrefix(sourceHost, "-") {
		return errors.New("source SSH destination cannot start with '-'")
	}
	if args.SourceHost != nil {
		last := (*args.SourceHost)[strings.LastIndex(*args.SourceHost, "@")+1:]
		if _, ok := parseIPAddress(last); ok {
			fmt.Fprintln(os.Stderr, "Warning: --source-host is an IP address; use a stable SSH name if possible")
		}
	}
	requests := make(chan probeRequest)
	sourceConfig := config
	oldData := data.Root()
	oldConfig := configLayout.Root()
	oldHome, ok := core.UserHome()
	if !ok {
		return errors.New("locate source home")
	}
	newHome := hello.HomeDir
	newData := hello.DataDir
	newConfig := hello.ConfigDir
	inspectHost := sourceHost
	type inspected struct {
		preflight MigrationPreflight
		err       error
	}
	inspect := core.SpawnBlockingIn(ctx, func() inspected {
		connection, err := openDb(core.PathPush(oldData, "mj.sqlite3"))
		if err != nil {
			return inspected{err: err}
		}
		defer connection.Close()
		cache := map[string]bool{}
		preflight, err := InspectPreflight(connection, &sourceConfig, oldData, oldConfig, oldHome, newHome, newData, newConfig, inspectHost,
			func(path string) (bool, error) {
				key := pathSetKey(path)
				if value, ok := cache[key]; ok {
					return value, nil
				}
				reply, response := async.NewOneshot[async.Result[bool]]()
				select {
				case requests <- probeRequest{V0: path, V1: reply}:
				case <-ctx.Done():
					return false, fmt.Errorf("destination path probe stopped: %w", ctx.Err())
				}
				result, err := response.Recv(ctx)
				if err != nil {
					return false, fmt.Errorf("destination path probe stopped: %w", err)
				}
				if result.Err != nil {
					return false, result.Err
				}
				cache[key] = result.Value
				return result.Value, nil
			})
		return inspected{preflight: preflight, err: err}
	})
	var preflight MigrationPreflight
wait:
	for {
		select {
		case <-inspect.Done():
			result, err := inspect.Join(ctx)
			if err != nil {
				return fmt.Errorf("join migration preflight: %w", err)
			}
			if result.err != nil {
				return result.err
			}
			preflight = result.preflight
			break wait
		case request := <-requests:
			var reply async.Result[bool]
			found, err := stream.ProbePaths(ctx, []string{request.V0})
			if err != nil {
				reply.Err = err
			} else if value, present := found[request.V0]; present {
				reply.Value = value
			} else {
				reply.Err = errors.New("destination omitted path probe")
			}
			request.V1.Send(reply)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(preflight.Preconditions.Blockers) != 0 {
		return fmt.Errorf("migration is blocked:\n%s", strings.Join(preflight.Preconditions.Blockers, "\n"))
	}
	localTemplates, remoteTemplates := templateSets(&config)
	inventory := &preflight.Inventory
	localPlacements, neededEngines := localPlacementRequirements(inventory)
	configuredLocalTemplates := len(localTemplates) != 0
	if !(args.DisconnectLocal || args.SourceHost != nil || !(localPlacements || configuredLocalTemplates)) {
		return errors.New("local sessions, environments or templates require --source-host; use --disconnect-local if retiring this host")
	}
	_, wikiExists := statExists(preflight.SessionwikiDb)
	var migrateWiki bool
	switch {
	case args.SkipSessionwiki:
		migrateWiki = false
	case args.IncludeSessionwiki:
		if !wikiExists {
			return fmt.Errorf("session history index does not exist: %s", preflight.SessionwikiDb)
		}
		migrateWiki = true
	default:
		_, named := core.InstanceName()
		migrateWiki = !named && args.DestInstance == nil && wikiExists
	}
	_, resumablePublication := hello.DestinationStatus.(DestinationStatusResumablePublication)
	resumingPublication := resuming != nil && resumablePublication
	if migrateWiki && !(resumingPublication || hello.SessionwikiStatus != SessionWikiStatusExisting || args.OverwriteSessionwiki) {
		return errors.New("destination session history index already exists; use --overwrite-history or --skip-history")
	}
	var sourceUser *string
	sourceName := sourceHost
	if at := strings.LastIndex(sourceHost, "@"); at >= 0 {
		user := sourceHost[:at]
		sourceUser = &user
		sourceName = sourceHost[at+1:]
	}
	if sourceName == "" || strings.HasPrefix(sourceName, "-") || strings.ContainsFunc(sourceName, unicode.IsSpace) ||
		(sourceUser != nil && (*sourceUser == "" || strings.Contains(*sourceUser, "@"))) {
		return errors.New("invalid --source-host SSH destination")
	}
	sourceSSH := core.SshConnection{
		Host:         sourceName,
		User:         sourceUser,
		IdentityFile: nil,
		ExtraArgs:    slices.Clone(args.SourceSSHArg),
	}
	var machineID core.MachineID
	if args.SourceMachineID != nil {
		machineID, err = core.NewMachineID(*args.SourceMachineID)
	} else {
		machineID, err = defaultMachineID()
	}
	if err != nil {
		return err
	}
	if machineID.IsLocal() {
		return errors.New("source machine ID cannot be local")
	}
	if _, taken := config.Machines[machineID]; taken {
		return fmt.Errorf("source machine ID %s already exists; choose --source-machine-id", machineID)
	}
	for _, machine := range config.Machines {
		if configured, ok := machine.(core.MachineSsh); ok && sshConnectionsEqual(&configured.SSH, &sourceSSH) {
			return errors.New("the source SSH connection is already configured")
		}
	}
	var sourceProbe *SourceProbe
	if !args.DisconnectLocal && (localPlacements || args.SourceHost != nil) {
		raw, err := os.ReadFile(data.InstanceIdentity())
		if err != nil {
			return err
		}
		if !utf8.Valid(raw) {
			return errors.New("stream did not contain valid UTF-8")
		}
		sourceProbe = &SourceProbe{
			SSH:              sshTarget(&sourceSSH),
			DataRoot:         data.Root(),
			ExpectedIdentity: strings.TrimSpace(string(raw)),
			Engines:          append([]string{}, slices.Sorted(maps.Keys(neededEngines))...),
		}
	}
	probedSource := sourceProbe != nil
	probedEngines := map[string]struct{}{}
	if probedSource {
		probedEngines = neededEngines
	}
	thirdHosts := []core.SshTarget{}
	for _, id := range sortedKeys(config.Machines) {
		if machine, ok := config.Machines[id].(core.MachineSsh); ok {
			copied, err := copiedSSHCredentials(&machine.SSH, oldConfig, oldHome)
			if err != nil {
				return err
			}
			if copied {
				fmt.Fprintf(os.Stderr, "Skipping preflight SSH probe for machine %s: its SSH credentials will be copied during migration\n", id)
			} else {
				thirdHosts = append(thirdHosts, sshTarget(&machine.SSH))
			}
		}
	}
	destinationIP := publicDestinationIPv4(destinationSSH)
	if destinationIP != nil {
		for index := range preflight.EC2Resources {
			resource := preflight.EC2Resources[index]
			ip := destinationIP
			type ingress struct {
				check Ec2IngressCheck
				err   error
			}
			joined, err := core.SpawnBlockingIn(ctx, func() ingress {
				client := DefaultAwsCliEc2Client()
				check, err := CheckEC2Ingress(&client, &resource, ip, false)
				return ingress{check, err}
			}).Join(ctx)
			if err != nil {
				return fmt.Errorf("join EC2 ingress check: %w", err)
			}
			if joined.err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not check EC2 SSH ingress for %s in %s (%s); verify that %s/32 is allowed before proceeding\n",
					resource.InstanceID, resource.Region, strings.Join(core.ErrorChain(joined.err), ": "), ip)
				continue
			}
			check := joined.check
			if check.Admitted {
				continue
			}
			fmt.Fprintf(os.Stderr, "Warning: EC2 instance %s does not allow SSH from %s\n", check.InstanceID, ip)
			if args.DryRun || args.NoAwsModify || !term.IsTerminal(os.Stdin.Fd()) {
				continue
			}
			fmt.Fprint(os.Stderr, "Authorize SSH ingress for this instance? [y/N] ")
			answer, err := readTerminalLine(ctx)
			if err != nil {
				return err
			}
			answer = strings.TrimSpace(answer)
			if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
				continue
			}
			found := slices.IndexFunc(preflight.EC2Resources, func(r Ec2Resource) bool { return r.InstanceID == check.InstanceID })
			if found < 0 {
				return errors.New("EC2 resource disappeared")
			}
			authorize := preflight.EC2Resources[found]
			authorized, err := core.SpawnBlockingIn(ctx, func() error {
				client := DefaultAwsCliEc2Client()
				_, err := CheckEC2Ingress(&client, &authorize, ip, true)
				return err
			}).Join(ctx)
			if err != nil {
				return fmt.Errorf("join EC2 ingress authorization: %w", err)
			}
			if authorized != nil {
				return authorized
			}
		}
	} else {
		for _, resource := range preflight.EC2Resources {
			fmt.Fprintf(os.Stderr, "Warning: destination public IPv4 is unknown; check EC2 SSH ingress for %s in %s\n", resource.InstanceID, resource.Region)
		}
	}
	probe, err := stream.ProbeSSH(ctx, ProbeSshRequest{ReadOnly: args.DryRun, Source: sourceProbe, ThirdHosts: thirdHosts})
	if err != nil {
		return err
	}
	if len(probe.Failures) != 0 {
		return fmt.Errorf("destination SSH probes failed:\n%s", strings.Join(probe.Failures, "\n"))
	}
	copyOptional := core.Classification{Kind: core.ClassificationKnown, Action: core.MigrateActionCopyOptional}
	var dataSize uint64
	for _, entry := range preflight.DataEntries {
		if (args.IncludeLogs || entry.Classification != copyOptional) &&
			!(!migrateWiki && core.PathEqual(preflight.SessionwikiDb, core.PathPush(data.Root(), "sessionwiki/index.db")) && core.PathEqual(entry.Path, "sessionwiki")) {
			dataSize += entry.SizeBytes
		}
	}
	var configSize uint64
	for _, entry := range preflight.ConfigEntries {
		if args.IncludeLogs || entry.Classification != copyOptional {
			configSize += entry.SizeBytes
		}
	}
	if err := checkMigrationSpace("data", hello.AvailableBytesData, hello.StagedBytesData, dataSize, resuming != nil); err != nil {
		return err
	}
	if err := checkMigrationSpace("config", hello.AvailableBytesConfig, hello.StagedBytesConfig, configSize, resuming != nil); err != nil {
		return err
	}
	if migrateWiki {
		metadata, err := os.Stat(preflight.SessionwikiDb)
		if err != nil {
			return err
		}
		if err := checkMigrationSpace("Session history index", hello.AvailableBytesSessionwiki, hello.StagedBytesSessionwiki, uint64(metadata.Size()), resuming != nil); err != nil {
			return err
		}
	}
	wikiAction := "skip"
	if migrateWiki {
		wikiAction = "migrate"
	}
	fmt.Fprintf(os.Stderr, "Destination data: %s\nDestination config: %s\nDestination home: %s\nSession history index: %s\n",
		hello.DataDir, hello.ConfigDir, hello.HomeDir, wikiAction)
	fmt.Fprintf(os.Stderr, "Estimated data: %d bytes; configuration: %d bytes\n", dataSize, configSize)
	for _, homeCopy := range preflight.HomeCopies {
		fmt.Fprintf(os.Stderr, "Copy home path: %s -> %s\n", homeCopy.Source, homeCopy.Destination)
	}
	for _, warning := range preflight.Warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
	}
	if args.DryRun {
		if err := stream.Done(ctx); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Dry run complete")
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate migration pin helper: %w", err)
	}
	plan := SenderPlan{
		DataDir:                data.Root(),
		ConfigDir:              configLayout.Root(),
		SessionwikiDb:          preflight.SessionwikiDb,
		HomeCopies:             slices.Clone(preflight.HomeCopies),
		DereferenceConfigPaths: preflight.DereferenceConfigPaths,
		IncludeLogs:            args.IncludeLogs,
		MigrateSessionwiki:     migrateWiki,
		WarmBasePass:           true,
		PinCommand: func(path string) *exec.Cmd {
			return exec.Command(executable, "migrate-pin", "--db", path)
		},
	}
	// Move the buffered stream out without rebuilding either buffer.
	sender := stream.IntoSender(plan)
	cutover := &hooks[MigrationDaemonControl]{
		daemon:              daemon,
		config:              config,
		data:                data,
		configLayout:        configLayout,
		initialConfigSHA256: initialConfigSHA256,
		sourceHost:          sourceSSH,
		machineID:           machineID,
		destinationLabel:    args.Destination,
		localTemplates:      localTemplates,
		remoteTemplates:     remoteTemplates,
		migrateWiki:         migrateWiki,
		overwriteWiki:       args.OverwriteSessionwiki,
		noStart:             args.NoStart,
		disconnectLocal:     args.DisconnectLocal,
		probedSource:        probedSource,
		probedEngines:       probedEngines,
		resuming:            resuming,
	}
	// Rust drops the hooks with the stream: a guard the cutover left behind
	// is released here.
	defer cutover.dropGuards()
	phase, err := sender.Phase1WithHello(ctx, hello)
	if err != nil {
		return err
	}
	if core.TestHooksEnabled() {
		joined, err := core.SpawnBlockingIn(ctx, func() error {
			return core.ReachTestHook("migrate_after_phase1")
		}).Join(ctx)
		if err != nil {
			return fmt.Errorf("join migration test hook: %w", err)
		}
		if joined != nil {
			return joined
		}
	}
	outcome, err := sender.Phase2(ctx, phase, cutover)
	if err != nil {
		return err
	}
	summary := &outcome.Summary
	sessionwiki := "skipped"
	if summary.Sessionwiki {
		sessionwiki = "migrated"
	}
	daemonStarted := "not started"
	if outcome.DaemonStarted {
		daemonStarted = "started"
	}
	fmt.Fprintf(os.Stderr, "Migration activated: %d sessions, %d environments, %d targets, %d environment workers, %d moves and %d pinned memory keys rewritten; %d home paths and %d data entries copied; session history index %s; destination daemon %s\n",
		summary.Store.Sessions,
		summary.Store.Environments,
		summary.Store.SessionTargets,
		summary.Store.EnvironmentWorkers,
		summary.Store.Moves,
		summary.Store.PinnedMemoryKeys,
		summary.HomeTargets,
		summary.DataEntries,
		sessionwiki,
		daemonStarted)
	for _, warning := range summary.Warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
	}
	return nil
}

type hooks[D MigrationDaemonControl] struct {
	daemon              D
	config              core.Config
	data                core.DataLayout
	configLayout        core.ConfigLayout
	initialConfigSHA256 *[]byte
	sourceHost          core.SshConnection
	machineID           core.MachineID
	destinationLabel    string
	localTemplates      map[string]map[string]struct{}
	remoteTemplates     map[string]struct{}
	migrateWiki         bool
	overwriteWiki       bool
	noStart             bool
	disconnectLocal     bool
	probedSource        bool
	probedEngines       map[string]struct{}
	resuming            *store.StoreFenceRecord
	wroteFence          bool
	stoppedDaemon       bool
	startGuard          any /* D::StartGuard */
	storeGuard          *ControllerStoreGuard
	workerRoots         []string
}

// dropStartGuard is `self.start_guard.take()`: the guard is dropped, which
// releases the daemon start lock it holds.
func (h *hooks[D]) dropStartGuard() {
	guard := h.startGuard
	h.startGuard = nil
	if dropper, ok := guard.(interface{ Drop() }); ok {
		dropper.Drop()
	}
}

// dropStoreGuard is `self.store_guard.take()`.
func (h *hooks[D]) dropStoreGuard() {
	guard := h.storeGuard
	h.storeGuard = nil
	if guard != nil {
		guard.Drop()
	}
}

// dropGuards releases what the cutover still holds, as dropping the Rust
// `Hooks` does; the store guard goes first, as the fields are declared.
func (h *hooks[D]) dropGuards() {
	h.dropStoreGuard()
	h.dropStartGuard()
}

// Rust: `CutoverHooks::stop_and_lock`.
func (h *hooks[D]) StopAndLock(ctx context.Context) error {
	guard, err := h.daemon.AcquireStartGuard(ctx, h.data.DaemonStartLock())
	if err != nil {
		return err
	}
	h.startGuard = guard
	if h.resuming == nil {
		stopped, err := h.daemon.StopInstanceHolding(ctx, h.startGuard, false)
		if err != nil {
			return err
		}
		h.stoppedDaemon = stopped
	}
	type acquired struct {
		guard *ControllerStoreGuard
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() acquired {
		guard, err := ControllerStoreGuardAcquire()
		return acquired{guard, err}
	}).Join(ctx)
	if err != nil {
		return fmt.Errorf("join controller lock: %w", err)
	}
	if joined.err != nil {
		return joined.err
	}
	h.storeGuard = joined.guard
	return nil
}

// Rust: `CutoverHooks::recheck`.
func (h *hooks[D]) Recheck(ctx context.Context, pinnedUserVersion int64) error {
	digest, present, err := configFingerprint(h.configLayout.ConfigTOML())
	if err != nil {
		return err
	}
	if !configFingerprintsEqual(h.initialConfigSHA256, digest, present) {
		return errors.New("config.toml changed during Phase 1 pre-sync; re-run mj migrate so preflight and copied files match the updated configuration")
	}
	if _, journaled := statExists(h.data.ConfigRenameJournal()); journaled {
		return errors.New("finish the pending configuration rename before migrating")
	}
	connection, err := openDb(h.data.Database())
	if err != nil {
		return err
	}
	defer connection.Close()
	var version int64
	if err := connection.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != pinnedUserVersion || version != store.StoreSchemaVersion {
		return errors.New("source store schema changed during migration")
	}
	inventory, err := store.InspectMigrationInventory(connection)
	if err != nil {
		return err
	}
	localPlacementsNow, neededEnginesNow := localPlacementRequirements(&inventory)
	if !h.disconnectLocal {
		if localPlacementsNow && !h.probedSource {
			return errors.New("a local session or environment appeared during Phase 1 pre-sync; re-run mj migrate with --source-host so destination connectivity is verified")
		}
		for _, engine := range slices.Sorted(maps.Keys(neededEnginesNow)) {
			if _, probed := h.probedEngines[engine]; !probed {
				return fmt.Errorf("a local %s session or environment appeared during Phase 1 pre-sync; re-run mj migrate so destination connectivity and %s availability are verified", engine, engine)
			}
		}
	}
	remoteTemplates := unionSets(h.remoteTemplates, inventory.RemoteTemplateIDs)
	check, err := store.InspectMigrationPreconditionsWithTemplates(connection, h.data.Root(), h.localTemplates, remoteTemplates)
	if err != nil {
		return err
	}
	if len(check.Blockers) != 0 {
		return fmt.Errorf("migration is blocked at cutover:\n%s", strings.Join(check.Blockers, "\n"))
	}
	return nil
}

// Rust: `CutoverHooks::fence`.
func (h *hooks[D]) Fence(ctx context.Context, stageID *string) (store.StoreFenceRecord, error) {
	if h.resuming != nil {
		actual, err := store.ReadConfiguredStoreFence()
		if err != nil {
			return store.StoreFenceRecord{}, err
		}
		if actual == nil {
			return store.StoreFenceRecord{}, errors.New("source fence disappeared")
		}
		if !actual.MatchesSnapshot(h.resuming) {
			return store.StoreFenceRecord{}, errors.New("source fence changed during migration")
		}
		if actual.Note != nil && strings.HasPrefix(*actual.Note, "mj migrate stage=") {
			if stageID == nil || *actual.Note != migrationFenceNote(*stageID) {
				return store.StoreFenceRecord{}, errors.New("destination staging identity changed during migration")
			}
		}
		return *actual, nil
	}
	existing, err := store.ReadConfiguredStoreFence()
	if err != nil {
		return store.StoreFenceRecord{}, err
	}
	if existing != nil {
		return store.StoreFenceRecord{}, errors.New("source became fenced during cutover")
	}
	if stageID == nil {
		return store.StoreFenceRecord{}, errors.New("destination did not provide a staging identity")
	}
	note := migrationFenceNote(*stageID)
	fence, previous, err := store.FenceConfiguredStore(h.destinationLabel, &note)
	if err != nil {
		return store.StoreFenceRecord{}, err
	}
	h.wroteFence = true
	if previous != nil {
		return store.StoreFenceRecord{}, errors.New("source became fenced during cutover")
	}
	if core.TestHooksEnabled() {
		joined, err := core.SpawnBlockingIn(ctx, func() error {
			return core.ReachTestHook("migrate_after_fence")
		}).Join(ctx)
		if err != nil {
			return store.StoreFenceRecord{}, fmt.Errorf("join migration test hook: %w", err)
		}
		if joined != nil {
			return store.StoreFenceRecord{}, joined
		}
	}
	return fence, nil
}

// Rust: `CutoverHooks::clear_fence`.
func (h *hooks[D]) ClearFence(ctx context.Context) error {
	if h.wroteFence {
		if _, err := store.UnfenceConfiguredStore(); err != nil {
			return err
		}
		h.wroteFence = false
	}
	return nil
}

// Rust: `CutoverHooks::build_commit`.
func (h *hooks[D]) BuildCommit(ctx context.Context, fence *store.StoreFenceRecord, destination *HelloAck, homeTargets []HomeTarget) (CommitPublication, error) {
	memoryKeys, err := CaptureFencedPinnedMemoryKeys(h.data.Database(), fence, &h.config)
	if err != nil {
		return CommitPublication{}, err
	}
	connection, err := openDb(h.data.Database())
	if err != nil {
		return CommitPublication{}, err
	}
	defer connection.Close()
	inventory, err := store.InspectMigrationInventory(connection)
	if err != nil {
		return CommitPublication{}, err
	}
	remoteTemplates := unionSets(h.remoteTemplates, inventory.RemoteTemplateIDs)
	rows, err := connection.Query("SELECT session_id,workspace FROM session_targets WHERE kind='local-bare' " +
		"UNION SELECT worker_session_id,workspace FROM environment_workers WHERE kind='local-bare'")
	if err != nil {
		return CommitPublication{}, err
	}
	defer rows.Close()
	var workerRoots []string
	for rows.Next() {
		var id string
		var workspace any
		if err := rows.Scan(&id, &workspace); err != nil {
			return CommitPublication{}, err
		}
		switch value := workspace.(type) {
		case nil:
			workerRoots = append(workerRoots, h.data.WorkerRoot(id))
		case []byte:
			workerRoots = append(workerRoots, bytesToPath(value))
		default:
			return CommitPublication{}, errors.New("invalid column type at index: 1, name: workspace")
		}
	}
	if err := rows.Err(); err != nil {
		return CommitPublication{}, err
	}
	h.workerRoots = workerRoots
	home, ok := core.UserHome()
	if !ok {
		return CommitPublication{}, errors.New("locate source home")
	}
	return CommitPublication{
		RewriteSpec: store.MigrationRewriteSpec{
			ExpectedFence:     *fence,
			OldDataRoot:       h.data.Root(),
			NewDataRoot:       destination.DataDir,
			OldConfigRoot:     h.configLayout.Root(),
			NewConfigRoot:     destination.ConfigDir,
			OldHome:           home,
			NewHome:           destination.HomeDir,
			RemoteTemplateIDs: slices.Sorted(maps.Keys(remoteTemplates)),
			SourceSSH:         h.sourceHost,
			SourceMachineID:   h.machineID,
			SourceTemplates:   store.SourceTemplateMap{},
			PinnedMemoryKeys:  memoryKeys,
			StagedSessionsDir: "",
		},
		ConfigRewriteSpec: StagedConfigRewriteSpec{
			OldConfigRoot:            h.configLayout.Root(),
			NewConfigRoot:            destination.ConfigDir,
			OldHome:                  home,
			NewHome:                  destination.HomeDir,
			SourceMachineID:          h.machineID,
			SourceSSH:                h.sourceHost,
			HistoricalLocalTemplates: inventory.LocalTemplateKinds,
		},
		HomeTargets:          append([]HomeTarget{}, homeTargets...),
		MigrateSessionwiki:   h.migrateWiki,
		OverwriteSessionwiki: h.overwriteWiki,
		StartDaemon:          !h.noStart,
	}, nil
}

// Rust: `CutoverHooks::rollback`.
func (h *hooks[D]) Rollback(ctx context.Context) error {
	h.dropStoreGuard()
	var result error
	if h.stoppedDaemon && h.resuming == nil {
		if h.startGuard == nil {
			return errors.New("missing daemon start guard")
		}
		result = h.daemon.ConnectOrStartHolding(ctx, h.startGuard)
	}
	h.dropStartGuard()
	return result
}

// Rust: `CutoverHooks::activated`.
func (h *hooks[D]) Activated(ctx context.Context, summary *PublicationSummary) error {
	for _, root := range h.workerRoots {
		if _, err := DetachCodexAuthSymlink(root); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not detach Codex login at %s: %s\n", root, strings.Join(core.ErrorChain(err), ": "))
		}
	}
	h.dropStoreGuard()
	h.dropStartGuard()
	return nil
}

// statExists is `Path::exists`: whether the path can be inspected, following
// symlinks, and what was found.
func statExists(path string) (os.FileInfo, bool) {
	metadata, err := os.Stat(path)
	return metadata, err == nil
}

// parseIPAddress is `IpAddr::from_str` on text.
func parseIPAddress(text string) (net.IP, bool) {
	ip := net.ParseIP(text)
	return ip, ip != nil
}

// publicDestinationIPv4 is the destination's IPv4 address when the SSH
// destination (after any `user@`) is one and it is a public address, the only
// kind an EC2 security group can admit; nil otherwise.
func publicDestinationIPv4(destinationSSH string) net.IP {
	host := destinationSSH[strings.LastIndex(destinationSSH, "@")+1:]
	address, ok := parseIPv4(host)
	if !ok {
		return nil
	}
	ip := net.IPv4(byte(address>>24), byte(address>>16), byte(address>>8), byte(address))
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return nil
	}
	return ip
}

// readTerminalLine reads one line from standard input without blocking
// cancellation.
func readTerminalLine(ctx context.Context) (string, error) {
	type line struct {
		text string
		err  error
	}
	result, err := core.SpawnBlockingIn(ctx, func() line {
		text, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return line{text, err}
	}).Join(ctx)
	if err != nil {
		return "", err
	}
	return result.text, result.err
}

// unionSets is `a.union(&b).cloned().collect()`.
func unionSets(left, right map[string]struct{}) map[string]struct{} {
	union := make(map[string]struct{}, len(left)+len(right))
	for value := range left {
		union[value] = struct{}{}
	}
	for value := range right {
		union[value] = struct{}{}
	}
	return union
}
