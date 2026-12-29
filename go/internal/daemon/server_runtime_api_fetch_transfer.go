// Port of mj-daemon/src/server_runtime/api/fetch_transfer.rs.

// Fetch payloads stay on disk. Dropping an async transfer cancels its child
// processes; an unfinished durable fetch is replayed by the next daemon.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// exportErrorOf is err when it is a refusal or already an ExportErrorFailed,
// and ExportErrorFailed otherwise (Rust's `?` through `From<anyhow::Error>`).
func exportErrorOf(err error) error {
	if _, ok := core.RefusalOf(err); ok {
		return err
	}
	var exportError server.ExportErrorFailed
	if errors.As(err, &exportError) {
		return err
	}
	return server.ExportErrorFailed{Err: err}
}

// The same-host pipeline requires a POSIX SSH host; Windows uses daemon streams.
func sameHostPipelineSSH(locator *core.TargetsTargetLocator) *core.SshTarget {
	if _, windows := targets.WindowsTargetOf(locator); windows {
		return nil
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		return locator.SSH
	default:
		if endpoint, found := locator.ContainerEndpoint(); found {
			return endpoint.SSH
		}
		return nil
	}
}

// `worker fetch` on the source. Windows SSH uses direct commands and cannot
// wrap them in the POSIX gzip pipeline.
func readCommand(layout controller.SessionExportLayout, session string, binaryArg string, arguments []string) (core.CommandSpec, error) {
	command, err := workerCommandSpecFor(&layout, session, binaryArg, arguments, "session file fetch")
	if err != nil {
		return core.CommandSpec{}, err
	}
	if _, windows := targets.WindowsTargetOf(&layout.Backend); !windows {
		command = command.GzipSSHStdout()
	}
	return command, nil
}

// `worker store-fetch` arguments up to, not including, the payload's `--source`.
func storeBaseArguments(session string) []string {
	return []string{"store-fetch", "--session", session}
}

// fetchSourceForStore maps a source path into an argument the destination's
// worker store-fetch can turn into a unique location on its filesystem.
// Windows-to-POSIX maps the Windows drive (such as C:) or network share (such
// as //server/share) to the first POSIX components. Windows-to-Windows keeps a
// drive path as it is, and puts a network path below the reserved name
// windowsStoreFetchNetwork, because the destination drops the volume: this
// keeps the server and share, so two shares stay apart and a share root still
// has a name. POSIX-to-Windows passes
// through only conservatively Windows-safe lowercase components and digests
// every other component, because a Windows volume treats / and \ alike, folds
// case, and alters reserved or trailing-dot/space names. Every destination gets
// checkpoint.FetchComponent's names, because its command line must be text, and
// stores the copy under them as they are. The original source stays with the
// daemon.
func fetchSourceForStore(source string, sourceOS, destinationOS core.SshHostOs) (string, error) {
	absolute := sourceOS == core.SshHostOsWindows && core.IsAbsoluteForSSH(core.SshHostOsWindows, source)
	// A verbatim drive or UNC path names the same volume as its ordinary
	// spelling.
	windowsPath := core.WindowsPathWithoutVerbatimPrefix(core.TextForSSH(core.SshHostOsWindows, source))
	switch {
	case sourceOS == core.SshHostOsWindows && destinationOS == core.SshHostOsPosix:
		if !absolute {
			return "", fmt.Errorf("Windows fetch source is not a drive or network path: %s", source)
		}
		return checkpoint.FetchComponents(strings.ReplaceAll(windowsPath, `\`, "/"), "/"), nil
	case sourceOS == core.SshHostOsPosix && destinationOS == core.SshHostOsWindows:
		parts := strings.Split(source, "/")
		for index, part := range parts {
			if part != "" {
				parts[index] = windowsStoreFetchComponent(part)
			}
		}
		return strings.Join(parts, "/"), nil
	case sourceOS == core.SshHostOsWindows:
		if share, network := strings.CutPrefix(windowsPath, `\\`); absolute && network {
			return windowsStoreFetchNetwork + `\` + checkpoint.FetchComponents(share, `\`), nil
		}
		return checkpoint.FetchComponents(source, `/\`), nil
	default:
		return checkpoint.FetchComponents(source, "/"), nil
	}
}

// windowsStoreFetchNetwork is the first name of a fetched network path on a
// Windows destination. It has checkpoint.FetchDigestPrefix, which
// checkpoint.FetchComponent never leaves on a name of the source, and is not a
// digest, so no drive path's names can spell it.
const windowsStoreFetchNetwork = checkpoint.FetchDigestPrefix + "unc"

// windowsStoreFetchComponent keeps a component only when it is conservatively
// safe on Windows and already lowercase; otherwise it replaces it with a
// reserved prefix and the SHA-256 digest of the exact component.
func windowsStoreFetchComponent(name string) string {
	if windowsStoreFetchComponentSafe(name) {
		return name
	}
	return checkpoint.FetchComponentDigest(name)
}

func windowsStoreFetchComponentSafe(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 251 || checkpoint.FetchComponent(name) != name {
		return false
	}
	if name[0] == ' ' || name[len(name)-1] == ' ' || name[len(name)-1] == '.' {
		return false
	}
	for index := 0; index < len(name); index++ {
		character := name[index]
		switch {
		case 'a' <= character && character <= 'z',
			'0' <= character && character <= '9',
			character == '.', character == '_', character == '-', character == ' ':
		default:
			return false
		}
	}
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	switch stem {
	case "con", "prn", "aux", "nul", "clock$":
		return false
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) &&
		'0' <= stem[3] && stem[3] <= '9' {
		return false
	}
	return true
}

func restoreFetchSource(body []byte, source string) ([]byte, error) {
	var saved checkpoint.SavedFetch
	if err := json.Unmarshal(body, &saved); err != nil {
		return nil, fmt.Errorf("decode the saved fetch: %w", err)
	}
	saved.Source = source
	return json.Marshal(saved)
}

// `worker store-fetch` on the parent. A file payload crosses the wire
// compressed; a directory is already a Deflate zip, so gzip would only cost
// CPU.
func storeCommand(layout controller.SessionExportLayout, parent string, session string, fetched *checkpoint.FetchedPath, source string) (core.CommandSpec, error) {
	arguments := storeBaseArguments(session)
	arguments = append(arguments, "--source", source, "--length", strconv.FormatUint(fetched.Len(), 10))
	if fetched.Kind == checkpoint.FetchedKindDirectory {
		arguments = append(arguments, "--directory")
	}
	command, err := workerCommandSpec(layout, parent, arguments, "session fetched file storage")
	if err != nil {
		return core.CommandSpec{}, err
	}
	if _, windows := targets.WindowsTargetOf(&layout.Backend); !windows && fetched.Kind == checkpoint.FetchedKindFile {
		return command.GzipSSHStdin(), nil
	}
	return command, nil
}

// One fetch attempt: its spool and the executor's result for the command.
// Keeping the spool with the result lets the staging decision see the same
// error chain the executor reported. The attempt owns the spool: finishFetch
// hands it to the fetched path, and an attempt that is dropped closes it.
type fetchAttempt struct {
	spool  *os.File
	output async.Result[core.CommandOutput]
}

func fetchTransferFetchAttempt(layout *controller.SessionExportLayout, session string, binaryArg string, arguments []string, executor core.CommandExecutor) (fetchAttempt, error) {
	command, err := readCommand(*layout, session, binaryArg, slices.Clone(arguments))
	if err != nil {
		return fetchAttempt{}, err
	}
	spool, err := checkpoint.CreateFetchSpool()
	if err != nil {
		return fetchAttempt{}, err
	}
	output, err := core.ExecuteCommandToFile(executor, &command, spool)
	return fetchAttempt{spool: spool, output: async.Result[core.CommandOutput]{Value: output, Err: err}}, nil
}

func finishFetch(attempt fetchAttempt) (checkpoint.FetchedPath, error) {
	spool := attempt.spool
	output, err := attempt.output.Value, attempt.output.Err
	if err != nil {
		spool.Close() //nolint:errcheck // already failing; the earlier error is reported
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		spool.Close() //nolint:errcheck // already failing; the earlier error is reported
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	if output.Status == checkpoint.ExportRefusedExitCode {
		// Precondition refusals contain a diagnostic, never a payload.
		diagnostic, err := io.ReadAll(spool)
		if err != nil {
			spool.Close() //nolint:errcheck // already failing; the earlier error is reported
			return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
		}
		output.Stdout = append(output.Stdout, diagnostic...)
	}
	if output.Status != 0 {
		spool.Close() //nolint:errcheck // already failing; the earlier error is reported
		_, err := workerOutput(output, "session file fetch")
		if err == nil {
			panic("a failing worker status is an error")
		}
		return checkpoint.FetchedPath{}, err
	}
	// FetchedPathReadFrom takes the spool, closing it on failure.
	fetched, err := checkpoint.FetchedPathReadFrom(spool)
	if err != nil {
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	return *fetched, nil
}

// Read one path, staging the control worker and retrying with a fresh spool
// when the root's own `hel` is missing or too old to know `fetch`.
func fetchWithStager(layout *controller.SessionExportLayout, session string, arguments []string, executor core.CommandExecutor, stager targets.ControlWorkerStager) (checkpoint.FetchedPath, error) {
	first, err := fetchTransferFetchAttempt(layout, session, "hel", arguments, executor)
	if err != nil {
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	if executor.CancellationRequested() {
		return finishFetch(first)
	}
	root, err := core.WorkerRoot(&layout.Backend, session)
	if err != nil {
		first.spool.Close() //nolint:errcheck // already failing; the earlier error is reported
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	stage, err := shouldStageControlWorker(executor, &layout.Backend, root, "session file fetch", first.output)
	if err != nil {
		first.spool.Close() //nolint:errcheck // already failing; the earlier error is reported
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	if !stage || executor.CancellationRequested() {
		return finishFetch(first)
	}
	// The first spool holds at most a diagnostic from a command that did not
	// run; the retry gets its own so an absent `hel` cannot leak into it.
	first.spool.Close() //nolint:errcheck // anonymous spool discarded for the retry; its contents are not used
	if err := stager.StageControlWorker(executor, &layout.Backend, session, root); err != nil {
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{
			Err: fmt.Errorf("stage the current worker in %s for the session file fetch: %w", root, err),
		}
	}
	second, err := fetchTransferFetchAttempt(layout, session, targets.ControlWorkerName, arguments, executor)
	if err != nil {
		return checkpoint.FetchedPath{}, server.ExportErrorFailed{Err: err}
	}
	return finishFetch(second)
}

// fetchExecutor is the executor of one export step: its child processes stop
// when ctx ends, which stands for the Rust future being dropped (its cancel
// token's drop guard).
func fetchExecutor(ctx context.Context) core.CancellableProcessExecutor {
	return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
}

// readLinesRemote runs `worker read-lines` on the source and returns its
// standard output: one bounded JSON slice, small enough to read directly
// rather than through a spool. The staging retry is workerCommandStaging's,
// fetch's: an older `hel` without the subcommand answers clap's usage
// failure, the control worker is staged beside the root, and the command
// retries through it.
func readLinesRemote(ctx context.Context, layout controller.SessionExportLayout, session string, arguments []string) ([]byte, error) {
	return readLinesRemoteStaged(ctx, layout, session, arguments, workerstaging.ControlWorker{})
}

// [`readLinesRemote`] with an explicit stager, so the missing-`hel` fallback
// is testable without installing a worker build.
func readLinesRemoteStaged(ctx context.Context, layout controller.SessionExportLayout, session string, arguments []string, stager targets.ControlWorkerStager) ([]byte, error) {
	return workerCommandStaging(ctx, layout, session, arguments, "session file read", nil, stager)
}

func read(ctx context.Context, session string, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
	return readWithStager(ctx, session, path, mode, workerstaging.ControlWorker{})
}

// [`read`] with an explicit stager, so the missing-`hel` fallback is
// testable without installing a worker build.
func readWithStager(ctx context.Context, session string, path string, mode checkpoint.FetchMode, stager targets.ControlWorkerStager) (checkpoint.FetchedPath, error) {
	outcome, err := exportBlocking(ctx, "session file fetch", func() (async.Result[checkpoint.FetchedPath], error) {
		executor := fetchExecutor(ctx)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return async.Result[checkpoint.FetchedPath]{}, err
		}
		layout, err := loaded.SessionExportLayout(session, executor)
		if err != nil {
			return async.Result[checkpoint.FetchedPath]{}, err
		}
		arguments, err := fetchArguments(&layout, path, mode)
		if err != nil {
			return async.Result[checkpoint.FetchedPath]{Err: exportErrorOf(err)}, nil
		}
		fetched, err := fetchWithStager(&layout, session, arguments, executor, stager)
		fetched.SourceOS = layout.Backend.HostOS()
		return async.Result[checkpoint.FetchedPath]{Value: fetched, Err: err}, nil
	})
	if err != nil {
		return checkpoint.FetchedPath{}, err
	}
	return outcome.Value, outcome.Err
}

func fetchTransferStore(ctx context.Context, parent string, session string, fetched checkpoint.FetchedPath) ([]byte, error) {
	outcome, err := exportBlocking(ctx, "session fetched file storage", func() (async.Result[[]byte], error) {
		executor := fetchExecutor(ctx)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return async.Result[[]byte]{}, err
		}
		layout, err := loaded.SessionExportLayout(parent, executor)
		if err != nil {
			return async.Result[[]byte]{}, err
		}
		source, err := fetchSourceForStore(fetched.Path, fetched.SourceOS, layout.Backend.HostOS())
		if err != nil {
			return async.Result[[]byte]{}, err
		}
		command, err := storeCommand(layout, parent, session, &fetched, source)
		if err != nil {
			return async.Result[[]byte]{}, err
		}
		output, err := executor.ExecuteWithStdin(&command, fetched.Reader())
		if err != nil {
			return async.Result[[]byte]{}, err
		}
		body, err := workerOutput(output, "session fetched file storage")
		if err != nil || source == fetched.Path {
			return async.Result[[]byte]{Value: body, Err: err}, nil
		}
		body, err = restoreFetchSource(body, fetched.Path)
		return async.Result[[]byte]{Value: body, Err: err}, nil
	})
	if err != nil {
		return nil, err
	}
	return outcome.Value, outcome.Err
}

// sameHostTransfer is the inner result of the same-host fetch: the stdout of
// the destination's `worker store-fetch`, or `found` false when the two
// sessions do not share an SSH host.
type sameHostTransfer struct {
	body  []byte
	found bool
}

// Fetch `path` of `session` into `parent` without the payload crossing the
// daemon, when both sessions run on the same remote SSH host. `Ok(None)` means
// they do not (a local target stays on the local path), so the caller reads
// and stores through the daemon instead. On success the value is the stdout of
// the destination's `worker store-fetch`.
func tryTransferSameSSHHost(ctx context.Context, parent string, session string, path string) ([]byte, bool, error) {
	outcome, err := exportBlocking(ctx, "session same-host file fetch", func() (async.Result[sameHostTransfer], error) {
		executor := fetchExecutor(ctx)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		source, err := loaded.SessionExportLayout(session, executor)
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		destination, err := loaded.SessionExportLayout(parent, executor)
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		sourceSSH, destinationSSH := sameHostPipelineSSH(&source.Backend), sameHostPipelineSSH(&destination.Backend)
		if sourceSSH == nil || destinationSSH == nil {
			return async.Result[sameHostTransfer]{}, nil
		}
		if !sshTargetsEqual(sourceSSH, destinationSSH) {
			return async.Result[sameHostTransfer]{}, nil
		}
		fetch, err := fetchArguments(&source, path, checkpoint.FetchMode{})
		if err != nil {
			return async.Result[sameHostTransfer]{Err: exportErrorOf(err)}, nil
		}
		sourceArgv, err := hostWorkerArgv(&source.Backend, session, fetch)
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		destinationArgv, err := hostWorkerArgv(&destination.Backend, parent, storeBaseArguments(session))
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		command := sameHostFetchCommand(sourceSSH, sourceArgv, &destination.Backend, destinationArgv)
		output, err := executor.Execute(&command)
		if err != nil {
			return async.Result[sameHostTransfer]{}, err
		}
		body, found, err := sameHostOutcome(output)
		return async.Result[sameHostTransfer]{Value: sameHostTransfer{body: body, found: found}, Err: err}, nil
	})
	if err != nil {
		return nil, false, err
	}
	if outcome.Err != nil {
		return nil, false, outcome.Err
	}
	return outcome.Value.body, outcome.Value.found, nil
}

// sameHostFetchCommand runs sameHostFetchScript on ssh's host. destination is
// where destinationArgv writes.
func sameHostFetchCommand(ssh *core.SshTarget, sourceArgv []string, destination *core.TargetsTargetLocator, destinationArgv []string) core.CommandSpec {
	return core.SSHCommandOwned(core.SshTrafficClassBulk, ssh,
		[]string{"sh", "-c", sameHostFetchScript(sourceArgv, destinationArgv), "mj-same-host-fetch"}).
		WithPurpose("session same-host file fetch").
		WithWriterAt(destination)
}

// sshTargetsEqual is `SshTarget`'s derived equality.
func sshTargetsEqual(left, right *core.SshTarget) bool {
	return left.Destination == right.Destination && slices.Equal(left.SSHArgs, right.SSHArgs)
}

// `<worker_root>/hel worker <arguments>` as the SSH host runs it: directly on
// a bare host, through the engine's `exec -i` for a container.
func hostWorkerArgv(locator *core.TargetsTargetLocator, session string, arguments []string) ([]string, error) {
	root, err := core.WorkerRoot(locator, session)
	if err != nil {
		return nil, err
	}
	argv := append([]string{root + "/hel", "worker"}, arguments...)
	endpoint, found := locator.ContainerEndpoint()
	if !found {
		return argv, nil
	}
	exec := core.DrainedContainerExec(endpoint.Engine, endpoint.ContainerID, argv)
	return append([]string{exec.Program}, exec.Args...), nil
}

// Reads the spool's header line and hands the payload that follows it to the
// destination command as stdin, with no further copy: the file offset is the
// start of the payload. A `length` the header promised but the spool does not
// hold (a full disk, a dying source) is an error before the destination runs.
// Perl is the one scripting tool that decodes the JSON header, seeks and
// `exec`s without a second process in between. Any failure exits 70.
const spoolToStore = `use strict; use warnings; use JSON::PP;
BEGIN { $SIG{__DIE__} = sub { return if $^S; print STDERR $_[0]; exit 70 } }
my ($spool, $separator, @base) = @ARGV;
die "usage: spool -- command
" unless defined $separator && $separator eq '--' && @base;
open(my $fh, '<:raw', $spool) or die "open the fetch spool: $!
";
my $line = <$fh>;
die "the fetched path has no header line
" unless defined $line;
my $header = eval { JSON::PP->new->utf8->decode($line) };
die "decode fetched path header: $@" unless ref $header eq 'HASH';
my $kind = $header->{kind};
die "unexpected fetched kind
" unless defined $kind && ($kind eq 'file' || $kind eq 'directory');
die "the fetched path header has no path
" unless defined $header->{path};
if (defined $header->{encoded_path} || $header->{path} =~ m{(?:^|/)mj-fetch-}i) {
    print STDERR "` + noPerlSentinel + `";
    exit 71;
}
my $offset = tell($fh);
my $actual = (stat($fh))[7] - $offset;
die "incomplete fetch transfer: expected $header->{length} bytes, received $actual
"
    if defined $header->{length} && $actual != $header->{length};
sysseek($fh, $offset, 0) or die "seek the fetch spool: $!
";
open(STDIN, '<&', $fh) or die "attach the fetch spool: $!
";
my $path = $header->{path};
utf8::encode($path);
my @command = (@base, '--source', $path, '--length', $actual,
    $kind eq 'directory' ? ('--directory') : ());
exec { $command[0] } @command or die "exec $command[0]: $!
";
`

// Exit status the script reports, with [`NO_PERL_SENTINEL`] on stderr, when
// the host cannot run [`SPOOL_TO_STORE`], when the source failed other than
// by refusing, or when the resolved path has a name that
// checkpoint.FetchComponent replaces. The daemon maps those names, and one
// name must land in one place whichever way it was fetched.
const noPerlExit int32 = 71

const noPerlSentinel = "__mj_fetch_no_perl__"

// The result of the same-host script. A fetch that the host cannot do itself
// is not a failure: `None` sends the caller down the daemon-routed path.
func sameHostOutcome(output core.CommandOutput) ([]byte, bool, error) {
	if int32(output.Status) == noPerlExit && strings.Contains(string(output.Stderr), noPerlSentinel) {
		slog.Debug("the host cannot do this fetch itself; fetching through the daemon")
		return nil, false, nil
	}
	body, err := workerOutput(output, "session same-host file fetch")
	if err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// sameHostFetchTemplate is the script of `same_host_fetch_script` with its
// `format!` arguments left as `{name}`. It answers in English, for
// core.ReportsNoSpace.
const sameHostFetchTemplate = `export LC_ALL=C
perl -MJSON::PP -e 1 >/dev/null 2>&1 || { printf '{no_perl}\n' >&2; exit {no_perl_exit}; }
umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/mj-fetch-XXXXXX") || exit 125
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
status=$({
    { {source} 4>&-; printf '%s\n' "$?" >&4; } | tee -- "$tmp/spool" >/dev/null
} 4>&1) || exit 125
if [ "$status" -eq {refused} ]; then
    cat -- "$tmp/spool"
    exit {refused}
fi
[ "$status" -eq 0 ] || { printf '{no_perl}\n' >&2; exit {no_perl_exit}; }
perl -e {program} "$tmp/spool" -- {destination}
`

// The script that runs `source` and `destination` back to back on one host:
// the source's output lands in a private temporary file, then feeds the
// destination. Both are argv vectors for that host. The payload never leaves
// the machine. A host without perl and `JSON::PP` is refused up front, before
// anything is spooled. A refusal (`EXPORT_REFUSED_EXIT_CODE`) is passed through
// with its output. Any other source failure is handed back the same way before
// the destination runs: the source's worker may be missing or too old for the
// command, and only the daemon's route decides that and can stage a worker
// (shouldStageControlWorker), so a status from this script never stands for
// it. A failure that persists fails again on that route. A refusal is the
// worker's own answer: the script runs only on POSIX hosts, where a command
// that could not start exits 126 or 127, or 125 from an engine. A spool that the host cannot
// create or write ends with 125, as core.CommandSpec.InContainer asks, and `tee`
// names it.
func sameHostFetchScript(source []string, destination []string) string {
	quote := func(argv []string) string {
		words := make([]string, len(argv))
		for i, word := range argv {
			words[i] = core.PosixQuote(word)
		}
		return strings.Join(words, " ")
	}
	return strings.NewReplacer(
		"{source}", quote(source),
		"{destination}", quote(destination),
		"{program}", core.PosixQuote(spoolToStore),
		"{no_perl}", noPerlSentinel,
		"{no_perl_exit}", strconv.Itoa(int(noPerlExit)),
		"{refused}", strconv.Itoa(checkpoint.ExportRefusedExitCode),
	).Replace(sameHostFetchTemplate)
}
