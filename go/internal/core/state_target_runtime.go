// Port of mj-core/src/state/target_runtime.rs.
//
// Settings belonging to an already selected target, independent of its
// template.

package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
)

type TargetRuntimeSettings struct {
	Kind            string           `json:"kind"`
	Connection      TargetConnection `json:"connection"`
	ExecutionPolicy ExecutionPolicy  `json:"execution_policy"`
	// MachineFingerprint identifies the physical SSH host that admitted
	// this container for capacity accounting. Empty for legacy placements
	// and when the host identity was unknown at admission.
	MachineFingerprint string `json:"machine_fingerprint,omitempty"`
	// Environment is the literal target environment entries. Values that
	// name a secret live in EnvironmentReferences, never here.
	Environment map[string]string `json:"environment"`
	// EnvironmentReferences is the entries whose value is read from the
	// daemon's environment or secrets file at launch. Only the reference is
	// persisted: the resolved secret must not reach SQLite, API responses,
	// or container metadata, and a rotated secret applies at the next
	// launch.
	EnvironmentReferences map[string]EnvironmentValue `json:"environment_references,omitempty"`
	// ToolCache is the shared native build caches selected when this
	// environment was created. Container mounts cannot follow subsequent
	// machine configuration edits.
	ToolCache *ToolCachePlacement `json:"tool_cache,omitempty"`
	// ContainerSettings is the immutable per-session selection used to
	// create this container. Nil on legacy containers: their applied
	// configuration is unknown.
	ContainerSettings *ContainerSettings `json:"container_settings,omitempty"`
}

func (s *TargetRuntimeSettings) UnmarshalJSON(data []byte) error {
	type plain TargetRuntimeSettings
	aux := struct {
		*plain
		Connection            stateUnionJSON[TargetConnection] `json:"connection"`
		EnvironmentReferences json.RawMessage                  `json:"environment_references"`
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Connection.V == nil {
		return fmt.Errorf("missing field `connection`")
	}
	s.Connection = aux.Connection.V
	s.EnvironmentReferences = nil
	if aux.EnvironmentReferences != nil {
		var raw map[string]json.RawMessage
		if bytes.Equal(bytes.TrimSpace(aux.EnvironmentReferences), []byte("null")) || json.Unmarshal(aux.EnvironmentReferences, &raw) != nil {
			return fmt.Errorf("invalid type: %s, expected a map", serdeUnexpected(aux.EnvironmentReferences))
		}
		references := make(map[string]EnvironmentValue, len(raw))
		for _, key := range sortedKeys(raw) {
			value, err := UnmarshalEnvironmentValueJSON(raw[key])
			if err != nil {
				return err
			}
			references[key] = value
		}
		s.EnvironmentReferences = references
	}
	return nil
}

// LaunchEnvironment is the target environment as a launch delivers it: the
// literal entries and the current value of every reference. This is the
// only place a recorded reference becomes a value, so a rotated secret
// applies at the next launch and a reference that no longer resolves fails
// by name.
func (s *TargetRuntimeSettings) LaunchEnvironment() (map[string]string, error) {
	environment := make(map[string]string, len(s.Environment))
	ApplyEnvironmentForTarget(environment, s.Environment, s.HostOS())
	if len(s.EnvironmentReferences) > 0 {
		references := EnvironmentFromSources(maps.Clone(s.EnvironmentReferences))
		if err := references.EnsureResolved(s.HostOS()); err != nil {
			return nil, err
		}
		ApplyEnvironmentForTarget(environment, references.Resolved(s.HostOS()), s.HostOS())
	}
	return environment, nil
}

// EnvironmentOrigin is where the value this target's environment gives key
// comes from: the variable or secret a reference names, which outranks a
// literal entry as in LaunchEnvironment, or the target's own entry.
func (s *TargetRuntimeSettings) EnvironmentOrigin(key string) ValueSource {
	if _, reference, found := LookupEnvironmentKeyForTarget(s.EnvironmentReferences, key, s.HostOS()); found {
		return entrySource(reference, ValueOriginTarget)
	}
	return ValueSource{Origin: ValueOriginTarget}
}

// LaunchSite is where a harness launched from these settings runs: this
// target's system and its LaunchEnvironment, for a session whose GitHub
// credential policy is noGithubCredentials (SessionRecord.NoGithubCredentials).
// It fails as LaunchEnvironment does.
func (s *TargetRuntimeSettings) LaunchSite(noGithubCredentials bool) (LaunchSite, error) {
	environment, err := s.LaunchEnvironment()
	if err != nil {
		return LaunchSite{}, err
	}
	return LaunchSite{OffHost: !s.isLocalBare(), RiverContainerSite: riverContainerSite(s.Kind), OS: s.HostOS(), Environment: environment, NoGithubCredentials: noGithubCredentials}, nil
}

// IsYolo reports whether the harness runs without approvals here: the
// recorded execution policy the worker launch enforces, so containers and
// SSH bare targets with permissions = "yolo" both qualify. The recorded
// policy is used instead of the template so a session keeps the mode it was
// launched with.
func (s *TargetRuntimeSettings) IsYolo() bool {
	return s.ExecutionPolicy == ExecutionPolicyUnconstrained
}

// HostOS is the operating system of the host these settings' session runs on
// (sessionHostOS): this machine's for a local bare session, the configured
// one for an SSH connection.
func (s *TargetRuntimeSettings) HostOS() SshHostOs {
	if s.isLocalBare() {
		return sessionHostOS(sessionHostThisMachine, SshHostOsPosix)
	}
	if connection, ok := s.Connection.(TargetConnectionSsh); ok {
		return sessionHostOS(sessionHostSSHMachine, connection.SSH.Os)
	}
	return sessionHostOS(sessionHostPOSIX, SshHostOsPosix)
}

// isLocalBare is whether these settings record a local bare session, whose
// worker and project are on this machine.
func (s *TargetRuntimeSettings) isLocalBare() bool {
	return s.Kind == TargetTemplateLocalBare{}.KindName()
}

// runsContainer is whether these settings place a session in a container on a
// shared host, not on a machine directly or on an EC2 instance of its own.
func (s *TargetRuntimeSettings) runsContainer() bool {
	switch s.Kind {
	case TargetTemplateLocalBare{}.KindName(), TargetTemplateSshBare{}.KindName(), TargetTemplateAwsEc2{}.KindName():
		return false
	}
	return true
}

// PendingContainerResize records the edit to finish on this container.
type PendingContainerResize struct {
	ContainerID string                  `json:"container_id"`
	Change      ContainerSettingsChange `json:"change"`
}

// PendingContainerResize returns the edit still awaiting application.
func (s *SessionRecord) PendingContainerResize() *PendingContainerResize {
	if s == nil || s.TargetRuntime == nil || s.TargetRuntime.ContainerSettings == nil {
		return nil
	}
	return s.TargetRuntime.ContainerSettings.PendingResize
}

// RequireNoPendingResize protects an accepted edit until it settles.
func (s *SessionRecord) RequireNoPendingResize() error {
	if s.PendingContainerResize() != nil {
		return RefusalPreconditionf("A container resize is in progress. Wait for it to finish before changing the container.")
	}
	return nil
}

// ContainerSettings: desired settings and the applied creation snapshot
// share one representation.
type ContainerSettings struct {
	// Only on the applied snapshot. A lost engine reply can leave a resize
	// outstanding for the lifetime of this container.
	// PendingResize is cleared after an ambiguous reply, leaving only the charge.
	PendingResize      *PendingContainerResize             `json:"pending_resize,omitempty"`
	UnconfirmedResize  *SessionResourceAllocationContainer `json:"unconfirmed_resize,omitempty"`
	AdditionalMounts   []AdditionalMount                   `json:"additional_mounts"`
	ResourceAllocation SessionResourceAllocation           `json:"resource_allocation"`
}

func (s ContainerSettings) MarshalJSON() ([]byte, error) {
	type plain ContainerSettings
	if s.AdditionalMounts == nil {
		s.AdditionalMounts = []AdditionalMount{}
	}
	return json.Marshal(plain(s))
}

func (s *ContainerSettings) UnmarshalJSON(data []byte) error {
	type plain ContainerSettings
	aux := struct {
		*plain
		ResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"resource_allocation"`
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	s.ResourceAllocation = aux.ResourceAllocation.V
	return nil
}

// ContainerSettingsUpgradeSupported is a candidate for an explicit engine
// inspection; this grants no authority to replace the environment or infer
// what image it actually runs.
func ContainerSettingsUpgradeSupported(session *SessionRecord) bool {
	if !containerSettingsOwnsContainer(session) {
		return false
	}
	switch session.Target.(type) {
	case TargetLocatorAppleContainer, TargetLocatorSshAppleContainer:
		return false
	default:
	}
	return true
}

func ContainerSettingsRequested(session *SessionRecord) ContainerSettings {
	return ContainerSettings{
		AdditionalMounts:   slices.Clone(session.AdditionalMounts),
		ResourceAllocation: session.ResourceAllocation,
	}
}

func containerSettingsOwnsContainer(session *SessionRecord) bool {
	if session.Target == nil {
		return false
	}
	switch session.Target.(type) {
	case TargetLocatorLocalPodman, TargetLocatorLocalDocker, TargetLocatorAppleContainer,
		TargetLocatorSshPodman, TargetLocatorSshDocker, TargetLocatorSshAppleContainer,
		TargetLocatorSshNitro:
		return session.Target.OwnsContainer()
	default:
	}
	return false
}

type ToolCachePlacement struct {
	Host      string `json:"host"`
	Directory string `json:"directory"`
	// NxHome: Nx 23.2+ owns the cache and its database together under ~/.nx.
	NxHome string `json:"nx_home"`
}

// TargetConnection is how to reach a selected target. Tag "kind", kebab-case.
//
//sumtype:decl
type TargetConnection interface {
	isTargetConnection()
}

type TargetConnectionLocal struct{}

type TargetConnectionSsh struct {
	SSH SshConnection `json:"ssh"`
}

type TargetConnectionAws struct {
	Profile      string   `json:"profile"`
	Region       string   `json:"region"`
	SSHUser      string   `json:"ssh_user"`
	IdentityFile *string  `json:"identity_file"`
	SSHArgs      []string `json:"ssh_args"`
}

func (TargetConnectionLocal) isTargetConnection() {}
func (TargetConnectionSsh) isTargetConnection()   {}
func (TargetConnectionAws) isTargetConnection()   {}

func (TargetConnectionLocal) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("kind", "local", nil)
}

func (v TargetConnectionSsh) MarshalJSON() ([]byte, error) {
	type plain TargetConnectionSsh
	return stateMarshalTagged("kind", "ssh", plain(v))
}

func (v TargetConnectionAws) MarshalJSON() ([]byte, error) {
	type plain TargetConnectionAws
	if v.SSHArgs == nil {
		v.SSHArgs = []string{}
	}
	return stateMarshalTagged("kind", "aws", plain(v))
}

func unmarshalTargetConnection(data []byte) (TargetConnection, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "local":
		return TargetConnectionLocal{}, nil
	case "ssh":
		return stateVariant[TargetConnectionSsh, TargetConnection](data)
	case "aws":
		return stateVariant[TargetConnectionAws, TargetConnection](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// FollowingMachine is these recorded settings as machine now configures
// them, or nil when machine is not where these settings reach: not an SSH
// machine, or another host, user or port. Non-nil means the machine answers
// for this placement, whether or not its SSH options changed, so a caller
// stops there instead of asking the target template.
func (s *TargetRuntimeSettings) FollowingMachine(machine Machine) *TargetRuntimeSettings {
	ssh, ok := machine.(MachineSsh)
	if !ok {
		return nil
	}
	recordedConnection, ok := s.Connection.(TargetConnectionSsh)
	if !ok {
		return nil
	}
	if !sameSSHPlace(recordedConnection.SSH, ssh.SSH) {
		return nil
	}
	return s.withSSHOptionsOf(recordedConnection.SSH, ssh.SSH)
}

// withSSHOptionsOf is these settings with recorded, the connection they
// hold, taking how to connect from now, which reaches the same place. The
// host and user stay as recorded: the placement's locator names that host,
// and sameSSHPlace has shown they give ssh the same destination as now's.
func (s *TargetRuntimeSettings) withSSHOptionsOf(recorded, now SshConnection) *TargetRuntimeSettings {
	refreshed := *s
	refreshed.Environment = maps.Clone(s.Environment)
	connection := recorded
	connection.IdentityFile = cloneStringPtr(now.IdentityFile)
	connection.ExtraArgs = slices.Clone(now.ExtraArgs)
	refreshed.Connection = TargetConnectionSsh{SSH: connection}
	return &refreshed
}

// MachineHostsPlacement reports whether machine is where a stored placement
// runs, judged from what the placement itself recorded: the locator's SSH
// host and the frozen access settings. A template that was repointed since
// the placement was made names a machine that fails this test, and the
// placement stays unassigned rather than taking the wrong machine. A legacy
// EC2 placement is never assigned: its frozen settings hold the AWS profile,
// region and user but not the launch template, so they cannot tell two
// machines in one account apart.
func MachineHostsPlacement(machine Machine, locatorHost *string, runtime *TargetRuntimeSettings) bool {
	switch machine := machine.(type) {
	case MachineLocal:
		return false
	case MachineSsh:
		if locatorHost == nil || *locatorHost != machine.SSH.Host {
			return false
		}
		// Without recorded access settings only the host name is known,
		// which cannot tell users or ports on one host apart.
		if runtime == nil {
			return false
		}
		recorded, ok := runtime.Connection.(TargetConnectionSsh)
		return ok && sameSSHPlace(recorded.SSH, machine.SSH)
	case MachineAwsEc2:
		return false
	}
	panic(fmt.Sprintf("unknown machine %T", machine))
}

// SameSshPlace reports whether two targets reach the same SSH destination
// even when their access settings differ.
func SameSshPlace(a, b *SshTarget) bool {
	left, right := sshConnectionTo(a.Destination, a.SSHArgs), sshConnectionTo(b.Destination, b.SSHArgs)
	return compareSSHPlaces(left, right) == sshPlaceSame || SameSshTarget(a, b)
}

// sameSSHPlace reports whether two SSH connections certainly reach the same
// place (compareSSHPlaces) with the same EC2 provisioning operation, or none
// for both, so recorded settings may take how to connect from now.
func sameSSHPlace(recorded, now SshConnection) bool {
	recOp, recOK := Ec2OperationOf(recorded)
	nowOp, nowOK := Ec2OperationOf(now)
	return recOK == nowOK && recOp == nowOp && compareSSHPlaces(recorded, now) == sshPlaceSame
}

// sshPlaceMatch is what two SSH connections' settings say about whether
// they reach one place.
type sshPlaceMatch int

const (
	// sshPlaceUnknown: the settings cannot tell. A user or port only one
	// side states may be what ~/.ssh/config gives the other, and an
	// argument this does not read (-F, -J, -o HostName=, a quoted value)
	// may change where ssh connects.
	sshPlaceUnknown sshPlaceMatch = iota
	sshPlaceSame
	sshPlaceDifferent
)

// compareSSHPlaces compares where two SSH connections reach: the host, the
// login user and the port. It reads only plain settings and does not try to
// copy ssh's own reading, which depends on ~/.ssh/config.
//
// Only connections that give ssh the same destination text are the same
// place. Among those, settings that differ only in options that say how to
// connect are one place, whatever the other arguments mean; otherwise every
// argument must be read, the arguments not read as a user or port must be
// the same on both sides, and the user and port must agree. Different
// destination text is at most unknown, unless the host or a plain user or
// port certainly differs; for that the destination is split as ssh splits
// it, at its last `@`, since a machine's host may hold a user (`bob@box`).
// Routing acts only on sshPlaceSame; removing a checkout or a machine needs
// sshPlaceDifferent.
func compareSSHPlaces(a, b SshConnection) sshPlaceMatch {
	sameDestination := sshDestination(&a) == sshDestination(&b)
	a, b = sshConnectionTo(sshDestination(&a), a.ExtraArgs), sshConnectionTo(sshDestination(&b), b.ExtraArgs)
	if a.Host != b.Host {
		return sshPlaceDifferent
	}
	placeA, placeB := readSSHPlace(a), readSSHPlace(b)
	if sameDestination && slices.Equal(placeA.where, placeB.where) {
		return sshPlaceSame
	}
	if !placeA.read || !placeB.read || !slices.Equal(placeA.other, placeB.other) {
		return sshPlaceUnknown
	}
	user, port := compareSSHValues(placeA.user, placeB.user), compareSSHValues(placeA.port, placeB.port)
	switch {
	case user == sshPlaceDifferent || port == sshPlaceDifferent:
		return sshPlaceDifferent
	case sameDestination && user == sshPlaceSame && port == sshPlaceSame:
		return sshPlaceSame
	}
	return sshPlaceUnknown
}

// compareSSHValues compares a login user or port two connections state ("" when
// they state none). Windows logins ignore case, so a user that differs only
// in case is not certainly another one.
func compareSSHValues(a, b string) sshPlaceMatch {
	switch {
	case a == b:
		return sshPlaceSame
	case plainSSHWord(a) && plainSSHWord(b) && !strings.EqualFold(a, b):
		return sshPlaceDifferent
	}
	return sshPlaceUnknown
}

// sshPlace is what a connection's settings plainly say about where ssh
// connects.
type sshPlace struct {
	// where is every argument, as written and in order, except flags
	// without an operand other than -4 and -6 (kept alone, out of their
	// cluster), -i, -S, -c, -m, -E and the -o options in sshAccessOptions,
	// which only say how to connect.
	where []string
	// read reports that every argument was read: where each flag's operand
	// is, and every user and port value.
	read bool
	// user and port are the first values -l, -p, -o User= and -o Port=
	// give, ssh's precedence, or "". The user falls back to the
	// destination's user@.
	user, port string
	// other is where without the user and port options.
	other []string
}

// ssh(1)'s short flags, from OpenSSH's getopt string, split by whether
// they take an operand.
const (
	sshFlagsWithOperand    = "bceilmopBDEFIJLOPQRSwW"
	sshFlagsWithoutOperand = "1246afgknqstvxyACGKMNTVXY"
)

// sshAccessOptions are -o keywords, in lower case, that say how ssh
// connects, not where: keys, host-key checks, timeouts, keepalives and
// connection sharing. They follow the machine's current configuration.
var sshAccessOptions = []string{
	"addkeystoagent", "batchmode", "certificatefile", "checkhostip", "compression",
	"connectionattempts", "connecttimeout", "controlmaster", "controlpath",
	"controlpersist", "forwardagent", "globalknownhostsfile", "identitiesonly",
	"identityagent", "identityfile", "loglevel", "passwordauthentication",
	"preferredauthentications", "pubkeyauthentication", "serveraliveinterval",
	"serveralivecountmax", "stricthostkeychecking", "tcpkeepalive", "updatehostkeys",
	"userknownhostsfile",
}

// DestinationLabel shows the configured SSH destination with any explicit
// user and port, without consulting SSH configuration or exposing other options.
func (t SshTarget) DestinationLabel() string {
	ssh := sshConnectionTo(t.Destination, t.SSHArgs)
	place := readSSHPlace(ssh)
	if !place.read {
		return t.Destination
	}
	if place.user != "" {
		ssh.User = &place.user
	}
	if place.port != "" {
		ssh.Host = net.JoinHostPort(ssh.Host, place.port)
	}
	return sshDestination(&ssh)
}

// readSSHPlace reads a connection's arguments one at a time as ssh's getopt
// does: flags without an operand, alone or leading a cluster, of which it
// keeps only -4 and -6; -i, -S, -c,
// -m and -E; -l and -p; and -o lines whose keyword ends at `=`, a space or a tab. A user, port
// or -o line in another spelling is kept as written but not read. When it
// cannot tell which argument is which (a word that is not a flag, an
// unknown flag, a missing operand), it keeps the rest as written and stops.
func readSSHPlace(ssh SshConnection) sshPlace {
	place := sshPlace{read: true}
	args := ssh.ExtraArgs
	for index := 0; index < len(args); index++ {
		first, arg := index, args[index]
		rest := ""
		if len(arg) >= 2 && arg[0] == '-' {
			// Flags without an operand may lead a cluster (-4p2222). Of
			// them only -4 and -6 say where: a name may reach another
			// machine over IPv4 than over IPv6.
			rest = strings.TrimLeft(arg[1:], sshFlagsWithoutOperand)
			for _, family := range arg[1 : len(arg)-len(rest)] {
				if family == '4' || family == '6' {
					place.where = append(place.where, "-"+string(family))
					place.other = append(place.other, "-"+string(family))
				}
			}
			if rest == "" {
				continue
			}
		}
		if rest == "" || strings.IndexByte(sshFlagsWithOperand, rest[0]) < 0 || rest[1:] == "" && index+1 == len(args) {
			place.where = append(place.where, args[first:]...)
			place.read = false
			break
		}
		flag, operand := rest[0], rest[1:]
		if operand == "" {
			index++
			operand = args[index]
		}
		unit := args[first : index+1]
		keyword, value := string(flag), operand
		if flag == 'o' {
			at := strings.IndexAny(operand, "= \t")
			if at <= 0 || strings.Trim(operand[:at], "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") != "" {
				keyword = ""
			} else {
				keyword, value = strings.ToLower(operand[:at]), operand[at+1:]
			}
		}
		// -i (key), -S (ControlPath), -c (ciphers), -m (MACs) and -E (log
		// file) only say how to connect.
		if flag != 'o' && strings.IndexByte("iScmE", flag) >= 0 ||
			flag == 'o' && slices.Contains(sshAccessOptions, keyword) && !strings.ContainsAny(value, "\r\n") {
			continue
		}
		place.where = append(place.where, unit...)
		switch {
		case keyword == "l" || keyword == "user":
			// ssh splits an -o line into words, but takes -l as written.
			if value == "" || keyword == "user" && !plainSSHWord(value) {
				place.read = false
			} else if place.user == "" {
				place.user = value
			}
		case keyword == "p" || keyword == "port":
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil || port == 0 {
				place.read = false
			} else if place.port == "" {
				place.port = strconv.FormatUint(port, 10)
			}
		case keyword == "":
			place.read = false
		default:
			place.other = append(place.other, unit...)
		}
	}
	if place.user == "" && ssh.User != nil {
		place.user = *ssh.User
	}
	return place
}

// plainSSHWord is whether ssh uses a user name or port exactly as written:
// ASCII letters, digits, `.`, `_` and `-`. Any other character may be
// quoted, escaped or expanded by ssh.
func plainSSHWord(word string) bool {
	return word != "" && strings.Trim(word, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// WithCurrentSSHOptions is these recorded settings with the SSH options
// current now gives the same target, or nil when there is nothing to take
// from it.
//
// A session's recorded access pins where its worker lives: the host, the
// login user, and the port. The other options (a key, a ControlPath,
// keepalives, host-key policy) say how to connect, so they follow the
// machine's current configuration, as a resume does since J-21. Settings of
// another kind, or that reach another place, are not taken.
func (s *TargetRuntimeSettings) WithCurrentSSHOptions(current *TargetRuntimeSettings) *TargetRuntimeSettings {
	recordedConnection, ok := s.Connection.(TargetConnectionSsh)
	if !ok {
		return nil
	}
	nowConnection, ok := current.Connection.(TargetConnectionSsh)
	if !ok {
		return nil
	}
	recorded, now := recordedConnection.SSH, nowConnection.SSH
	if s.Kind != current.Kind || SSHConnectionEqual(recorded, now) {
		return nil
	}
	if !sameSSHPlace(recorded, now) {
		return nil
	}
	return s.withSSHOptionsOf(recorded, now)
}

// TargetRuntimeSettingsFromTemplate is From<&TargetTemplate> for
// TargetRuntimeSettings (and, through its address, for the Arc form): the
// settings with the default guardian configuration.
func TargetRuntimeSettingsFromTemplate(template TargetTemplate) TargetRuntimeSettings {
	return TargetRuntimeSettingsFromTemplateWithGuardian(template, DefaultGuardianConfig())
}

// TargetRuntimeSettingsFromTemplateWithGuardian is
// TargetRuntimeSettings::from_template_with_guardian: the settings a template
// records, with the approval policy `guardian.container_permissions` selects
// for its containerized sessions.
func TargetRuntimeSettingsFromTemplateWithGuardian(template TargetTemplate, guardian GuardianConfig) TargetRuntimeSettings {
	var connection TargetConnection = TargetConnectionLocal{}
	switch t := template.(type) {
	case TargetTemplateSshBare:
		connection = TargetConnectionSsh{SSH: t.SSH}
	case TargetTemplateSshPodman:
		connection = TargetConnectionSsh{SSH: t.SSH}
	case TargetTemplateSshDocker:
		connection = TargetConnectionSsh{SSH: t.SSH}
	case TargetTemplateSshAppleContainer:
		connection = TargetConnectionSsh{SSH: t.SSH}
	case TargetTemplateSshNitro:
		connection = TargetConnectionSsh{SSH: t.SSH}
	case TargetTemplateAwsEc2:
		profile := "default"
		if t.AWSProfile != nil {
			profile = *t.AWSProfile
		}
		connection = TargetConnectionAws{
			Profile:      profile,
			Region:       t.Region,
			SSHUser:      t.SSHUser,
			IdentityFile: t.IdentityFile,
			SSHArgs:      slices.Clone(t.SSHArgs),
		}
	default:
	}
	environment := map[string]string{}
	var environmentReferences map[string]EnvironmentValue
	if container := template.Container(); container != nil {
		for key, source := range container.Environment.Sources() {
			if literal, ok := source.(EnvironmentValueLiteral); ok {
				environment[key] = literal.Value
				continue
			}
			if environmentReferences == nil {
				environmentReferences = map[string]EnvironmentValue{}
			}
			environmentReferences[key] = source
		}
	}
	return TargetRuntimeSettings{
		Kind:                  template.KindName(),
		Connection:            connection,
		ExecutionPolicy:       template.ExecutionPolicyWith(guardian.ContainerPermissions),
		Environment:           environment,
		EnvironmentReferences: environmentReferences,
	}
}

// MarshalJSON writes an absent environment as an empty map, as serde
// writes a BTreeMap.
func (s TargetRuntimeSettings) MarshalJSON() ([]byte, error) {
	type plain TargetRuntimeSettings
	if s.Environment == nil {
		s.Environment = map[string]string{}
	}
	return json.Marshal(plain(s))
}
