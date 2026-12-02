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

// ManagedSession is one managed session ID in a container listing, with the
// instance label that created it when the container carries one (Rust: the
// tuple (String, Option<String>)).
type ManagedSession struct {
	SessionID string
	Instance  *string
}

// compareManagedSessions orders as Rust's tuples do: by session, then with
// no instance before any instance.
func compareManagedSessions(left, right ManagedSession) int {
	if order := strings.Compare(left.SessionID, right.SessionID); order != 0 {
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

// ManagedSessionsFromContainerJSON is the managed session IDs in a container
// listing, each with the instance label that created it when the container
// carries one, sorted and without duplicates. stdout is a stream of JSON
// values.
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
				entry := ManagedSession{SessionID: session}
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
// Resume may start it once presence is confirmed; read-only probes only list
// retained containers.
func AppleContainerAvailability(endpoint core.ContainerEndpoint, executor core.CommandExecutor, start bool) (TargetAvailability, error) {
	// execute returns the command's stdout; nil when SSH could not reach the
	// host.
	execute := func(args []string, purpose string) ([]byte, error) {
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
	list := func(args []string, purpose string) (TargetAvailability, error) {
		stdout, err := execute(args, purpose)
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
	retained, err := list([]string{"list", "--all", "--quiet"}, "check retained Apple container before Restart")
	if err != nil || !start || retained != TargetAvailabilityReachable {
		return retained, err
	}

	// The default list includes only running containers.
	running := func() (TargetAvailability, error) {
		return list([]string{"list", "--quiet"}, "list running retained Apple containers for Resume")
	}
	current, err := running()
	if err != nil || current != TargetAvailabilityMissing {
		return current, err
	}
	started, err := execute([]string{"start", endpoint.ContainerID}, "start retained Apple container for Resume")
	if err != nil {
		return 0, err
	}
	if started == nil {
		return TargetAvailabilityUnreachable, nil
	}
	current, err = running()
	if err != nil {
		return 0, err
	}
	if current == TargetAvailabilityMissing {
		return 0, errors.New("retained Apple container did not become running")
	}
	return current, nil
}
