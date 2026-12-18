//go:build unix

package core

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// proxyHelperAlive reports whether the process named in file is running. A
// zombie that nothing has reaped yet counts as gone.
func proxyHelperAlive(t *testing.T, file string) bool {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("the proxy helper never recorded its pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatalf("proxy helper pid %q: %v", text, err)
	}
	state, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	trimmed := strings.TrimSpace(string(state))
	return trimmed != "" && !strings.HasPrefix(trimmed, "Z")
}

func waitForProxyHelper(t *testing.T, file string, wantAlive bool) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if proxyHelperAlive(t, file) == wantAlive {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The shared connection to a host reached through a ProxyCommand or
// ProxyJump reads and writes through a helper that `ssh -f` starts in the
// opener's process group. The executor ends that group when the opener
// exits, which would cut the master's connection a moment after it opened.
// Real sshd and a real helper: the master must survive the opener, and
// `ssh -O exit` must still end it together with its helper.
func TestAMasterBehindAProxyCommandSurvivesItsOpenerAndEndsWithItsHelper(t *testing.T) {
	skipWithoutSSHConnectionSharing(t)
	sharingTestLock.Lock()
	defer sharingTestLock.Unlock()
	sockets := sshSharingSocketDir(t)
	server := startLocalSshd(t, 10, sockets)
	if server == nil {
		t.Log("skipped: this machine has no sshd")
		return
	}
	defer server.stop()
	executors := map[string]CommandExecutor{
		"process":     ProcessExecutor{},
		"cancellable": NewCancellableProcessExecutor(new(atomic.Bool)),
	}
	for name, executor := range executors {
		t.Run(name, func(t *testing.T) {
			helperPid := filepath.Join(sockets, name+".helper")
			port := ""
			for index, arg := range server.ssh.SSHArgs {
				if index > 0 && server.ssh.SSHArgs[index-1] == "-p" {
					port = arg
				}
			}
			ssh := server.ssh.Clone()
			// The helper is what `ProxyJump` starts: an `ssh -W` to the jump host.
			ssh.SSHArgs = append(ssh.SSHArgs, "-o", fmt.Sprintf("ProxyCommand=sh -c 'echo $$ > %s; exec ssh %s -W 127.0.0.1:%s %s'",
				helperPid, strings.Join(server.ssh.SSHArgs, " "), port, server.ssh.Destination))
			socket := filepath.Join(sockets, name+".sock")
			opened, err := ensureMaster(&ssh, socket, executor)
			if err != nil || !opened {
				t.Fatalf("a master behind a proxy command must open and stay up: opened %v, %v", opened, err)
			}
			if !proxyHelperAlive(t, helperPid) {
				t.Fatal("the proxy helper died with the opener's process group")
			}
			exit := exec.Command("ssh", "-O", "exit", "-o", controlPathOption(socket), ssh.Destination)
			if output, err := exit.CombinedOutput(); err != nil {
				t.Fatalf("ssh -O exit: %v: %s", err, output)
			}
			if !waitForProxyHelper(t, helperPid, false) {
				t.Fatal("the proxy helper outlived the master it served")
			}
		})
	}
}

// Cancelling the opener still ends its whole group, helper included, even
// though a finished opener leaves the group alone.
func TestCancellingAMasterOpenerEndsItsProxyHelper(t *testing.T) {
	skipWithoutSSHConnectionSharing(t)
	sharingTestLock.Lock()
	defer sharingTestLock.Unlock()
	directory := sshSharingSocketDir(t)
	helperPid := filepath.Join(directory, "helper")
	// A proxy that never connects keeps the opener in its handshake.
	ssh := SshTarget{
		Destination: "127.0.0.1",
		SSHArgs:     []string{"-F", "/dev/null", "-o", "ProxyCommand=sh -c 'echo $$ > " + helperPid + "; exec sleep 300'"},
	}
	cancelled := new(atomic.Bool)
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(helperPid); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		cancelled.Store(true)
	}()
	command := masterOpenCommand(&ssh, filepath.Join(directory, "master"))
	_, err := NewCancellableProcessExecutor(cancelled).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("the opener must report the cancellation: %v", err)
	}
	if !waitForProxyHelper(t, helperPid, false) {
		t.Fatal("cancelling the opener left its proxy helper running")
	}
}

// A detached command's group outlives it only after a successful exit. An
// opener that fails to authenticate must not leave running what its proxy
// started without `exec`.
func TestAFailedMasterOpenerEndsTheProcessesItsProxyLeftBehind(t *testing.T) {
	skipWithoutSSHConnectionSharing(t)
	sharingTestLock.Lock()
	defer sharingTestLock.Unlock()
	sockets := sshSharingSocketDir(t)
	server := startLocalSshd(t, 10, sockets)
	if server == nil {
		t.Log("skipped: this machine has no sshd")
		return
	}
	defer server.stop()
	// A key that sshd does not accept.
	stranger := filepath.Join(sockets, "stranger")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", stranger).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, output)
	}
	port := ""
	outer := []string{}
	for index, arg := range server.ssh.SSHArgs {
		if index > 0 && server.ssh.SSHArgs[index-1] == "-p" {
			port = arg
		}
		if arg == "-i" || (index > 0 && server.ssh.SSHArgs[index-1] == "-i") {
			continue
		}
		outer = append(outer, arg)
	}
	executors := map[string]CommandExecutor{
		"process":     ProcessExecutor{},
		"cancellable": NewCancellableProcessExecutor(new(atomic.Bool)),
	}
	for name, executor := range executors {
		t.Run(name, func(t *testing.T) {
			helperPid := filepath.Join(sockets, name+".helper")
			ssh := server.ssh.Clone()
			ssh.SSHArgs = append(outer, "-i", stranger, "-o", fmt.Sprintf(
				"ProxyCommand=sh -c 'sleep 300 </dev/null >/dev/null 2>&1 & echo $! > %s; exec ssh %s -W 127.0.0.1:%s %s'",
				helperPid, strings.Join(server.ssh.SSHArgs, " "), port, server.ssh.Destination))
			command := masterOpenCommand(&ssh, filepath.Join(sockets, name+".sock"))
			output, err := executor.Execute(&command)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if output.Status == 0 {
				t.Fatalf("an unauthorised key must fail the opener: %s", output.Stderr)
			}
			if !waitForProxyHelper(t, helperPid, false) {
				t.Fatal("a failed opener left what its proxy started running")
			}
		})
	}
}
