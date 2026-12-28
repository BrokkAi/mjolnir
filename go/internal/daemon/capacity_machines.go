package daemon

import (
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A route identifies a probe. Only a reading can tell which routes share
// one machine. Keep the fingerprint out of the public host ID.
type capacityMachine struct {
	core.DeploymentCapacityTarget
	reading capacityReading
	machineMembership
}

// machineMembership is shared by admission and published headroom. A recorded
// connection with a known fingerprint is unambiguous even after its target
// moves. For legacy records and unmeasured routes, charge every possible
// machine behind the name until we can tell them apart.
type machineMembership struct {
	fingerprint  string
	names        []string
	byConnection map[string]string
	// An owner without a recorded placement is provisioning on its
	// configured route. Count it on every machine that route could reach.
	possibleTargets, possibleNitro []string
}

func (m machineMembership) equal(other machineMembership) bool {
	return m.fingerprint == other.fingerprint && slices.Equal(m.names, other.names) && maps.Equal(m.byConnection, other.byConnection) &&
		slices.Equal(m.possibleTargets, other.possibleTargets) && slices.Equal(m.possibleNitro, other.possibleNitro)
}

func (c *containerCapacityInput) matches(p core.ContainerPlacement) bool {
	known := p.MachineFingerprint
	if known == "" {
		known = c.byConnection[p.Connection]
	}
	if known != "" && c.fingerprint != "" {
		return known == c.fingerprint
	}
	if name, remote := strings.CutPrefix(p.HostID, "ssh:"); remote {
		return p.HostID == c.hostID || slices.Contains(c.names, core.SSHHostName(name))
	}
	return p.HostID == c.hostID
}

// Include the connections of retained sessions even while a configuration
// change is on its way to the poller. Their old readings identify only the
// exact routes they measured.
func machineFingerprints(states capacityReadings) map[string]string {
	machines := map[string]string{}
	for _, reading := range states {
		if reading.source != nil && reading.fingerprint() != "" {
			for _, connection := range reading.source.Connections {
				machines[core.StorageConnectionOf(&connection.SSH)] = reading.fingerprint()
			}
		}
	}
	return machines
}

func (r *capacityReading) fingerprint() string {
	if r.latest.Usage == nil {
		return ""
	}
	return r.latest.Usage.MachineFingerprint
}

// machines groups only readings valid for the configuration being used.
// Unknown fingerprints never pool readings. An SSH route used solely by
// a running session contributes its placement and disk views, not a row.
func (c *capacityProbeSet) machines(configured []core.DeploymentCapacityTarget, states capacityReadings) []capacityMachine {
	routes := c.groupedAs(configured)
	for _, route := range c.targets {
		if len(route.TargetIDs) == 0 && route.StableIdentity != nil && len(route.StableIdentity.Connections) != 0 {
			routes = append(routes, route)
		}
	}
	machines := make([]capacityMachine, 0, len(routes))
	byFingerprint := map[string]int{}
	rowsPerName := map[string]int{}
	byConnection := machineFingerprints(states)
	for _, route := range routes {
		reading, _ := readingOf(states, &route)
		fingerprint := reading.fingerprint()
		id := route.StableIdentity
		if id == nil || len(id.Connections) == 0 {
			machines = append(machines, capacityMachine{DeploymentCapacityTarget: route, reading: reading})
			continue
		}
		connection := core.StorageConnectionOf(&id.Connections[0].SSH)

		index, known := byFingerprint[fingerprint]
		if !known {
			if len(route.TargetIDs) == 0 {
				continue
			}
			if fingerprint != "" {
				byFingerprint[fingerprint] = len(machines)
			}
			rowsPerName[route.Host]++
			identity := *id
			identity.StorageConnections = []string{connection}
			route.StableIdentity = &identity
			machines = append(machines, capacityMachine{route, reading, machineMembership{
				fingerprint: fingerprint, names: []string{core.SSHHostName(route.Host)}, byConnection: byConnection,
			}})
			continue
		}
		m := &machines[index]
		identity := m.StableIdentity
		identity.StorageConnections = append(identity.StorageConnections, connection)
		m.names = append(m.names, core.SSHHostName(route.Host))
		identity.NitroPool = identity.NitroPool && id.NitroPool
		if len(route.TargetIDs) == 0 {
			continue
		}
		// Only a Nitro probe measures both budgets. Otherwise prefer
		// a successful probe over a failed one retaining an old sample.
		current := &m.reading.latest
		answered := min(current.AnsweredRefresh, reading.latest.AnsweredRefresh)
		if id.SamplesNitroPool() && !identity.SamplesNitroPool() ||
			id.SamplesNitroPool() == identity.SamplesNitroPool() && current.ProbeError != nil && reading.latest.ProbeError == nil {
			m.reading = reading
		}
		m.reading.latest.AnsweredRefresh = answered
		m.TargetIDs = slices.Concat(m.TargetIDs, route.TargetIDs)
		identity.NitroTargetIDs = slices.Concat(identity.NitroTargetIDs, id.NitroTargetIDs)
	}
	for i := range machines {
		m := &machines[i]
		if len(m.names) == 0 {
			continue
		}
		// A pending launch may have recorded only a target ID. Include
		// uncertain peers for charging, never for publication or sizing.
		for _, other := range routes {
			id := other.StableIdentity
			if other.ID == m.ID || id == nil || len(id.Connections) == 0 || !slices.Contains(m.names, core.SSHHostName(other.Host)) {
				continue
			}
			reading, _ := readingOf(states, &other)
			if m.fingerprint != "" && reading.fingerprint() != "" {
				continue
			}
			m.possibleTargets = append(m.possibleTargets, other.TargetIDs...)
			m.possibleNitro = append(m.possibleNitro, id.NitroTargetIDs...)
			m.StableIdentity.NitroPool = m.StableIdentity.NitroPool && id.NitroPool
		}
		if rowsPerName[m.Host] == 1 {
			m.ID = core.SSHCapacityHostID(m.Host)
		}
		if len(m.names) > 1 {
			m.TargetIDs = slices.Sorted(slices.Values(m.TargetIDs))
			m.StableIdentity.NitroTargetIDs = slices.Sorted(slices.Values(m.StableIdentity.NitroTargetIDs))
		}
	}
	return machines
}
