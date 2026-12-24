package controller

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestParkedSuspendPreflightStartsStoppedContainerBeforeProbe(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "1234567890abcdef1234567890abcdef"
	controller := StoppedPodmanCleanupController(id)
	session := controller.State.Sessions.IndexMut(id)
	session.State = core.SessionStateParked
	workspace, err := core.NewContainerWorkspace(id)
	requireNoError(t, err)
	session.ContainerWorkspace = &workspace
	PersistControllerFixture(&controller)
	admission := store.SessionAdmission(id)
	for _, failStart := range []bool{false, true} {
		var commands []string
		running := false
		probe := errors.New("reached container probe")
		executor := &ctlTestExecutor{}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			commands = append(commands, command.Purpose)
			switch command.Purpose {
			case "check for Mjolnir session container":
				return core.CommandOutput{}, nil
			case "inspect Mjolnir session container":
				state := "exited"
				if running {
					state = "running"
				}
				data, marshalErr := json.Marshal([]any{map[string]any{"Config": map[string]any{"Labels": map[string]any{core.ManagedLabel: "true", core.SessionLabel: id}}, "State": map[string]any{"Status": state}}})
				requireNoError(t, marshalErr)
				return core.CommandOutput{Stdout: data}, nil
			case "start stopped Mjolnir session container":
				if failStart {
					return core.CommandOutput{Status: 1, Stderr: []byte("start refused")}, nil
				}
				running = true
				return core.CommandOutput{}, nil
			case "probe running Mjolnir session container":
				if !running {
					t.Fatalf("probed container before start: %v", commands)
				}
				return core.CommandOutput{}, nil
			default:
				return core.CommandOutput{}, probe
			}
		}
		_, err := controller.PreflightOriginDeltaSuspension(t.Context(), &admission, id, &core.SuspendConsent{}, executor)
		if failStart {
			if err == nil || !strings.Contains(err.Error(), "start refused") {
				t.Fatalf("start error = %v", err)
			}
			if len(commands) != 3 {
				t.Fatalf("commands after failed start: %v", commands)
			}
		} else {
			if !errors.Is(err, probe) {
				t.Fatalf("preflight error = %v, commands %v", err, commands)
			}
			if strings.Contains(err.Error(), "prepare suspend target") {
				t.Fatalf("preflight stopped inside target preparation instead of reaching suspend probe: %v, commands %v", err, commands)
			}
			want := []string{
				"check for Mjolnir session container",
				"inspect Mjolnir session container",
				"start stopped Mjolnir session container",
				"inspect Mjolnir session container",
				"probe running Mjolnir session container",
			}
			if len(commands) < 6 || !slices.Equal(commands[:5], want) {
				t.Fatalf("commands = %v", commands)
			}
			if commands[5] == "probe running Mjolnir session container" {
				t.Fatalf("expected subsequent suspend probe after recovery, got %v", commands)
			}
		}
	}
}
