// Port of mj-client/src/settings/edit.rs.

// How an edit changes a settings draft. Every surface applies edits through
// these functions, so a value means the same thing whichever one typed it.
//
// Rust returns Result<_, String> here; the Go error's text is that string.

package client

import (
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func clearReviewLegacy(draft *any) {
	settingsPointerMut(draft, "/review", func(review *any) {
		object, ok := (*review).(jsonvalue.Object)
		if !ok || object == nil {
			return
		}
		object.SwapDelete("trigger")
		object.SwapDelete("count")
		object.SwapDelete("profile")
		object.SwapDelete("effort")
		if _, found := object.Get("reviewers"); !found {
			object.Set("reviewers", []any{})
		}
		*review = object
	})
}

// SettingInput is what a person gave a setting: text typed into a field, or
// one of the values the setting offers.
//
//sumtype:decl
type SettingInput interface {
	isSettingInput()
}

type SettingInputText struct{ Value string }

// SettingInputChoice is one of the setting's offered values (a jsonvalue
// value).
type SettingInputChoice struct{ Value any }

func (SettingInputText) isSettingInput()   {}
func (SettingInputChoice) isSettingInput() {}

// settingGone is the failure of an edit whose setting is no longer in the
// draft.
func (s SettingsText) settingGone() error {
	return settingsError(s.loc.T("This setting no longer exists."))
}

// ApplyValue sets the scalar at path from what was typed or chosen. Returns
// the text the field now holds when applying it rewrote the text, as
// expanding `~` in a local path does.
func ApplyValue(draft *any, path []string, input SettingInput) (*string, error) {
	return settingsHere().ApplyValue(draft, path, input)
}

// ApplyValue is ApplyValue with its refusals in s's language.
func (s SettingsText) ApplyValue(draft *any, path []string, input SettingInput) (*string, error) {
	var text string
	var choice any
	hasChoice := false
	switch typed := input.(type) {
	case SettingInputText:
		text = typed.Value
	case SettingInputChoice:
		choice, hasChoice = typed.Value, true
	}
	if modelFieldPath(path) {
		var value any = text
		if hasChoice {
			value = choice
		}
		_, err := WriteModelSelection(draft, path[:len(path)-1], value)
		return nil, err
	}
	var rewritten *string
	parent := path[:len(path)-1]
	parentValue, found := settingsPointer(*draft, Pointer(parent))
	if !found {
		return nil, s.settingGone()
	}
	key := path[len(path)-1]
	isPrefix := slices.Equal(path, []string{"interface", "prefix"})
	defaults := Defaults(parent, parentValue)
	number, isNumber := WholeNumberOf(path)
	clear := !hasChoice && text == "" &&
		(settingsHasNull(defaults, key) || isPrefix || (isNumber && number.Defaulted))
	if !clear && text != "" && !hasChoice {
		if kind, ok := PathKindOf(path); ok {
			switch kind {
			case PathKindLocal:
				expanded, err := core.ExpandLocal(text)
				if err != nil {
					return nil, settingsError(s.loc.Reason(err))
				}
				if expanded != text {
					rewritten = &expanded
				}
				text = expanded
			case PathKindRelativeDestination:
				if err := core.ValidateRelativeDestination(text); err != nil {
					return nil, settingsError(s.loc.Reason(err))
				}
				needs, err := core.NeedsHome(text)
				if err != nil {
					return nil, settingsError(s.loc.Reason(err))
				}
				if needs {
					return nil, settingsError(s.loc.T("Repository destinations must be safe relative paths; ~ is not supported."))
				}
			default:
			}
		}
	}
	old, found := settingsPointer(*draft, Pointer(path))
	if !found {
		return nil, s.settingGone()
	}
	old = settingsClone(old)
	var value any
	switch {
	case clear && isPrefix:
		value = core.DefaultPrefix
	case clear:
		value = nil
	case hasChoice:
		value = choice
	case isNumber:
		parsed, err := s.ParseWholeNumber(number, text)
		if err != nil {
			return nil, err
		}
		value = parsed
	case IsBuildCacheBudget(path):
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			value = nil
		} else {
			gigabytes, err := parseRustUint64(trimmed)
			if err != nil {
				return nil, settingsError(s.loc.T("Enter a whole number of gigabytes."))
			}
			if gigabytes == 0 {
				return nil, settingsError(s.loc.T("Enter at least 1 GB, or clear the field to use the default."))
			}
			value = core.BuildCacheSizeFromGigabytes(gigabytes)
		}
	case strings.TrimSpace(text) == "" && old == nil:
		value = nil
	default:
		value = text
	}
	// An empty optional field means the account/runtime default.
	parentPath := slices.Clone(parent)
	parentNow, _ := settingsPointer(*draft, Pointer(parentPath))
	defaults = Defaults(parentPath, parentNow)
	if wiretypes.SettingsEqual(value, "") && settingsHasNull(defaults, key) {
		value = nil
	}
	if text, ok := value.(string); ok && isJevKey(path) {
		reference, isReference, err := core.EnvironmentValueTypedReference(text)
		if isReference {
			if err != nil {
				return nil, settingsError(s.loc.Reason(err))
			}
			encoded, err := wiretypes.SettingsToValue(reference)
			if err != nil {
				return nil, settingsError(s.loc.Reason(err))
			}
			value = encoded
		} else if err := validateJevKey(path, text); err != nil {
			return nil, settingsError(s.loc.Reason(err))
		}
	}
	if text, ok := value.(string); ok && settingsPathIs(path, "jev", "endpoint") {
		if err := core.JevConfigValidateEndpoint(strings.TrimSpace(text)); err != nil {
			return nil, settingsError(s.loc.Reason(err))
		}
	}
	if bucket, ok := value.(string); ok && settingsPathIs(path, "targets", "*", "keep_bucket") && bucket != "" {
		if _, _, _, err := core.ParseEc2KeepBucket(bucket); err != nil {
			return nil, settingsError(s.loc.T("Enter off or a valid s3://bucket[/prefix] location."))
		}
	}
	if isPrefix {
		var keys core.KeysConfig
		if err := settingsFromValue(settingsGet(*draft, "keys"), &keys); err != nil {
			return nil, settingsError(s.loc.Reason(err))
		}
		keys.Prefix, _ = value.(string)
		if _, err := keys.Resolve(); err != nil {
			return nil, settingsError(s.loc.Reason(err))
		}
	}
	if clear && !settingsHasNull(defaults, key) && !isPrefix && !(isNumber && number.Defaulted) {
		return nil, settingsError(s.loc.T("This setting is required. Choose a value instead of clearing it."))
	}
	changed := !wiretypes.SettingsEqual(old, value)
	if key == "kind" {
		oldParent, _ := settingsPointer(*draft, Pointer(parentPath))
		oldParent = settingsClone(oldParent)
		replacement := Defaults(parentPath, jsonvalue.Object{{Key: "kind", Value: value}}).(jsonvalue.Object)
		for i := range replacement {
			if replacement[i].Key == "kind" {
				continue
			}
			previous, found := settingsObjectGet(oldParent, replacement[i].Key)
			if !found {
				continue
			}
			if replacement[i].Key == "memory_hard_limit" {
				if standard, ok := settingsObjectGet(defaults, replacement[i].Key); ok && wiretypes.SettingsEqual(standard, previous) {
					continue
				}
			}
			replacement[i].Value = settingsClone(previous)
		}
		replacement.Set("kind", value)
		settingsPointerMut(draft, Pointer(parentPath), func(target *any) { *target = replacement })
	} else {
		settingsPointerMut(draft, Pointer(path), func(target *any) { *target = value })
	}
	// An address, model or key belongs to the provider it was entered for,
	// and a key to the address: keeping one across a change would send it
	// somewhere else.
	if changed && settingsPathIs(path, "jev", "provider") {
		for _, field := range []string{"endpoint", "model", "api_key"} {
			settingsPointerMut(draft, Pointer([]string{"jev", field}), func(target *any) { *target = nil })
		}
	}
	if changed && settingsPathIs(path, "jev", "endpoint") {
		settingsPointerMut(draft, Pointer([]string{"jev", "api_key"}), func(target *any) { *target = nil })
	}
	if changed && len(path) == 3 && path[0] == "targets" && (key == "machine" || key == "kind") {
		refreshKeepS3Target(draft, path[1])
	}
	if changed && len(path) >= 3 && path[0] == "machines" && (path[2] == "identity_file" || path[2] == "extra_args" || path[2] == "kind") {
		for _, id := range RuntimeIDsOnMachine(*draft, path[1]) {
			refreshKeepS3Target(draft, id)
		}
	}
	if changed && len(path) == 4 && key == "model" &&
		((path[0] == "subagents" && isSettingsTask(path[1])) || (path[0] == "review" && path[1] == "reviewers")) {
		settingsPointerMut(draft, Pointer(path[:3]), func(entry *any) {
			if object, ok := (*entry).(jsonvalue.Object); ok {
				object.Set("effort", nil)
				*entry = object
			}
		})
	}
	if changed && len(path) == 4 && path[0] == "review" && path[1] == "reviewers" {
		clearReviewLegacy(draft)
	}
	return rewritten, nil
}

// settingsObjectGet is `value.get(key)` on an object: the member, when there
// is one.
func settingsObjectGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// Stage sets the setting at page path to value the way a person would in
// Settings: a checkbox is ticked or cleared, a listed value is chosen, and
// anything else is typed, so it is checked and rewritten exactly as typing
// it would be. A nil value (JSON null) clears the field.
func Stage(draft *any, path []string, value any) error {
	return settingsHere().Stage(draft, path, value)
}

// Stage is Stage with its refusals in s's language.
func (s SettingsText) Stage(draft *any, path []string, value any) error {
	current, found := settingsPointer(*draft, Pointer(path))
	if !found {
		return settingsError(s.loc.T("there is no such setting"))
	}
	if settingsIsObject(current) || settingsIsArray(current) {
		return settingsError(s.loc.T("this is a page of settings; name one of the settings on it"))
	}
	for depth := 1; depth < len(path); depth++ {
		parent := path[:depth]
		parentValue, found := settingsPointer(*draft, Pointer(parent))
		if !found {
			return s.settingGone()
		}
		if HiddenKey(parent, parentValue, path[depth]) {
			return settingsError(s.loc.T("Settings does not offer this setting here"))
		}
	}
	if modelFieldPath(path) {
		parsed, err := ParseStagedModelSelection(*draft, path[:len(path)-1], value)
		if err != nil {
			return err
		}
		changed, err := WriteModelSelection(draft, path[:len(path)-1], parsed)
		if changed {
			invalidateModelEfforts(draft, path[:len(path)-1])
		}
		return err
	}
	if wanted, ok := value.(bool); ok {
		if held, ok := current.(bool); ok {
			if held != wanted {
				if _, err := s.Toggle(draft, path); err != nil {
					return err
				}
			}
			return nil
		}
	}
	choices := Choices(StoragePath(path), *draft)
	if len(choices) > 1 && value != nil {
		if !settingsContains(choices, value) {
			var listed []string
			for _, choice := range choices {
				if choice != nil {
					listed = append(listed, settingsDisplay(choice))
				}
			}
			return settingsError(s.loc.F("%s is not one of %s", settingsDisplay(value), strings.Join(listed, ", ")))
		}
		_, err := s.ApplyValue(draft, path, SettingInputChoice{Value: value})
		return err
	}
	var text string
	switch typed := value.(type) {
	case nil:
	case string:
		text = typed
	case jsonvalue.Object, []any:
		return settingsError(s.loc.T("give one value; set a list or table one setting at a time"))
	default:
		text = settingsDisplay(value)
	}
	_, err := s.ApplyValue(draft, path, SettingInputText{Value: text})
	return err
}

// StageAll stages every edit, or none: the draft changes only when each edit
// applies and the result is a configuration that could be saved. Paths may
// use the stored spelling of an Interface setting (`theme`, `keys.prefix`).
// Returns the page path of each edit, in order.
func StageAll(draft *any, edits []wiretypes.SettingEdit) ([][]string, error) {
	return settingsHere().StageAll(draft, edits)
}

// StageAll is StageAll with its refusals in s's language.
func (s SettingsText) StageAll(draft *any, edits []wiretypes.SettingEdit) ([][]string, error) {
	if len(edits) == 0 {
		return nil, settingsError(s.loc.T("name at least one setting to change"))
	}
	staged := settingsClone(*draft)
	paths := make([][]string, 0, len(edits))
	for _, edit := range edits {
		path := PagePath(edit.Path)
		var value any
		if len(edit.Value) > 0 {
			parsed, err := jsonvalue.Parse(edit.Value)
			if err != nil {
				return nil, settingsError(s.loc.F("%s: %v", edit.Dotted(), s.loc.Reason(err)))
			}
			value = parsed
		}
		if err := s.Stage(&staged, path, value); err != nil {
			return nil, settingsError(s.loc.F("%s: %v", edit.Dotted(), s.loc.Reason(err)))
		}
		paths = append(paths, path)
	}
	config, err := ConfigFromDraft(settingsClone(staged))
	if err == nil {
		err = config.Validate()
	}
	if err == nil {
		// A draft that is not a configuration yet has nothing to compare
		// with; the save compares with the file.
		if previous, previousErr := ConfigFromDraft(settingsClone(*draft)); previousErr == nil {
			err = config.ValidateEditFrom(previous)
		}
	}
	if err != nil {
		return nil, settingsError(s.loc.F("these settings would not save: %v", s.loc.Reason(err)))
	}
	*draft = staged
	return paths, nil
}

// ProfileChangeNotice warns when a draft edit withdraws a model or effort
// still selected elsewhere.
func ProfileChangeNotice(before, after any, capabilities *core.ProfileCapabilitiesSnapshot, beforeKeys map[string]string) *string {
	beforeConfig, err := ConfigFromDraft(before)
	if err != nil {
		return nil
	}
	afterConfig, err := ConfigFromDraft(after)
	if err != nil {
		return nil
	}
	afterKeys := core.CarryCapabilityKeys(&beforeConfig, beforeKeys, &afterConfig)
	beforeView := core.ProfileCapabilitiesView{Snapshot: capabilities, Config: &beforeConfig, Keys: beforeKeys}
	afterView := core.ProfileCapabilitiesView{Snapshot: capabilities, Config: &afterConfig, Keys: afterKeys}
	return core.FormatOrphanedModelUsesNotice(settingsHere().loc, core.OrphanedModelUses(beforeView, afterView))
}

// Toggle flips the checkbox at path, returning a notice for a disabled
// profile.
func Toggle(draft *any, path []string) (*string, error) {
	return settingsHere().Toggle(draft, path)
}

// Toggle is Toggle in s's language.
func (s SettingsText) Toggle(draft *any, path []string) (*string, error) {
	var failure error
	enabled := false
	found := settingsPointerMut(draft, Pointer(path), func(value *any) {
		held, ok := (*value).(bool)
		if !ok {
			failure = settingsError(s.loc.T("This setting is not a checkbox."))
			return
		}
		enabled = !held
		*value = enabled
	})
	if !found {
		return nil, s.settingGone()
	}
	if failure != nil {
		return nil, failure
	}
	if len(path) != 3 || path[0] != "profiles" || path[2] != "enabled" || enabled {
		return nil, nil
	}
	notice := s.loc.F("Disabled profile %s.", buildIdentityDebug(path[1]))
	return &notice, nil
}

// EditAddEntry is Rust's settings::edit::add_entry (renamed: settings/view's
// AddEntry type keeps the name). It adds an entry to the collection at
// collection. A list grows by one default entry; a named collection needs
// the new entry's name, except Machines, which takes the SSH destination
// and names the machine after its host (AddPrompt says which a collection
// asks for). Returns the new entry's path.
func EditAddEntry(draft *any, collection []string, name *string) ([]string, error) {
	return settingsHere().EditAddEntry(draft, collection, name)
}

// EditAddEntry is EditAddEntry with its refusals in s's language.
func (s SettingsText) EditAddEntry(draft *any, collection []string, name *string) ([]string, error) {
	isReviewers := slices.Equal(collection, []string{"review", "reviewers"})
	if _, found := settingsPointer(*draft, Pointer(collection)); isReviewers && !found {
		review, ok := settingsGet(*draft, "review").(jsonvalue.Object)
		if !ok {
			return nil, settingsError(s.loc.T("This list no longer exists."))
		}
		review.Set("reviewers", []any{})
		settingsPointerMut(draft, "/review", func(value *any) { *value = review })
	}
	value, found := settingsPointer(*draft, Pointer(collection))
	if !found {
		return nil, settingsError(s.loc.T("This list no longer exists."))
	}
	path := slices.Clone(collection)
	if array, ok := value.([]any); ok {
		if isReviewers && len(array) >= core.MaxReviewers {
			return nil, settingsError(s.loc.T("At most three reviewers are allowed."))
		}
		isSubagentList := len(collection) == 2 && collection[0] == "subagents" && isSettingsTask(collection[1])
		var entry any
		switch {
		case isReviewers || isSubagentList:
			entry = jsonvalue.Object{{Key: "harness", Value: nil}, {Key: "model", Value: ""}, {Key: "effort", Value: nil}}
		case len(collection) > 0 && collection[len(collection)-1] == "repositories":
			entry = RepositoryDefault()
		default:
			entry = ""
		}
		array = append(array, entry)
		settingsPointerMut(draft, Pointer(collection), func(target *any) { *target = array })
		path = append(path, strconv.Itoa(len(array)-1))
		if isReviewers {
			clearReviewLegacy(draft)
		}
		return path, nil
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, settingsError(s.loc.T("Entries cannot be added here."))
	}
	entryName := ""
	if name != nil {
		entryName = strings.TrimSpace(*name)
	}
	if isMachines(collection) {
		machineID, entry, err := s.machineFromDestination(*draft, entryName)
		if err != nil {
			return nil, err
		}
		object.Set(machineID, entry)
		settingsPointerMut(draft, Pointer(collection), func(target *any) { *target = object })
		return append(path, machineID), nil
	}
	if entryName == "" {
		return nil, settingsError(s.loc.T("Choose a name for the new entry."))
	}
	if _, exists := object.Get(entryName); exists {
		return nil, settingsError(s.loc.F("An entry named %s already exists.", buildIdentityDebug(entryName)))
	}
	path = append(path, entryName)
	var entry any
	if IsEnvironment(collection) {
		entry = ""
	} else {
		entry = Defaults(path, jsonvalue.Object{})
	}
	object.Set(entryName, entry)
	settingsPointerMut(draft, Pointer(collection), func(target *any) { *target = object })
	return path, nil
}

func isMachines(collection []string) bool {
	return slices.Equal(collection, []string{"machines"})
}

// AddPrompt is what a named collection asks for when an entry is added to
// it. A machine is added by what a person would hand ssh, which is the one
// thing they know about it; every other collection takes the entry's name.
func AddPrompt(collection []string) string { return settingsHere().AddPrompt(collection) }

// AddPrompt is AddPrompt in s's language.
func (s SettingsText) AddPrompt(collection []string) string {
	if isMachines(collection) {
		return s.loc.T("SSH destination: user@host, or a Host from your SSH config")
	}
	return s.loc.T("Name for the new entry")
}

// machineFromDestination is the SSH machine a destination describes, with
// the id it gets. The machine is named after the host, so the one answer
// gives it a name, a host, a user and a port.
func (s SettingsText) machineFromDestination(draft any, destination string) (string, jsonvalue.Object, error) {
	connection, err := s.ParseSSHDestination(destination)
	if err != nil {
		return "", nil, err
	}
	machines, _ := settingsObject(settingsGet(draft, "machines"))
	for _, member := range machines {
		encoded, err := jsonvalue.Marshal(member.Value)
		if err != nil {
			continue
		}
		machine, err := core.UnmarshalMachineJSON(encoded)
		if err != nil {
			continue
		}
		// The configuration refuses two machines that are one connection;
		// it decides what one connection is.
		if ssh, ok := machine.(core.MachineSsh); ok && core.SSHConnectionEqual(ssh.SSH, connection) {
			return "", nil, settingsError(s.loc.F("Machine %s already connects to %s.", member.Key, destination))
		}
	}
	// A machine's bare runtime takes the machine's own id, so an id a
	// runtime already has would leave the two with different names.
	taken := map[string]struct{}{core.LocalMachineID: {}}
	for _, section := range []string{"machines", "targets"} {
		entries, _ := settingsObject(settingsGet(draft, section))
		for _, member := range entries {
			taken[member.Key] = struct{}{}
		}
	}
	entry, ok := machineDefaults("ssh").(jsonvalue.Object)
	if !ok {
		panic("an SSH machine's defaults are an object")
	}
	entry.Set("host", connection.Host)
	if connection.User != nil {
		entry.Set("user", *connection.User)
	}
	args := make([]any, 0, len(connection.ExtraArgs))
	for _, arg := range connection.ExtraArgs {
		args = append(args, arg)
	}
	entry.Set("extra_args", args)
	return core.UniqueConfigID(taken, machineIDBase(connection.Host)), entry, nil
}

// ParseSSHDestination is the connection a person means by what they would
// type after `ssh`: `host`, `user@host`, a Host from their SSH
// configuration, `host:port`, an IPv6 address bare or in brackets, or an
// `ssh://[user@]host[:port]` URI. A port becomes `-p`, because a stored host
// is only a host: Mjolnir hands it to scp as well, which reads anything after
// a colon as a path.
func ParseSSHDestination(destination string) (core.SshConnection, error) {
	return settingsHere().ParseSSHDestination(destination)
}

// ParseSSHDestination is ParseSSHDestination with its refusals in s's
// language.
func (s SettingsText) ParseSSHDestination(destination string) (core.SshConnection, error) {
	destination = strings.TrimSpace(destination)
	notDestination := func() (core.SshConnection, error) {
		return core.SshConnection{}, settingsError(s.loc.F(
			"%s is not an SSH destination. Enter user@host, host:port, or a Host from your SSH config.",
			buildIdentityDebug(destination)))
	}
	switch {
	case destination == "":
		return core.SshConnection{}, settingsError(s.loc.T("Enter the machine's SSH destination: user@host, or a Host from your SSH config."))
	// ssh would read it as an option, and nothing else here may either.
	case strings.HasPrefix(destination, "-"):
		return core.SshConnection{}, settingsError(s.loc.T("An SSH destination cannot start with '-'."))
	case strings.ContainsFunc(destination, unicode.IsSpace):
		return notDestination()
	}
	var user, host, port string
	if rest, ok := strings.CutPrefix(destination, "ssh://"); ok {
		parsed, err := url.Parse("ssh://" + rest)
		if err != nil || parsed.Host == "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return notDestination()
		}
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return core.SshConnection{}, settingsError(s.loc.T("Leave the password out of the destination: Mjolnir connects with your SSH keys."))
		}
		user, host, port = parsed.User.Username(), parsed.Hostname(), parsed.Port()
	} else {
		host = destination
		if at := strings.LastIndexByte(destination, '@'); at >= 0 {
			user, host = destination[:at], destination[at+1:]
		}
		switch {
		case strings.HasPrefix(host, "["):
			// [address] or [address]:port.
			end := strings.IndexByte(host, ']')
			if end < 0 {
				return notDestination()
			}
			rest := host[end+1:]
			host = host[1:end]
			if rest != "" {
				var hasPort bool
				if port, hasPort = strings.CutPrefix(rest, ":"); !hasPort {
					return notDestination()
				}
			}
		case strings.Count(host, ":") == 1:
			host, port, _ = strings.Cut(host, ":")
		case strings.Count(host, ":") > 1:
			// Only an IPv6 address has several colons.
			if _, err := netip.ParseAddr(host); err != nil {
				return notDestination()
			}
		}
	}
	if host == "" || strings.HasPrefix(host, "-") || strings.Contains(user, "@") || (user == "" && strings.HasSuffix(destination, "@"+host)) {
		return notDestination()
	}
	connection := core.SshConnection{Host: host, ExtraArgs: []string{}}
	if user != "" {
		connection.User = &user
	}
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return notDestination()
		}
		if number != 22 {
			connection.ExtraArgs = []string{"-p", strconv.FormatUint(number, 10)}
		}
	}
	return connection, nil
}

// machineIDBase is the id a machine reached at host would like: the name
// people call it by. A DNS name is known by its first label; an address has
// nothing shorter. Bytes an id cannot hold become '-'.
func machineIDBase(host string) string {
	name := host
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err != nil {
		name, _, _ = strings.Cut(host, ".")
	}
	id := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, name)
	id = strings.Trim(id, "-.")
	if len(id) > 64 {
		id = id[:64]
	}
	if core.ValidateID("machine", id) != nil {
		return "machine"
	}
	return id
}

// Removal is what removing an entry took with it.
type Removal struct {
	// Removed is every path that no longer exists: the entry, and the
	// runtimes of a removed machine.
	Removed [][]string
	// ListIndex is the removed entry's index when it was in a list, whose
	// later entries have each moved up by one.
	ListIndex *int
	Notice    *string
}

// RuntimeIDsOnMachine is the runtimes that run on machineID.
func RuntimeIDsOnMachine(draft any, machineID string) []string {
	targets, ok := settingsObject(settingsGet(draft, "targets"))
	if !ok {
		return []string{}
	}
	ids := []string{}
	for _, target := range targets {
		machine, ok := settingsString(settingsGet(target.Value, "machine"))
		if !ok {
			machine = core.LocalMachineID
		}
		if machine == machineID {
			ids = append(ids, target.Key)
		}
	}
	return ids
}

// Removable is whether the entry at path is one a person may remove.
func Removable(draft any, path []string) bool {
	if len(path) == 0 {
		return false
	}
	key, parent := path[len(path)-1], path[:len(path)-1]
	value, found := settingsPointer(draft, Pointer(parent))
	return found && IsCollection(parent, value) &&
		!(slices.Equal(parent, []string{"machines"}) && key == core.LocalMachineID)
}

// RemoveEntry removes the collection entry at path.
func RemoveEntry(draft *any, path []string) (Removal, error) {
	return settingsHere().RemoveEntry(draft, path)
}

// RemoveEntry is RemoveEntry in s's language.
func (s SettingsText) RemoveEntry(draft *any, path []string) (Removal, error) {
	if len(path) == 0 {
		return Removal{}, settingsError(s.loc.T("The settings themselves cannot be removed."))
	}
	key, parent := path[len(path)-1], path[:len(path)-1]
	if value, found := settingsPointer(*draft, Pointer(parent)); !found || !IsCollection(parent, value) {
		return Removal{}, settingsError(s.loc.T("Only entries of a list can be removed."))
	}
	isMachines := slices.Equal(parent, []string{"machines"})
	if isMachines && key == core.LocalMachineID {
		return Removal{}, settingsError(s.loc.T("This machine is always available."))
	}
	// A runtime cannot outlive the machine it names, so removing a machine
	// takes its runtimes with it. Left behind, they would make the next save
	// fail on a machine the file no longer defines.
	var runtimes []string
	if isMachines {
		runtimes = RuntimeIDsOnMachine(*draft, key)
	}
	removed := [][]string{slices.Clone(path)}
	var listIndex *int
	var failure error
	removedFromList := false
	settingsPointerMut(draft, Pointer(parent), func(target *any) {
		switch typed := (*target).(type) {
		case jsonvalue.Object:
			typed.SwapDelete(key)
			*target = typed
		case []any:
			index, err := parseRustUint64(key)
			if err != nil || index >= uint64(len(typed)) {
				failure = settingsError(s.loc.T("This list entry does not exist."))
				return
			}
			*target = slices.Delete(typed, int(index), int(index)+1)
			position := int(index)
			listIndex = &position
			removedFromList = true
		}
	})
	if failure != nil {
		return Removal{}, failure
	}
	if removedFromList && slices.Equal(parent, []string{"review", "reviewers"}) {
		clearReviewLegacy(draft)
	}
	if removedFromList && len(parent) == 3 && parent[0] == "machines" && parent[2] == "extra_args" {
		for _, id := range RuntimeIDsOnMachine(*draft, parent[1]) {
			refreshKeepS3Target(draft, id)
		}
	}
	var notice *string
	if targets, ok := settingsObject(settingsGet(*draft, "targets")); ok && len(runtimes) > 0 {
		for _, runtime := range runtimes {
			targets.SwapDelete(runtime)
			removed = append(removed, []string{"targets", runtime})
		}
		settingsSet(draft, targets, "targets")
		var text string
		if len(runtimes) == 1 {
			text = s.loc.F("Removed machine %s and its runtime %s.", buildIdentityDebug(key), buildIdentityDebug(runtimes[0]))
		} else {
			quoted := make([]string, len(runtimes))
			for i, runtime := range runtimes {
				quoted[i] = buildIdentityDebug(runtime)
			}
			text = s.loc.Count(int64(len(runtimes)), "Removed machine %s and its %d runtime %s.", "Removed machine %s and its %d runtimes %s.",
				buildIdentityDebug(key), len(runtimes), strings.Join(quoted, ", "))
		}
		notice = &text
	}
	return Removal{Removed: removed, ListIndex: listIndex, Notice: notice}, nil
}

// validateJevKey checks a classifier key typed as a literal.
func validateJevKey(path []string, key string) error {
	if settingsPathIs(path, "jev", "api_key") {
		return core.JevConfigValidateAPIKey(key)
	}
	return core.JevConfigValidateFastinoKey(key)
}
