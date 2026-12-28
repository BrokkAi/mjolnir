//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// Two instances share a temporary directory and a speech engine, and each is
// transcribing when one daemon is killed. The next daemon of that instance
// removes the recording the killed one left, and neither the other instance's
// nor the one it is transcribing itself.
func TestTheNextDaemonRemovesTheRecordingACrashedDaemonLeft(t *testing.T) {
	storage, other := upgradeStorage(t), upgradeStorage(t)
	shared := newTempRoot(t, "mj-dictation-test-")
	cache, temporary := filepath.Join(shared, "cache"), filepath.Join(shared, "tmp")
	mustMkdirAll(t, cache, temporary)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("TMPDIR", temporary)
	started, finish := filepath.Join(shared, "started"), filepath.Join(shared, "finish")
	installSpeechEngine(t, cache, fmt.Sprintf(`#!/bin/sh
for recording; do :; done
echo "$recording" >> '%s'
%s
echo '0.000 -- 1.000: hello'
`, started, core.TestShellGate(t, core.PosixQuote(finish))))

	type outcome struct {
		text string
		err  error
	}
	engines := 0
	// transcribe starts a transcription and returns the recording its engine
	// was given.
	transcribe := func(storage *daemonStorage) (string, <-chan outcome) {
		t.Helper()
		endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(filepath.Join(storage.path(), "data")))
		if err != nil {
			t.Fatal(err)
		}
		daemon, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		t.Cleanup(cancel)
		done := make(chan outcome, 1)
		go func() {
			text, err := daemon.TranscribeAudio(ctx, "", silentWAV)
			done <- outcome{text, err}
		}()
		var recordings []string
		waitForManualDaemonReady(t, func() bool {
			select {
			case result := <-done:
				t.Fatalf("the transcription ended early: %q, %v", result.text, result.err)
			default:
			}
			report, _ := os.ReadFile(started)
			recordings = strings.Split(string(report), "\n")
			return len(recordings) == engines+2
		}, "the speech engine did not start")
		engines++
		recording := recordings[engines-1]
		if !exists(recording) {
			t.Fatalf("the engine was given %s, which does not exist", recording)
		}
		return recording, done
	}

	first := startHostDaemon(t, storage)
	startHostDaemon(t, other)
	othersRecording, othersOutcome := transcribe(other)
	crashed, _ := transcribe(storage)

	sendSignal(t, int(first.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(first.Pid) }, "the killed daemon did not exit")
	if !exists(crashed) {
		t.Fatal("the recording was removed without a daemon")
	}
	startHostDaemon(t, storage)
	own, ownOutcome := transcribe(storage)
	waitForManualDaemonReady(t, func() bool { return !exists(filepath.Dir(crashed)) },
		"the next daemon left the crashed daemon's recording on disk")
	for name, recording := range map[string]string{"another instance's": othersRecording, "its own": own} {
		if !exists(recording) {
			t.Errorf("the daemon removed %s recording during its transcription", name)
		}
	}

	mustWrite(t, finish, nil, 0o600)
	for recording, done := range map[string]<-chan outcome{othersRecording: othersOutcome, own: ownOutcome} {
		if result := <-done; result.err != nil || result.text != "hello" {
			t.Errorf("transcription = %q, %v", result.text, result.err)
		}
		if exists(filepath.Dir(recording)) {
			t.Errorf("%s outlived its transcription", recording)
		}
	}
}

// installSpeechEngine puts script in cache as the pinned local speech engine.
func installSpeechEngine(t *testing.T, cache, script string) {
	t.Helper()
	environment := map[string]string{"XDG_CACHE_HOME": cache}
	engine, _, err := harnessinstall.InstalledSpeechRuntime(environment)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := os.ReadFile("../../internal/harnessinstall/assets/speech/runtime.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Platforms map[string]struct{ Libraries []string }
	}
	if err := json.Unmarshal(pinned, &manifest); err != nil {
		t.Fatal(err)
	}
	files := []string{engine.VAD, engine.Encoder, engine.Decoder, engine.Tokens}
	for _, platform := range manifest.Platforms {
		for _, library := range platform.Libraries {
			files = append(files, filepath.Join(filepath.Dir(engine.VAD), filepath.FromSlash(library)))
		}
	}
	for _, file := range files {
		mustMkdirAll(t, filepath.Dir(file))
		mustWrite(t, file, nil, 0o600)
	}
	mustMkdirAll(t, filepath.Dir(engine.Program))
	mustWrite(t, engine.Program, []byte(script), 0o700)
	if _, installed, err := harnessinstall.InstalledSpeechRuntime(environment); err != nil || !installed {
		t.Fatalf("the speech engine fixture is incomplete: %v", err)
	}
}

// silentWAV is a 16 kHz mono 16-bit recording without a sample.
var silentWAV = append([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00"),
	"data\x00\x00\x00\x00"...)
