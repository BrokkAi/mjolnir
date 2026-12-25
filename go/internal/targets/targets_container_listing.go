// Port of mj-targets/src/targets/container_listing.rs.
//
// Reading the sessions Mjolnir manages out of a container engine's listing.

package targets

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ManagedSession is one managed container in a listing: the session it is
// labelled for, the name the engine lists it under, and the instance label that
// created it when the container carries one. A session can have more than one
// container, because a Move creates its destination under a name of its own
// (core.MoveResourceName).
type ManagedSession struct {
	SessionID string
	Container string
	Instance  *string
}

// compareManagedSessions orders by session, then container, then with no
// instance before any instance.
func compareManagedSessions(left, right ManagedSession) int {
	if order := cmp.Or(strings.Compare(left.SessionID, right.SessionID), strings.Compare(left.Container, right.Container)); order != 0 {
		return order
	}
	switch {
	case left.Instance == nil && right.Instance == nil:
		return 0
	case left.Instance == nil:
		return -1
	case right.Instance == nil:
		return 1
	}
	return cmp.Compare(*left.Instance, *right.Instance)
}

// ManagedSessionsFromContainerJSON is the managed containers in a listing,
// sorted and without duplicates. stdout is a stream of JSON values.
func ManagedSessionsFromContainerJSON(stdout []byte) ([]ManagedSession, error) {
	decoder := json.NewDecoder(bytes.NewReader(stdout))
	var values []any
	for {
		var value any
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse container list JSON: %w", err)
		}
		values = append(values, value)
	}
	sessions := []ManagedSession{}
	for _, value := range values {
		collectManagedSessions(value, &sessions)
	}
	slices.SortFunc(sessions, compareManagedSessions)
	sessions = slices.CompactFunc(sessions, func(left, right ManagedSession) bool {
		return compareManagedSessions(left, right) == 0
	})
	return sessions, nil
}

func collectManagedSessions(value any, sessions *[]ManagedSession) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			collectManagedSessions(item, sessions)
		}
	case map[string]any:
		for _, labelKey := range []string{"Labels", "labels"} {
			labels, ok := value[labelKey]
			if !ok {
				continue
			}
			managed, ok := labelValue(labels, core.ManagedLabel)
			if !ok || managed != "true" {
				continue
			}
			if session, ok := labelValue(labels, core.SessionLabel); ok {
				entry := ManagedSession{SessionID: session, Container: containerListedName(value)}
				if instance, ok := labelValue(labels, core.InstanceLabel); ok {
					entry.Instance = &instance
				}
				*sessions = append(*sessions, entry)
			}
		}
		for _, item := range value {
			collectManagedSessions(item, sessions)
		}
	}
}

// containerListedName is the name in a listing's object that holds a
// container's labels. Podman and the Nitro engine list `Names`, and Docker one
// string of them, which also has the container's links ("other/alias"). Docker's
// own API writes each name with a leading slash. Apple has no names: a
// container's `id` is the name it was created with.
func containerListedName(container map[string]any) string {
	var names []string
	switch listed := container["Names"].(type) {
	case []any:
		for _, value := range listed {
			if name, ok := value.(string); ok {
				names = append(names, name)
			}
		}
	case string:
		names = strings.Split(listed, ",")
	}
	for _, name := range names {
		if name = strings.TrimPrefix(strings.TrimSpace(name), "/"); name != "" && !strings.Contains(name, "/") {
			return name
		}
	}
	name, _ := container["id"].(string)
	return name
}

func labelValue(labels any, key string) (string, bool) {
	switch labels := labels.(type) {
	case map[string]any:
		text, ok := labels[key].(string)
		return text, ok
	case string:
		for _, label := range strings.Split(labels, ",") {
			name, value, ok := strings.Cut(strings.TrimSpace(label), "=")
			if ok && name == key {
				return value, true
			}
		}
	}
	return "", false
}

type TargetAvailability int

const (
	TargetAvailabilityReachable TargetAvailability = iota
	TargetAvailabilityMissing
	TargetAvailabilityUnreachable
)

// AppleContainerAvailability checks the exact retained Apple container ID.
// Restart and Resume can start a confirmed retained container. Read-only
// probes only list containers.
func AppleContainerAvailability(endpoint core.ContainerEndpoint, executor core.CommandExecutor, start bool) (TargetAvailability, error) {
	retained, err := appleContainerRetained(endpoint, executor)
	if err != nil || !start || retained != TargetAvailabilityReachable {
		return retained, err
	}
	current, err := appleContainerRunning(endpoint, executor)
	if err != nil || current != TargetAvailabilityMissing {
		return current, err
	}
	started, err := retainedAppleContainerCommand(endpoint, executor, []string{"start", endpoint.ContainerID}, "start retained Apple container")
	if err != nil {
		return 0, err
	}
	if started == nil {
		return TargetAvailabilityUnreachable, nil
	}
	current, err = appleContainerRunning(endpoint, executor)
	if err != nil {
		return 0, err
	}
	if current == TargetAvailabilityMissing {
		return 0, errors.New("retained Apple container did not become running")
	}
	return current, nil
}

// appleContainerState is the container's state, without starting it.
func appleContainerState(endpoint core.ContainerEndpoint, executor core.CommandExecutor) (ContainerState, error) {
	unreachable := errors.New("the container's host is unreachable")
	retained, err := appleContainerRetained(endpoint, executor)
	switch {
	case err != nil:
		return 0, err
	case retained == TargetAvailabilityUnreachable:
		return 0, unreachable
	case retained == TargetAvailabilityMissing:
		return ContainerStateMissing, nil
	}
	running, err := appleContainerRunning(endpoint, executor)
	switch {
	case err != nil:
		return 0, err
	case running == TargetAvailabilityUnreachable:
		return 0, unreachable
	case running == TargetAvailabilityMissing:
		return ContainerStateStopped, nil
	}
	return ContainerStateRunning, nil
}

func appleContainerRetained(endpoint core.ContainerEndpoint, executor core.CommandExecutor) (TargetAvailability, error) {
	return appleContainerListed(endpoint, executor, []string{"list", "--all", "--quiet"}, "check retained Apple container")
}

// appleContainerRunning: the default list includes only running containers.
func appleContainerRunning(endpoint core.ContainerEndpoint, executor core.CommandExecutor) (TargetAvailability, error) {
	return appleContainerListed(endpoint, executor, []string{"list", "--quiet"}, "list running Apple containers")
}

func appleContainerListed(endpoint core.ContainerEndpoint, executor core.CommandExecutor, args []string, purpose string) (TargetAvailability, error) {
	stdout, err := retainedAppleContainerCommand(endpoint, executor, args, purpose)
	if err != nil {
		return 0, err
	}
	if stdout == nil {
		return TargetAvailabilityUnreachable, nil
	}
	listed, err := libFromUTF8(stdout)
	if err != nil {
		return 0, fmt.Errorf("decode Apple container list: %w", err)
	}
	for _, id := range libLines(listed) {
		if strings.TrimSpace(id) == endpoint.ContainerID {
			return TargetAvailabilityReachable, nil
		}
	}
	return TargetAvailabilityMissing, nil
}

// retainedAppleContainerCommand returns the command's stdout; nil when SSH could not
// reach the host.
func retainedAppleContainerCommand(endpoint core.ContainerEndpoint, executor core.CommandExecutor, args []string, purpose string) ([]byte, error) {
	command := endpoint.HostCommand(core.SshTrafficClassControl,
		core.NewCommandSpec("container", args).WithPurpose(purpose))
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command.Purpose, err)
	}
	if output.Status == 255 && endpoint.SSH != nil {
		return nil, nil
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status,
			strings.TrimSpace(lossyText(output.Stderr)))
	}
	if output.Stdout == nil {
		return []byte{}, nil
	}
	return output.Stdout, nil
}
