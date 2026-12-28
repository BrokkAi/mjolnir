package targets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SuspendIdentityAlive checks the original worker's identity in its target namespace.
func (o Operations) SuspendIdentityAlive(executor core.CommandExecutor, sessionID, root string, worker core.WorkerIdentity, allowUnsupported bool) (bool, error) {
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		return worker.IsAlive()
	}
	args := []string{"identity-alive", "--pid", strconv.FormatUint(uint64(worker.Pid), 10), "--start", strconv.FormatUint(worker.Start, 10)}
	var output core.CommandOutput
	var err error
	_, windows := WindowsTargetOf(o.locator)
	if windows {
		output, err = o.stager.RunWindowsStoreOperation(executor, o.locator, args)
	} else {
		argv := append([]string{root + "/hel", "worker"}, args...)
		var command core.CommandSpec
		command, err = core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, argv, "check suspend worker liveness")
		if err == nil {
			output, err = executor.Execute(&command)
		}
	}
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		if allowUnsupported && !windows {
			return false, nil
		}
		return false, fmt.Errorf("check suspend worker liveness failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	switch string(output.Stdout) {
	case "alive\n":
		return true, nil
	case "dead\n":
		return false, nil
	}
	return false, fmt.Errorf("unexpected worker identity-alive output: %s", core.RustDebugString(core.LossyUTF8(output.Stdout)))
}

// ReadSuspendRecords reads one decision's records in a single target operation.
func (o Operations) ReadSuspendRecords(executor core.CommandExecutor, sessionID, root string, names []string, purpose string) ([]*[]byte, error) {
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.ReadSuspendRecords(root, names)
	}
	if _, ok := WindowsTargetOf(o.locator); ok {
		args := []string{"read-suspend-records", "--root", core.TextForSSH(core.SshHostOsWindows, root)}
		for _, name := range names {
			args = append(args, "--name", name)
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return nil, err
		}
		if output.Status != 0 {
			return nil, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return parseSuspendRecords(output.Stdout, names)
	}
	script := ProbeHelperSh + "read_file() { if [ -e \"$1\" ]; then exec cat -- \"$1\"; fi; exit 44; }\n" +
		"root=$1; shift\nfor file in \"$@\"; do probe \"$file\" read_file \"$root/$file\"; done\nexit 0\n"
	args := []string{"sh", "-c", script, "mj-read-suspend-records", root}
	args = append(args, names...)
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, args, purpose)
	if err != nil {
		return nil, err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return parseSuspendRecords(output.Stdout, names)

}

func parseSuspendRecords(stdout []byte, names []string) ([]*[]byte, error) {
	probes := ParseFramedProbes(stdout, DefaultProbeFrames)
	answers := make([]*[]byte, 0, len(names))
	for _, name := range names {
		frame, present, err := suspendWireFrame(probes, name)
		if err != nil {
			return nil, err
		}
		if present {
			answers = append(answers, &frame)
		} else {
			answers = append(answers, nil)
		}
	}
	return answers, nil
}

// AppendSuspendProbe writes the same framing as the POSIX probe helper.
func AppendSuspendProbe(dst []byte, name string, output []byte, status int) []byte {
	output = bytes.TrimRight(output, "\n")
	dst = fmt.Appendf(dst, "%s %s.stderr\n\n%s\n%s %s.stdout\n", DefaultProbeFrames.Begin, name, DefaultProbeFrames.End, DefaultProbeFrames.Begin, name)
	dst = append(dst, output...)
	return fmt.Appendf(dst, "\n%s\n%s %s %d\n", DefaultProbeFrames.End, DefaultProbeFrames.Status, name, status)
}

// ClearSuspendRecords clears worker suspend records.
func (o Operations) ClearSuspendRecords(executor core.CommandExecutor, sessionID, root string, names []string) error {
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.ClearSuspendRecords(root, names)
	}
	if _, ok := WindowsTargetOf(o.locator); ok {
		args := []string{"clear-suspend-records", "--root", core.TextForSSH(core.SshHostOsWindows, root)}
		for _, name := range names {
			args = append(args, "--name", name)
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("clear worker suspend records failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return nil
	}
	args := []string{"rm", "-f", "--"}
	for _, name := range names {
		args = append(args, root+"/"+name)
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, args, "clear worker suspend records")
	if err != nil {
		return err
	}
	_, err = ExecuteChecked(executor, command)
	return err
}

// WriteSuspendRecord atomically publishes a serialized suspend record.
func (o Operations) WriteSuspendRecord(executor core.CommandExecutor, sessionID, root, name string, value any) error {
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		if windows, ok := WindowsTargetOf(o.locator); ok && windows.Local() {
			body, err := core.SerdeJSON(value)
			if err != nil {
				return err
			}
			return core.WriteSuspendRecord(root, name, body)
		}
		return core.WorkerSuspendWrite(root, name, value)
	}
	path := root + "/" + name
	tmp := path + ".tmp.$$"
	script := fmt.Sprintf("export LC_ALL=C; path=%s; tmp=%s; mkdir -p -- \"$(dirname -- \"$path\")\" && cat > \"$tmp\" && mv -f -- \"$tmp\" \"$path\"", core.PosixQuote(path), core.PosixQuote(tmp))
	body, err := core.SerdeJSON(value)
	if err != nil {
		return err
	}
	if _, ok := WindowsTargetOf(o.locator); ok {
		runner, ok := o.stager.(interface {
			RunWindowsStoreOperationWithInput(core.CommandExecutor, *core.TargetsTargetLocator, []string, []byte) (core.CommandOutput, error)
		})
		if !ok {
			return errors.New("Windows worker does not support record input")
		}
		output, err := runner.RunWindowsStoreOperationWithInput(executor, o.locator, []string{"write-suspend-record", "--root", core.TextForSSH(core.SshHostOsWindows, root), "--name", name, "--size", strconv.Itoa(len(body))}, body)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("write suspend record %s failed (status %d): %s", name, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return nil
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, []string{"sh", "-c", script}, "write suspend record "+name)
	if err != nil {
		return err
	}
	_, err = ExecuteChecked(executor, command.WithSensitiveStdin(body).WithWritesPathAt(o.locator, path))
	return err
}

const suspendReadFileSh = "read_file() { if [ -e \"$1\" ]; then exec cat -- \"$1\"; fi; exit 44; }\n"

func suspendWireFrame(probes map[string]core.CommandOutput, name string) ([]byte, bool, error) {
	frame, ok := probes[name]
	if !ok {
		return nil, false, fmt.Errorf("the suspend record probe returned no answer for %s", name)
	}
	delete(probes, name)
	switch frame.Status {
	case 0:
		return frame.Stdout, true, nil
	case 44:
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("read suspend record %s failed (status %d): %s", name, frame.Status, strings.TrimSpace(core.LossyUTF8(frame.Stderr)))
}

// ReadSuspendOrigins checks acceptance and repository origins in one target operation.
func (o Operations) ReadSuspendOrigins(executor core.CommandExecutor, sessionID, root string, repositories []string) ([]bool, bool, error) {
	const purpose = "read suspend acceptance and checkout origins"
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			result, err := core.ReadSuspendOrigins(root, repositories)
			return result.Origins, result.NotAccepted, err
		}
		args := []string{"suspend-origins", "--root", core.TextForSSH(core.SshHostOsWindows, root)}
		for _, repo := range repositories {
			args = append(args, "--repository", core.TextForSSH(core.SshHostOsWindows, repo))
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return nil, false, err
		}
		if output.Status != 0 {
			return nil, false, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return parseSuspendOrigins(output.Stdout, repositories)
	}
	// An empty URL resets the list, so only the last value can decide
	// presence. Keep its bytes on the host and frame the same marker as
	// the Windows worker. The dot protects trailing newlines from the shell.
	// Only Git's newline and the dot remain for an empty value.
	script := ProbeHelperSh + suspendReadFileSh + `has_origin() {
    value=$(git -C "$1" config --get remote.origin.url && printf .) || return 1
    [ "${#value}" -gt 2 ] && printf origin
}
root=$1; shift
probe accepted read_file "$root/` + core.WorkerSuspendAccepted + `" && exit 0
i=0
for repository in "$@"; do
    probe "origin$i" has_origin "$repository"
    i=$((i + 1))
done
exit 0
`
	args := []string{"sh", "-c", script, "mj-read-suspend-origins", root}
	args = append(args, repositories...)
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, args, purpose)
	if err != nil {
		return nil, false, err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, false, err
	}
	if output.Status != 0 {
		return nil, false, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return parseSuspendOrigins(output.Stdout, repositories)
}

func parseSuspendOrigins(stdout []byte, repositories []string) ([]bool, bool, error) {
	probes := ParseFramedProbes(stdout, DefaultProbeFrames)
	_, accepted, err := suspendWireFrame(probes, "accepted")
	if err != nil {
		return nil, false, err
	}
	if accepted {
		return nil, false, nil
	}
	origins := make([]bool, 0, len(repositories))
	for index := range repositories {
		origin, ok := probes[fmt.Sprintf("origin%d", index)]
		if !ok {
			return nil, false, fmt.Errorf("the origin probe returned no answer for repository %d", index)
		}
		delete(probes, fmt.Sprintf("origin%d", index))
		origins = append(origins, origin.Status == 0 && len(origin.Stdout) != 0)
	}
	return origins, true, nil
}

// PollSuspendWorker checks the original worker and its progress.
func (o Operations) PollSuspendWorker(executor core.CommandExecutor, sessionID, root string, worker core.WorkerIdentity) (core.SuspendPoll, error) {
	const purpose = "wait for suspend worker exit"
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.PollSuspendWorker(root, worker, false)
	}
	if _, ok := WindowsTargetOf(o.locator); ok {
		args := []string{"poll-suspend-worker", "--root", core.TextForSSH(core.SshHostOsWindows, root), "--pid", strconv.FormatUint(uint64(worker.Pid), 10), "--start", strconv.FormatUint(worker.Start, 10)}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return core.SuspendPoll{}, err
		}
		if output.Status != 0 {
			return core.SuspendPoll{}, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return parseSuspendPoll(output.Stdout, root)
	}
	// Each pass polls at the worker's old 100 ms cadence, so one command
	// holds the connection about two seconds. A worker that is still alive
	// then reports its progress and the caller asks again.
	script := ProbeHelperSh + suspendReadFileSh +
		"root=$1; pid=$2; start=$3\nn=0\nwhile [ \"$n\" -lt 20 ]; do\n    probe alive \"$root/hel\" worker identity-alive --pid \"$pid\" --start \"$start\" || exit 0\n    [ \"$out\" = alive ] || exit 0\n    n=$((n + 1))\n    sleep 0.1 2>/dev/null || sleep 1\ndone\nprobe progress read_file \"$root/" + core.WorkerSuspendProgress + "\"\nexit 0\n"
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		o.locator,
		sessionID,
		[]string{
			"sh",
			"-c",
			script,
			"mj-wait-suspend-worker",
			root,
			strconv.FormatUint(uint64(worker.Pid), 10),
			strconv.FormatUint(worker.Start, 10),
		},
		purpose,
	)
	if err != nil {
		return core.SuspendPoll{}, err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return core.SuspendPoll{}, err
	}
	if output.Status != 0 {
		return core.SuspendPoll{}, fmt.Errorf("%s failed (status %d): %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return parseSuspendPoll(output.Stdout, root)
}

func parseSuspendPoll(stdout []byte, root string) (core.SuspendPoll, error) {
	probes := ParseFramedProbes(stdout, DefaultProbeFrames)
	alive, ok := probes["alive"]
	if !ok {
		return core.SuspendPoll{}, errors.New("the suspend worker probe returned no liveness answer")
	}
	delete(probes, "alive")
	if alive.Status != 0 {
		return core.SuspendPoll{}, fmt.Errorf("check suspend worker liveness failed (status %d): %s", alive.Status, strings.TrimSpace(core.LossyUTF8(alive.Stderr)))
	}
	switch string(alive.Stdout) {
	case "dead":
		return core.SuspendPoll{}, nil
	case "alive":
	default:
		return core.SuspendPoll{}, fmt.Errorf("unexpected worker identity-alive output: %s", core.RustDebugString(core.LossyUTF8(alive.Stdout)))
	}
	frame, present, err := suspendWireFrame(probes, "progress")
	if err != nil {
		return core.SuspendPoll{}, err
	}
	if !present {
		return core.SuspendPoll{Alive: true}, nil
	}
	var progress core.SuspendProgress
	err = json.Unmarshal(frame, &progress)
	if err != nil {
		return core.SuspendPoll{}, fmt.Errorf("decode %s/%s: %w", root, core.WorkerSuspendProgress, err)
	}
	return core.SuspendPoll{Alive: true, Progress: &progress}, nil
}

// RequestSuspendQuiescence delivers the durable request on its target.
func (o Operations) RequestSuspendQuiescence(executor core.CommandExecutor, sessionID, root, operation, checkout string, children []string, local func(string, string, string, []string) error) error {
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			return local(root, operation, checkout, children)
		}
		args := []string{"quiesce", "--root", core.TextForSSH(core.SshHostOsWindows, root), "--operation", operation, "--checkout", core.TextForSSH(core.SshHostOsWindows, checkout)}
		for _, child := range children {
			args = append(args, "--child-session", child)
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("request managed checkout process quiescence failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return nil
	}
	args := []string{root + "/hel", "worker", "quiesce", "--root", root, "--operation", operation, "--checkout", checkout}
	for _, child := range children {
		args = append(args, "--child-session", child)
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, args, "request managed checkout process quiescence")
	if err != nil {
		return err
	}
	_, err = ExecuteChecked(executor, command)
	return err
}
