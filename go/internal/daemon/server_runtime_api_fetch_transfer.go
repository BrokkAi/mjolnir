// Port of mj-daemon/src/server_runtime/api/fetch_transfer.rs.

// Fetch payloads stay on disk. Dropping an async transfer cancels its child
// processes; an unfinished durable fetch is replayed by the next daemon.

package daemon

import (
	"context"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The SSH host a locator's commands run on; `None` for a local target.
func remoteSSH(locator *core.TargetsTargetLocator) *core.SshTarget {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs remote_ssh")
}

// `worker fetch` on the source. A remote payload crosses the wire compressed;
// the gzip is a no-op for a local target.
func readCommand(layout controller.SessionExportLayout, session string, binaryArg string, arguments []string) (core.CommandSpec, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs read_command")
}

// `worker store-fetch` arguments up to, not including, the payload's `--source`.
func storeBaseArguments(session string) []string {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs store_base_arguments")
}

// `worker store-fetch` on the parent. A file payload crosses the wire
// compressed; a directory is already a Deflate zip, so gzip would only cost
// CPU.
func storeCommand(layout controller.SessionExportLayout, parent string, session string, fetched *checkpoint.FetchedPath) (core.CommandSpec, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs store_command")
}

// One fetch attempt: its spool and the executor's result for the command.
// Keeping the spool with the result lets the staging decision see the same
// error chain the executor reported.
type fetchAttempt struct {
	spool  *os.File
	output sessionruntime.Result[core.CommandOutput]
}

func fetchTransferFetchAttempt(layout *controller.SessionExportLayout, session string, binaryArg string, arguments []string, executor core.CommandExecutor) (fetchAttempt, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs fetch_attempt")
}

func finishFetch(attempt fetchAttempt) (checkpoint.FetchedPath, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs finish_fetch")
}

// Read one path, staging the control worker and retrying with a fresh spool
// when the root's own `hel` is missing or too old to know `fetch`.
func fetchWithStager(layout *controller.SessionExportLayout, session string, arguments []string, executor core.CommandExecutor, stager targets.ControlWorkerStager) (checkpoint.FetchedPath, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs fetch_with_stager")
}

func read(ctx context.Context, session string, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs read")
}

// [`read`] with an explicit stager, so the missing-`hel` fallback is
// testable without installing a worker build.
func readWithStager(ctx context.Context, session string, path string, mode checkpoint.FetchMode, stager targets.ControlWorkerStager) (checkpoint.FetchedPath, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs read_with_stager")
}

func fetchTransferStore(ctx context.Context, parent string, session string, fetched checkpoint.FetchedPath) ([]byte, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs store")
}

// Fetch `path` of `session` into `parent` without the payload crossing the
// daemon, when both sessions run on the same remote SSH host. `Ok(None)` means
// they do not (a local target stays on the local path), so the caller reads
// and stores through the daemon instead. On success the value is the stdout of
// the destination's `worker store-fetch`.
func tryTransferSameSSHHost(ctx context.Context, parent string, session string, path string) ([]byte, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs try_transfer_same_ssh_host")
}

// `<worker_root>/hel worker <arguments>` as the SSH host runs it: directly on
// a bare host, through the engine's `exec -i` for a container.
func hostWorkerArgv(locator *core.TargetsTargetLocator, session string, arguments []string) ([]string, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs host_worker_argv")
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
// the host cannot run [`SPOOL_TO_STORE`].
const noPerlExit int32 = 71

const noPerlSentinel = "__mj_fetch_no_perl__"

// The result of the same-host script. A host without perl and `JSON::PP`
// cannot do the fetch there, which is not a failure: `None` sends the caller
// down the daemon-routed path, which needs neither.
func sameHostOutcome(output core.CommandOutput) ([]byte, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs same_host_outcome")
}

// The script that runs `source` and `destination` back to back on one host:
// the source's output lands in a private temporary file, then feeds the
// destination. Both are argv vectors for that host. The payload never leaves
// the machine. A host without perl and `JSON::PP` is refused up front, before
// anything is spooled. A refusal (`EXPORT_REFUSED_EXIT_CODE`) is passed through with
// its output; any other source failure exits with the source's status.
func sameHostFetchScript(source []string, destination []string) string {
	panic("unported: mj-daemon/src/server_runtime/api/fetch_transfer.rs same_host_fetch_script")
}
