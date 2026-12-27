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
	"slices"
	"strconv"
	"strings"
)

type TargetRuntimeSettings struct {
	Kind            string           `json:"kind"`
	Connection      TargetConnection `json:"connection"`
	ExecutionPolicy ExecutionPolicy  `json:"execution_policy"`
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
	return LaunchSite{OS: s.HostOS(), Environment: environment, NoGithubCredentials: noGithubCredentials}, nil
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

// ContainerSettings: desired settings and the applied creation snapshot
// share one representation.
type ContainerSettings struct {
	AdditionalMounts   []AdditionalMount         `json:"additional_mounts"`
	ResourceAllocation SessionResourceAllocation `json:"resource_allocation"`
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
	recorded := recordedConnection.SSH
	if !sameSSHPlace(recorded, ssh.SSH) {
		return nil
	}
	refreshed := *s
	refreshed.Environment = maps.Clone(s.Environment)
	connection := recorded
	connection.IdentityFile = ssh.SSH.IdentityFile
	connection.ExtraArgs = slices.Clone(ssh.SSH.ExtraArgs)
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

// sameSSHPlace reports whether two SSH connections reach the same place: the
// same host, login user and port, and the same EC2 provisioning operation (or
// none for both). The other options say how to connect, not where.
func sameSSHPlace(recorded, now SshConnection) bool {
	recOp, recOK := Ec2OperationOf(recorded)
	nowOp, nowOK := Ec2OperationOf(now)
	if recOK != nowOK || recOp != nowOp {
		return false
	}
	location := func(ssh *SshConnection) ManagedWorktreeTargetSsh {
		target := SshTargetFromSshConnection(ssh)
		return ManagedWorktreeTargetSsh{Destination: target.Destination, SSHArgs: slices.Clone(ssh.ExtraArgs)}
	}
	return location(&recorded).SameLocation(location(&now))
}

// sshPlacesDiffer reports whether two SSH connections certainly reach
// different places: another host, or a login user or port that both state
// without doubt and that differ. It is sameSSHPlace with the opposite doubt,
// for proving that a placement left a machine: a user or port only one side
// states may be what ~/.ssh/config gives the other, and a spelling this
// reads with any doubt proves nothing.
func sshPlacesDiffer(recorded, now SshConnection) bool {
	if recorded.Host != now.Host {
		return true
	}
	recUser, recUserOK := sshKnownUser(recorded)
	nowUser, nowUserOK := sshKnownUser(now)
	if recUserOK && nowUserOK && !strings.EqualFold(recUser, nowUser) {
		return true
	}
	recPort, recPortOK := sshKnownPort(recorded)
	nowPort, nowPortOK := sshKnownPort(now)
	return recPortOK && nowPortOK && recPort != nowPort
}

// sshKnownUser is the login user ssh certainly uses for a connection. -l and
// -o User= take precedence over the destination's user@ (the extra arguments
// precede it), so when the arguments set or may set the user, the User field
// is not consulted.
func sshKnownUser(ssh SshConnection) (string, bool) {
	if user := readSSHArgs(ssh.ExtraArgs).user; user.stated {
		return user.value, user.known && bareSSHUser(user.value)
	}
	if ssh.User != nil && bareSSHUser(*ssh.User) {
		return *ssh.User, true
	}
	return "", false
}

// bareSSHUser is whether ssh certainly uses user exactly as written: a
// non-empty name of ASCII letters, digits, `.`, `_` and `-`. Any other
// character may be quoted, escaped, ended or expanded by ssh.
func bareSSHUser(user string) bool {
	return user != "" && strings.Trim(user, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// sshKnownPort is the port the arguments certainly give a connection: a
// decimal number, compared by value as ssh reads it (022 is 22).
func sshKnownPort(ssh SshConnection) (uint64, bool) {
	value := readSSHArgs(ssh.ExtraArgs).port
	if !value.known || value.value == "" || strings.Trim(value.value, "0123456789") != "" {
		return 0, false
	}
	port, err := strconv.ParseUint(value.value, 10, 16)
	return port, err == nil && port != 0
}

// ssh(1)'s short flags, from OpenSSH's getopt string, split by whether
// they take an operand.
const (
	sshFlagsWithOperand    = "bceilmopBDEFIJLOPQRSwW"
	sshFlagsWithoutOperand = "1246afgknqstvxyACGKMNTVXY"
)

// sshArgsPlace is what ssh arguments that precede the destination say about
// where ssh connects: the login user and port they give.
type sshArgsPlace struct {
	user, port sshArgValue
	// certain reports that the walk read the structure of every argument:
	// which argument each flag's operand is and that none names another
	// host. A user or port it gives may still be unknown.
	certain bool
}

// sshArgValue is an option as ssh arguments give it: stated reports that
// they set the option or may set it, and known that value is exactly what
// ssh stores for it. An -o value ssh may unquote or unescape is stated but
// unknown with its spelling as value, so it equals only the same spelling
// of the same option, which ssh reads the same way.
type sshArgValue struct {
	value         string
	stated, known bool
}

// readSSHArgs reads ssh arguments that precede the destination the way
// ssh's getopt does. Flags may be clustered (-4p2222, -vl alice); a flag
// that takes an operand takes the rest of its argument, or else the next
// argument whatever it holds (-i -p); and an option keeps the first value
// its flag or an -o line gives it. -o lines are read as ssh reads them
// (sshOptionLine); a User or Port value that is not a literal word gives
// its option an unknown value and reading continues, since ssh either sets
// the option from that line or refuses to run. Reading stops at the first
// argument whose structure it cannot read: an unknown flag, a missing
// operand, an operand where ssh expects a flag (ssh takes it as the host),
// or anything after --. An option not given before that point is then
// stated but unknown, so a later argument is never taken in its place.
//
// Routing (SameLocation) and removal proof (sshPlacesDiffer) both read
// arguments here and differ only in what they make of doubt.
func readSSHArgs(args []string) sshArgsPlace {
	var place sshArgsPlace
	give := func(option *sshArgValue, value string, known bool) {
		if !option.stated {
			*option = sshArgValue{value: value, stated: true, known: known}
		}
	}
	doubt := func() sshArgsPlace {
		give(&place.user, "", false)
		give(&place.port, "", false)
		return place
	}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			// ssh takes the argument after -- as the host, so only a
			// final -- leaves the destination as the host.
			if index+1 < len(args) {
				return doubt()
			}
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			return doubt()
		}
		for at := 1; at < len(arg); at++ {
			name := arg[at]
			if strings.IndexByte(sshFlagsWithoutOperand, name) >= 0 {
				continue
			}
			if strings.IndexByte(sshFlagsWithOperand, name) < 0 {
				return doubt()
			}
			operand := arg[at+1:]
			if operand == "" {
				if index+1 == len(args) {
					return doubt()
				}
				index++
				operand = args[index]
			}
			switch name {
			case 'l':
				give(&place.user, operand, true)
			case 'p':
				give(&place.port, operand, true)
			case 'o':
				// ssh lowercases the keyword in ASCII.
				switch keyword, value := sshOptionLine(operand); {
				case sshEqualFoldASCII(keyword, "user"):
					give(&place.user, value, sshLiteralWord(value))
				case sshEqualFoldASCII(keyword, "port"):
					give(&place.port, value, sshLiteralWord(value))
				}
			}
			// The operand ends the argument.
			break
		}
	}
	place.certain = true
	return place
}

// sshWhitespace is OpenSSH's WHITESPACE (misc.h).
const sshWhitespace = " \t\r\n"

// sshOptionLine is the keyword and value of an -o line as ssh reads a
// configuration line (process_config_line_depth in OpenSSH's readconf.c):
// trailing whitespace and form feeds go, except the first byte; the
// keyword is the first token, or the second when the first is empty; and
// a line without a keyword, or whose keyword starts with `#`, sets
// nothing and gives an empty keyword. The value is still to be split by
// ssh, so it counts as known only when sshLiteralWord holds.
func sshOptionLine(line string) (keyword, value string) {
	end := len(line)
	for end > 1 && strings.IndexByte(sshWhitespace+"\f", line[end-1]) >= 0 {
		end--
	}
	if line = line[:end]; line == "" {
		return "", ""
	}
	keyword, rest, more, ok := sshConfigToken(line)
	if ok && keyword == "" && more {
		keyword, rest, more, ok = sshConfigToken(rest)
	}
	if !ok || keyword == "" || keyword[0] == '\n' || keyword[0] == '#' {
		return "", ""
	}
	if !more {
		rest = ""
	}
	return keyword, strings.TrimLeft(rest, sshWhitespace)
}

// sshConfigToken is OpenSSH's strdelim (misc.c): the first token of s and
// what follows it. A token ends at whitespace, `=` or `"`. A `"` joins the
// text up to the next `"` to the token, and only whitespace after that
// quote is skipped; after another delimiter, whitespace and at most one
// `=` in all are. more is false when no delimiter follows the token (ssh's
// NULL), and ok is false for an unmatched quote.
func sshConfigToken(s string) (token, rest string, more, ok bool) {
	at := strings.IndexAny(s, sshWhitespace+`"=`)
	if at < 0 {
		return s, "", false, true
	}
	if s[at] == '"' {
		quoted := s[at+1:]
		end := strings.IndexByte(quoted, '"')
		if end < 0 {
			return "", "", false, false
		}
		return s[:at] + quoted[:end], strings.TrimLeft(quoted[end+1:], sshWhitespace), true, true
	}
	rest = strings.TrimLeft(s[at+1:], sshWhitespace)
	if s[at] != '=' {
		if after, equals := strings.CutPrefix(rest, "="); equals {
			rest = strings.TrimLeft(after, sshWhitespace)
		}
	}
	return s[:at], rest, true, true
}

// sshLiteralWord is whether ssh stores an -o value exactly as written, as
// it stores a -l or -p operand: a non-empty word without whitespace,
// control characters, quotes, a backslash, `#` or `=`, which ssh's
// argument splitting may split, unquote, unescape or end.
func sshLiteralWord(word string) bool {
	return word != "" && !strings.ContainsFunc(word, func(c rune) bool {
		return c <= ' ' || c == 0x7f || strings.ContainsRune(`"'\#=`, c)
	})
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
	refreshed := *s
	refreshed.Environment = maps.Clone(s.Environment)
	connection := recorded
	connection.IdentityFile = now.IdentityFile
	connection.ExtraArgs = slices.Clone(now.ExtraArgs)
	refreshed.Connection = TargetConnectionSsh{SSH: connection}
	return &refreshed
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
