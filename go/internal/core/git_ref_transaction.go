package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"
)

// A snapshot pairs the members with the ownership checks for that scan.
type refSnapshot struct {
	members []WorkerIdentity
	stop    func(WorkerIdentity) error
}

// CaptureGitRefTransaction runs update-ref --stdin with plain ref edits.
// Before start: ok, even a stuck launcher can be stopped as a unit. After
// that, only Git can safely release its locks. Let it abort on EOF, even
// when it takes longer than captureStopGrace to return from the filesystem.
// Never unlink a lock here. Its name may already belong to another writer.
func CaptureGitRefTransaction(ctx context.Context, command *exec.Cmd, edits []byte) (ProcessOutput, error) {
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	prepareOwnedGroup(command)
	child, input, stdout, stderr, err := startPipedTarget(command, true, true, func() bool { return ctx.Err() != nil })
	if err != nil {
		return ProcessOutput{}, err
	}
	diagnostics := pipeCollectorSpawn(stderr)
	go child.watchRefExit()

	ready := make(chan struct{})
	admit := make(chan bool, 1)
	result := make(chan error, 1)
	go func() {
		defer stdout.Close() //nolint:errcheck // read end
		defer input.Close()  //nolint:errcheck // EOF ends the transaction
		result <- exchangeRefEdits(ctx, input, stdout, edits, ready, admit)
	}()

	var owners []WorkerIdentity
	select {
	case <-ready:
		// Include non-exec launchers as well as Git. No transaction hook
		// can have started because no edit has been sent yet.
		var snapshot refSnapshot
		snapshot, err = child.refMembers()
		owners = snapshot.members
		if err == nil && len(owners) == 0 {
			err = errors.New("cannot identify the Git transaction owner")
		}
	case <-ctx.Done():
	case <-child.exited:
	}
	if len(owners) == 0 || err != nil {
		close(admit)
		child.killTree()
	} else {
		admit <- true
		select {
		case <-ctx.Done():
			_ = input.Close()
			err = child.stopRefHelpers(owners)
		case <-child.exited:
		}
	}
	<-child.exited
	child.finishRefExit()
	deadline := time.Now().Add(targetsIODrainTimeout)
	_ = stdout.SetReadDeadline(deadline)
	protocolErr := <-result
	data, readErr := diagnostics.finish("stderr", deadline)
	if err := errors.Join(ctx.Err(), err, readErr, child.err); err != nil {
		return ProcessOutput{}, err
	}
	if child.state.Success() && protocolErr != nil {
		return ProcessOutput{}, protocolErr
	}
	return ProcessOutput{Status: child.state, Stderr: data}, nil
}

func exchangeRefEdits(ctx context.Context, input, output *os.File, edits []byte, ready chan<- struct{}, admit <-chan bool) error {
	reader := bufio.NewReader(output)
	step := func(operation string) error {
		if _, err := io.WriteString(input, operation+"\n"); err != nil {
			return err
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		if line != operation+": ok\n" && line != operation+": ok\r\n" {
			return fmt.Errorf("unexpected git update-ref response %q", line)
		}
		return nil
	}
	if err := step("start"); err != nil {
		return err
	}
	close(ready)
	if !<-admit {
		return errors.New("Git ref transaction did not start")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := input.Write(edits); err != nil {
		return err
	}
	if err := step("prepare"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return step("commit")
}

// Check process state at the same cadence as ContextCancelledWhen.
const refProcessPoll = 25 * time.Millisecond

// A hook can start even during rollback. Repeat until Git exits.
func (c *targetChild) stopRefHelpers(owners []WorkerIdentity) error {
	ticker := time.NewTicker(refProcessPoll)
	defer ticker.Stop()
	var first error
	for {
		snapshot, err := c.refMembers()
		if err != nil && first == nil {
			first = err
		}
		for _, member := range snapshot.members {
			if !slices.Contains(owners, member) {
				if err := snapshot.stop(member); err != nil && first == nil {
					first = err
				}
			}
		}
		select {
		case <-c.exited:
			return first
		case <-ticker.C:
		}
	}
}
