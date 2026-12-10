package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

type activityWriter struct {
	buffer bytes.Buffer
	count  atomic.Uint64
}

func (w *activityWriter) Write(p []byte) (int, error) {
	n, e := w.buffer.Write(p)
	w.count.Add(uint64(n))
	return n, e
}

// RunWithInputActivity owns the process group until it exits or cancellation
// kills it. Activity is sampled from work performed, never from elapsed time.
func RunWithInputActivity(ctx context.Context, command *exec.Cmd, input []byte, output *os.File, activity func()) (ProcessOutput, error) {
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	var stdout, stderr activityWriter
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("create subprocess stdin: %w", err)
	}
	defer stdinRead.Close()
	defer stdinWrite.Close()
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("create subprocess stderr: %w", err)
	}
	defer stderrRead.Close()
	defer stderrWrite.Close()
	var stdoutRead, stdoutWrite *os.File
	if output == nil {
		stdoutRead, stdoutWrite, err = os.Pipe()
		if err != nil {
			return ProcessOutput{}, fmt.Errorf("create subprocess stdout: %w", err)
		}
		defer stdoutRead.Close()
		defer stdoutWrite.Close()
		command.Stdout = stdoutWrite
	} else {
		command.Stdout = output
	}
	command.Stdin = stdinRead
	command.Stderr = stderrWrite
	prepareOwnedGroup(command)
	err = SpawnChild(command)
	// The parent keeps only its ends; descendants may inherit the child ends.
	stdinRead.Close()
	stderrWrite.Close()
	if stdoutWrite != nil {
		stdoutWrite.Close()
	}
	if err != nil {
		return ProcessOutput{}, fmt.Errorf("spawn child process: %w", err)
	}
	job, err := childJobAttach(command.Process)
	if err != nil {
		killAndReap(command)
		return ProcessOutput{}, err
	}
	defer job.close()
	group := NewProcessGroupGuard(command.Process.Pid)
	defer group.Close()
	waited := make(chan waitResult, 1)
	go func() { waited <- waitForExit(command) }()
	inputDone := make(chan error, 1)
	go func() { _, err := stdinWrite.Write(input); stdinWrite.Close(); inputDone <- err }()
	stderrDone := make(chan error, 1)
	go func() { _, err := io.Copy(&stderr, stderrRead); stderrDone <- err }()
	var stdoutDone chan error
	if stdoutRead != nil {
		stdoutDone = make(chan error, 1)
		go func() { _, err := io.Copy(&stdout, stdoutRead); stdoutDone <- err }()
	}
	// This is a sampling period, not a bound on execution.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	sampleCtx, stopSampling := context.WithCancel(ctx)
	var sampled chan map[int]uint64
	defer func() {
		stopSampling()
		if sampled != nil {
			<-sampled
		}
	}()
	// Work is compared per process: a child that exits takes its counters
	// with it, so a group total would fall and hide the next child's work.
	var previousOwn uint64
	var previousGroup map[int]uint64
	seen := false
	var status *os.ProcessState
	var waitErr, inputErr, stdoutErr, stderrErr error
	for waited != nil || inputDone != nil || stdoutDone != nil || stderrDone != nil {
		select {
		case result := <-waited:
			waited = nil
			status = result.state
			waitErr = result.err
			if ctx.Err() == nil && result.state != nil {
				activity()
			}
		case err := <-inputDone:
			inputDone = nil
			inputErr = err
		case err := <-stdoutDone:
			stdoutDone = nil
			stdoutErr = err
		case err := <-stderrDone:
			stderrDone = nil
			stderrErr = err
		case <-ctx.Done():
			group.Kill()
			_ = command.Process.Kill()
			if waited != nil {
				<-waited
				waited = nil
			}
			// Reaping the leader does not wait for inherited pipe ends.
			// Closing ours releases the goroutines even if a detached child
			// retains its copies.
			stdinWrite.Close()
			stderrRead.Close()
			if stdoutRead != nil {
				stdoutRead.Close()
			}
			// Pipe closure can make these operations fail; cancellation is
			// the error reported to the caller.
			if inputDone != nil {
				<-inputDone //nolint:errcheck // Cancellation and pipe closure supersede the pipe error.
			}
			if stdoutDone != nil {
				<-stdoutDone //nolint:errcheck // Cancellation and pipe closure supersede the pipe error.
			}
			if stderrDone != nil {
				<-stderrDone //nolint:errcheck // Cancellation and pipe closure supersede the pipe error.
			}
			return ProcessOutput{}, ctx.Err()
		case <-ticker.C:
			if sampled == nil && waited != nil {
				sampled = make(chan map[int]uint64, 1)
				target := sampled
				go func() { target <- processGroupActivity(sampleCtx, command.Process.Pid) }()
			}
		case groupWork := <-sampled:
			sampled = nil
			own := stdout.count.Load() + stderr.count.Load()
			if output != nil {
				if info, e := output.Stat(); e == nil {
					own += uint64(info.Size())
				}
			}
			advanced := own > previousOwn
			for pid, work := range groupWork {
				if work > previousGroup[pid] {
					advanced = true
				}
			}
			if seen && advanced {
				activity()
			}
			previousOwn, previousGroup = own, groupWork
			seen = true
		}
	}
	if err := ctx.Err(); err != nil {
		return ProcessOutput{}, err
	}
	if waitErr != nil {
		return ProcessOutput{}, fmt.Errorf("wait for child process: %w", waitErr)
	}
	if inputErr != nil && !isBrokenPipe(inputErr) {
		return ProcessOutput{}, fmt.Errorf("write child process stdin: %w", inputErr)
	}
	if stdoutErr != nil {
		return ProcessOutput{}, fmt.Errorf("read child process stdout: %w", stdoutErr)
	}
	if stderrErr != nil {
		return ProcessOutput{}, fmt.Errorf("read child process stderr: %w", stderrErr)
	}
	return ProcessOutput{Status: status, Stdout: stdout.buffer.Bytes(), Stderr: stderr.buffer.Bytes()}, nil
}
