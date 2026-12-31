// Port of mj-core/src/config/secrets.rs.
//
// Environment values that name a secret instead of holding it.
//
// A profile's or container's `environment` table accepts three forms per
// entry. A plain string is passed through as written. `{ from_env = "NAME" }`
// reads NAME from the process that loads the configuration.
// `{ from_secret = "NAME" }` reads NAME from `secrets.toml` beside
// `config.toml`, a flat table of string values that is never copied with the
// configuration.
//
// References are resolved while the configuration is read, so every consumer
// sees plain strings, and they are serialized as written, so a save keeps the
// reference rather than the value it stood for. A reference that cannot be
// resolved leaves its entry out of the values and is recorded instead: the
// profile or container that needs it is unusable until it resolves, but the
// configuration still loads. Environment.EnsureResolved reports it wherever
// that owner is about to be used.
//
// Rust scopes the active resolver and the sources-only switch to the reading
// thread. Here they belong to the reading goroutine: a scope records them
// under the goroutine's id for the duration of its read, so a decode sees only
// its own scope, scopes nest as Rust's do, and concurrent reads on other
// goroutines are unaffected.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BurntSushi/toml"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SecretsFile is the secrets file's name, beside config.toml.
const SecretsFile = "secrets.toml"

// SecretsPath is this instance's secrets file.
func SecretsPath() string { return CurrentConfigLayout().SecretsTOML() }

// SecretsPathBeside is the secrets file beside a configuration file.
func SecretsPathBeside(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), SecretsFile)
}

// EnvironmentValue is one environment entry as the configuration spells it.
//
//sumtype:decl
type EnvironmentValue interface {
	isEnvironmentValue()
	IsReference() bool
	name() string
	MarshalJSON() ([]byte, error)
}

type EnvironmentValueLiteral struct{ Value string }

// EnvironmentValueFromEnv is read from the loading process's environment.
type EnvironmentValueFromEnv struct{ Value string }

// EnvironmentValueFromSecret is read from the secrets file.
type EnvironmentValueFromSecret struct{ Value string }

func (EnvironmentValueLiteral) isEnvironmentValue()    {}
func (EnvironmentValueFromEnv) isEnvironmentValue()    {}
func (EnvironmentValueFromSecret) isEnvironmentValue() {}

func (EnvironmentValueLiteral) IsReference() bool    { return false }
func (EnvironmentValueFromEnv) IsReference() bool    { return true }
func (EnvironmentValueFromSecret) IsReference() bool { return true }

func (v EnvironmentValueLiteral) name() string    { return v.Value }
func (v EnvironmentValueFromEnv) name() string    { return v.Value }
func (v EnvironmentValueFromSecret) name() string { return v.Value }

func (v EnvironmentValueLiteral) MarshalJSON() ([]byte, error) { return json.Marshal(v.Value) }

func (v EnvironmentValueFromEnv) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.field("from_env", v.Value)
	return object.finish()
}

func (v EnvironmentValueFromSecret) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.field("from_secret", v.Value)
	return object.finish()
}

// UnmarshalEnvironmentValueJSON reads an EnvironmentValue: a string,
// `{ from_env = "NAME" }`, or `{ from_secret = "NAME" }`.
func UnmarshalEnvironmentValueJSON(data []byte) (EnvironmentValue, error) {
	var literal string
	if json.Unmarshal(data, &literal) == nil {
		return EnvironmentValueLiteral{Value: literal}, nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	opening, err := decoder.Token()
	if delimiter, ok := opening.(json.Delim); err != nil || !ok || delimiter != '{' {
		return nil, fmt.Errorf("invalid type: %s, expected a string, `{ from_env = \"NAME\" }`, or `{ from_secret = \"NAME\" }`",
			serdeUnexpected(data))
	}
	var found EnvironmentValue
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		var name string
		if err := decoder.Decode(&name); err != nil {
			return nil, err
		}
		var value EnvironmentValue
		switch key {
		case "from_env":
			value = EnvironmentValueFromEnv{Value: name}
		case "from_secret":
			value = EnvironmentValueFromSecret{Value: name}
		default:
			return nil, fmt.Errorf("unknown field `%s`, expected `from_env` or `from_secret`", key)
		}
		if found != nil {
			return nil, errors.New("an environment reference names one of from_env or from_secret, not both")
		}
		if strings.TrimSpace(value.name()) == "" {
			return nil, fmt.Errorf("%s names nothing", key)
		}
		found = value
	}
	if found == nil {
		return nil, errors.New("an environment reference needs from_env or from_secret")
	}
	return found, nil
}

// EnvironmentValueTypedReference interprets a TOML inline table or the JSON
// form Settings displays (Rust's EnvironmentValue::typed_reference). Anything
// else is a literal, which the caller validates in context: ok is false. With
// ok, err says the table is not a reference.
func EnvironmentValueTypedReference(text string) (value EnvironmentValue, ok bool, err error) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") {
		return nil, false, nil
	}
	parsed, decodeErr := UnmarshalEnvironmentValueJSON([]byte(text))
	if decodeErr != nil {
		parsed = environmentValueFromTOMLTable("value = " + text)
	}
	if parsed == nil || !parsed.IsReference() {
		return nil, true, l10n.NewError("Enter a reference like { from_secret = \"NAME\" } or { from_env = \"NAME\" }.")
	}
	return parsed, true, nil
}

// environmentValueFromTOMLTable is Rust's
// `toml::from_str::<BTreeMap<String, EnvironmentValue>>(document)` followed
// by taking `value`: nil unless the document parses and every entry is an
// environment value.
func environmentValueFromTOMLTable(document string) EnvironmentValue {
	table, err := decodeTOMLDocument(document)
	if err != nil {
		return nil
	}
	var found EnvironmentValue
	for key, entry := range table {
		encoded, err := json.Marshal(entry)
		if err != nil {
			return nil
		}
		value, err := UnmarshalEnvironmentValueJSON(encoded)
		if err != nil {
			return nil
		}
		if key == "value" {
			found = value
		}
	}
	return found
}

// Environment is an environment table: the entries as written, the values
// they stand for, and what Mjolnir found out about the same names elsewhere.
// Reading gives the resolved values; serializing gives the entries as written.
//
// The table is loaded once and used on this machine and on every session's
// host, and only Windows ignores the case of a name. So loading only records
// where each value came from, under the names as written. Which of them a
// process reads is decided by the methods that take its system.
type Environment struct {
	sources map[string]EnvironmentValue
	// resolved holds the values of the entries.
	resolved map[string]string
	// unresolved holds each entry whose reference did not resolve, with what
	// it needs. Such an entry has no resolved value.
	unresolved map[string]error
	// inherited holds values from the loading process's environment. Any
	// entry for the same name outranks them.
	inherited map[string]string
	// supplied holds values that outrank every entry for the same name, each
	// with where Mjolnir found it.
	supplied map[string]suppliedValue
	// refused holds the names that no value may be used for, and why.
	refused map[string]error
	// unsupplied holds why Mjolnir found no value of its own for a name. It
	// matters only where no entry supplies the name either. A slice is
	// replaced, never changed in place, so a Clone may share it.
	unsupplied map[string][]unsuppliedReason
}

// unsuppliedReason is one reason Mjolnir found no value of its own for a
// name: its kind, which the refusal words are chosen from, and the error,
// which names files, so it is only a cause.
type unsuppliedReason struct {
	kind  unsuppliedKind
	cause error
}

// unsuppliedKind is what an unsuppliedReason says is wrong. Each kind has
// words that name no path, so the reader of the refusal knows what to do.
type unsuppliedKind int

const (
	// unsuppliedDshCredentialsUnreadable: DSH's `.credentials.yaml` exists
	// but cannot be read or inspected.
	unsuppliedDshCredentialsUnreadable unsuppliedKind = iota
	// unsuppliedDshCredentialsExposed: other users can read DSH's
	// `.credentials.yaml`, so DSH refuses it.
	unsuppliedDshCredentialsExposed
	// unsuppliedDshCredentialsInvalid: DSH's `.credentials.yaml` reads but is
	// not a store DSH loads.
	unsuppliedDshCredentialsInvalid
	// unsuppliedDshDotenvUnreadable: DSH's `.env` exists but cannot be read.
	unsuppliedDshDotenvUnreadable
	// unsuppliedDshSignedInWithoutKey: DSH is signed in to a DeepSeek
	// account, which dsh-acp cannot use, and holds no API key.
	unsuppliedDshSignedInWithoutKey
)

// ValueOrigin is where the value a harness reads for a name comes from.
type ValueOrigin int

const (
	// ValueOriginNone is no value.
	ValueOriginNone ValueOrigin = iota
	// ValueOriginTarget is the environment the session's target gives the
	// harness.
	ValueOriginTarget
	// ValueOriginProcess is the environment Mjolnir started with.
	ValueOriginProcess
	// ValueOriginEntry is an entry of the table itself.
	ValueOriginEntry
	// ValueOriginDshStore is the key saved in DSH itself, its home's
	// `.credentials.yaml`.
	ValueOriginDshStore
	// ValueOriginDshDotenv is the DSH home's `.env`.
	ValueOriginDshDotenv
	// ValueOriginSignIn is the key `mj login` stored for the profile.
	ValueOriginSignIn
	// ValueOriginSecret is a secret in Mjolnir's secrets file.
	ValueOriginSecret
)

// ValueSource is where a value comes from and, for an entry that refers to
// another value, the name it refers to.
type ValueSource struct {
	Origin ValueOrigin
	// Name is the variable a `from_env` entry reads or the secret a
	// `from_secret` entry names, and empty otherwise.
	Name string
}

// entrySource is where the value of entry comes from: the variable or secret
// it refers to, or for a literal, literal.
func entrySource(entry EnvironmentValue, literal ValueOrigin) ValueSource {
	switch entry := entry.(type) {
	case EnvironmentValueFromEnv:
		return ValueSource{Origin: ValueOriginProcess, Name: entry.Value}
	case EnvironmentValueFromSecret:
		return ValueSource{Origin: ValueOriginSecret, Name: entry.Value}
	case EnvironmentValueLiteral:
	}
	return ValueSource{Origin: literal}
}

// suppliedValue is a value Mjolnir supplied for a name and where it found it.
type suppliedValue struct {
	value  string
	origin ValueOrigin
}

func NewEnvironment() Environment { return Environment{} }

// EnvironmentFromSources resolves every entry with the active SecretResolver,
// recording the ones that do not resolve rather than failing the read.
func EnvironmentFromSources(sources map[string]EnvironmentValue) Environment {
	resolved := map[string]string{}
	unresolved := map[string]error{}
	for _, key := range sortedKeys(sources) {
		value, err := resolveActive(key, sources[key])
		if err != nil {
			unresolved[key] = err
			continue
		}
		resolved[key] = value
	}
	return Environment{sources: sources, resolved: resolved, unresolved: unresolved}.normalized()
}

// EnvironmentFromMap is From<BTreeMap<String, String>>: every value a
// literal entry.
func EnvironmentFromMap(resolved map[string]string) Environment {
	sources := make(map[string]EnvironmentValue, len(resolved))
	values := make(map[string]string, len(resolved))
	for key, value := range resolved {
		sources[key] = EnvironmentValueLiteral{Value: value}
		values[key] = value
	}
	return Environment{sources: sources, resolved: values}.normalized()
}

// inherit supplies key from the loading process's environment, as
// `{ from_env = "key" }` would, when the table does not name it. The value is
// not an entry, so a save never writes it. An unset variable adds nothing: the
// caller that needs the key reports it.
func (e *Environment) inherit(key string) {
	if _, named := e.sources[key]; named || !resolvesValues() {
		return
	}
	if value, ok := environmentFromProcess(key); ok {
		setIn(&e.inherited, key, value)
	}
}

func setIn[V any](values *map[string]V, key string, value V) {
	if *values == nil {
		*values = map[string]V{}
	}
	(*values)[key] = value
}

// ProcessEnvironmentSets reports whether Mjolnir's environment gives name a
// non-blank value. A profile whose key is already there needs no key page.
func ProcessEnvironmentSets(name string) bool {
	value, ok := environmentFromProcess(name)
	return ok && strings.TrimSpace(value) != ""
}

// environmentFromProcess is the value of key in the loading process's
// environment, as `{ from_env = "key" }` would read it, whether or not the
// table names it.
func environmentFromProcess(key string) (string, bool) {
	value, err := resolveActive(key, EnvironmentValueFromEnv{Value: key})
	return value, err == nil
}

// supply gives key a value, found at origin, that outranks the table's own
// entry for it. The value is not an entry, so a save never writes it, and it
// settles an entry whose reference did not resolve.
func (e *Environment) supply(key, value string, origin ValueOrigin) {
	setIn(&e.supplied, key, suppliedValue{value: value, origin: origin})
}

// refuse makes key unusable for reason, whatever the table says.
func (e *Environment) refuse(key string, reason error) { setIn(&e.refused, key, reason) }

// unsuppliedCause is the causes of reasons, of which there is at least one, as
// one error.
func unsuppliedCause(reasons []unsuppliedReason) error {
	causes := make([]error, len(reasons))
	for i, reason := range reasons {
		causes[i] = reason.cause
	}
	return joinedReasons(causes)
}

// explainUnsupplied records why Mjolnir found no value of its own for key, for
// a host where no entry supplies it either. reasons must not be empty.
func (e *Environment) explainUnsupplied(key string, reasons []unsuppliedReason) {
	setIn(&e.unsupplied, key, slices.Clone(reasons))
}

// EnsureResolved fails, naming what each one needs, when a process on target
// would miss a value the table should give it: an entry's reference did not
// resolve, or a key was refused or found nowhere. The owner of this table must
// not be used there until it does.
func (e Environment) EnsureResolved(target SshHostOs) error {
	return e.ensureResolved(target, e.Resolved(target))
}

// ensureResolved is EnsureResolved where effective is what the process on
// target reads: this table's values and, over them, any other layer's. A value
// that layer holds settles a name Mjolnir found no value of its own for.
func (e Environment) ensureResolved(target SshHostOs, effective map[string]string) error {
	missing := e.missingValues(target, effective)
	if len(missing) == 0 {
		return nil
	}
	return missingValueReasons(missing)
}

// missingValue is a key ensureResolved finds no value for, why, and the facts
// that say what the person can do about it.
type missingValue struct {
	// Only a harness-defined variable may be named in a notice.
	variable string
	// reason names hosts, files and secrets stores, so it is only a cause.
	reason error
	// origin identifies a failed sign-in key or unresolved reference.
	origin ValueOrigin
	// A from_env reference is identified by its position, never by either name.
	fromEnvPosition, fromEnvTotal int
	// unsupplied is what is wrong with each place Mjolnir looked for a value
	// of its own.
	unsupplied []unsuppliedKind
}

// missingValues is the keys ensureResolved finds no value for, in key order.
// A key can be missing for more than one reason, such as an entry that did
// not resolve and a harness store that holds no key: it keeps every reason
// and every fact.
func (e Environment) missingValues(target SshHostOs, effective map[string]string) []missingValue {
	missing := map[string]*missingValue{}
	note := func(key string, reason error) *missingValue {
		value, ok := missing[key]
		if !ok {
			value = &missingValue{reason: reason}
			missing[key] = value
		} else {
			value.reason = joinedReasons([]error{value.reason, reason})
		}
		return value
	}
	var fromEnvTotal int
	if len(e.unresolved) != 0 {
		// Number the whole table's from_env entries before filtering out
		// resolved and supplied values, so positions match the configuration.
		for _, key := range sortedKeys(e.sources) {
			origin := entrySource(e.sources[key], ValueOriginNone).Origin
			if origin == ValueOriginProcess {
				fromEnvTotal++
			}
			reason, unresolved := e.unresolved[key]
			if !unresolved {
				continue
			}
			if _, _, settled := LookupEnvironmentKeyForTarget(e.supplied, key, target); !settled {
				v := note(key, reason)
				v.origin = origin
				if origin == ValueOriginProcess {
					v.fromEnvPosition = fromEnvTotal
				}
			}
		}
	}
	for key, reasons := range e.unsupplied {
		if value, _ := LookupEnvironmentForTarget(effective, key, target); strings.TrimSpace(value) == "" {
			kinds := make([]unsuppliedKind, len(reasons))
			for i, reason := range reasons {
				kinds[i] = reason.kind
			}
			v := note(key, unsuppliedCause(reasons))
			v.variable, v.unsupplied = key, kinds
		}
	}
	for key, reason := range e.refused {
		v := note(key, reason)
		// An unusable sign-in key takes precedence over the table.
		v.variable, v.origin = key, ValueOriginSignIn
	}
	values := make([]missingValue, 0, len(missing))
	for _, key := range sortedKeys(missing) {
		value := *missing[key]
		if value.origin == ValueOriginProcess {
			value.fromEnvTotal = fromEnvTotal
		}
		values = append(values, value)
	}
	return values
}

// missingValueReasons is the reasons of missing, of which there is at least
// one, as one error.
func missingValueReasons(missing []missingValue) error {
	reasons := make([]error, len(missing))
	for i, value := range missing {
		reasons[i] = value.reason
	}
	return joinedReasons(reasons)
}

// Keep the formats of notices already stored in conversation history.
var (
	_ = l10n.Msg("%s needs the environment variable its entry names, which has no value where Mjolnir starts; check the name in the entry, set that variable and run `%s`", "", "")
	_ = l10n.Msg("%s needs the secret its entry names, which secrets.toml does not supply; run `%s` to see why", "", "")
	_ = l10n.Msg("no value is available for %s; run `%s` to see why", "", "")
)

// missingValuesRefusal gives each remedy once. The profile or target and
// reference field locate the problem. Both sides of a table entry can hold
// arbitrary text, so only the cause names them.
func missingValuesRefusal(missing []missingValue) Refusal {
	var clauses []any
	var fromSecret bool
	var positions []int
	var total int
	for _, value := range missing {
		switch value.origin {
		case ValueOriginSignIn:
			clauses = append(clauses, l10n.Msg("the stored value for %s cannot be used; run `%s` to see why", value.variable, MjCommand("doctor")))
		case ValueOriginProcess:
			positions = append(positions, value.fromEnvPosition)
			total = value.fromEnvTotal
		case ValueOriginSecret:
			if !fromSecret {
				clauses = append(clauses, l10n.Msg("a `from_secret` reference in `environment` names a secret that secrets.toml does not supply. Run `%s` to see why", MjCommand("doctor")))
				fromSecret = true
			}
		default:
			for _, kind := range value.unsupplied {
				clauses = append(clauses, kind.words(value.variable))
			}
		}
	}
	if len(positions) != 0 {
		clauses = append(clauses, missingFromEnvWords(positions, total))
	}
	return RefusalPreconditionf("%s", listWords("%s; %s", clauses)).withCause(missingValueReasons(missing))
}

// Doctor sees its own environment, so the notice must locate the entries
// that failed in the daemon's environment.
func missingFromEnvWords(positions []int, total int) l10n.Message {
	restart := MjCommand("daemon restart")
	if total == 1 {
		return l10n.Msg("a `from_env` reference in `environment` names a variable with no value where Mjolnir starts. Check the name, set the variable and run `%s`", restart)
	}
	if len(positions) == 1 {
		return l10n.Msg("among the `from_env` entries in `environment` sorted by key, entry %d of %d names a variable with no value where Mjolnir starts. Check the name, set the variable and run `%s`", positions[0], total, restart)
	}
	numbers := make([]string, len(positions))
	for i, position := range positions {
		numbers[i] = strconv.Itoa(position)
	}
	return l10n.Msg("among the `from_env` entries in `environment` sorted by key, entries %s of %d name variables with no value where Mjolnir starts. Check the names, set the variables and run `%s`", strings.Join(numbers, ", "), total, restart)
}

func (kind unsuppliedKind) words(variable string) l10n.Message {
	doctor := MjCommand("doctor")
	switch kind {
	case unsuppliedDshCredentialsUnreadable:
		return l10n.Msg("DSH's %[2]s in the profile's home cannot be read, so it gives no %[1]s; run `%[3]s` to see why", variable, dshCredentialsFile, doctor)
	case unsuppliedDshCredentialsExposed:
		return l10n.Msg("DSH refuses its credentials file %[2]s in the profile's home, which other users can read, so it gives no %[1]s; run `chmod 600 %[2]s` in that home", variable, dshCredentialsFile)
	case unsuppliedDshCredentialsInvalid:
		// The parser's position and problem are in the cause.
		return l10n.Msg("DSH's credentials file %[2]s in the profile's home is not one DSH can load, so it gives no %[1]s; run `%[3]s` to see what to change", variable, dshCredentialsFile, doctor)
	case unsuppliedDshDotenvUnreadable:
		return l10n.Msg("DSH's %[2]s in the profile's home cannot be read, so it gives no %[1]s; run `%[3]s` to see why", variable, dshDotenvFile, doctor)
	case unsuppliedDshSignedInWithoutKey:
		return l10n.Msg("DSH in the profile's home is signed in to a DeepSeek account but holds no API key for %[1]s, and dsh-acp authenticates only with an API key; save one in DSH's Models settings, or export %[1]s and run `%[2]s`", variable, MjCommand("daemon restart"))
	}
	panic(fmt.Sprintf("unknown unsupplied reason %d", kind))
}

// joinedReasons is reasons, of which there is at least one, as one error
// worded as their list.
func joinedReasons(reasons []error) error {
	joined := reasons[0]
	for _, reason := range reasons[1:] {
		joined = l10n.NewError("%s; %s", joined, reason)
	}
	return joined
}

func (e Environment) IsEmpty() bool { return len(e.sources) == 0 }

// Sources is the entries as the configuration spells them.
func (e Environment) Sources() map[string]EnvironmentValue { return e.sources }

// IsSecretSourced reports whether key's value came from somewhere other than
// the file itself: a from_env or from_secret reference, or a value Mjolnir
// found elsewhere. Such a value must not appear on a command line.
func (e Environment) IsSecretSourced(key string) bool {
	if value, ok := e.sources[key]; ok {
		return value.IsReference()
	}
	_, inherited := e.inherited[key]
	_, supplied := e.supplied[key]
	return inherited || supplied
}

// InheritedNames is the names of the values Mjolnir found elsewhere (inherit,
// supply), which no entry spells, in name order.
func (e Environment) InheritedNames() iter.Seq[string] {
	return func(yield func(string) bool) {
		names := map[string]struct{}{}
		for key := range e.inherited {
			names[key] = struct{}{}
		}
		for key := range e.supplied {
			names[key] = struct{}{}
		}
		for _, key := range sortedKeys(names) {
			if _, spelled := e.sources[key]; spelled {
				continue
			}
			if !yield(key) {
				return
			}
		}
	}
}

// valueLayer is one source of the values a table gives a process.
type valueLayer struct {
	origin ValueOrigin
	values map[string]string
}

// layers is the sources of the values a process on target gets from this
// table, lowest rank first: an entry outranks an inherited value and a
// supplied one outranks both. It is the only owner of that order; Resolved
// and source both read it.
func (e Environment) layers(target SshHostOs) []valueLayer {
	inherited := make(map[string]string, len(e.inherited))
	for key, value := range e.inherited {
		// An entry without a value hides the inherited one too.
		if _, _, named := LookupEnvironmentKeyForTarget(e.sources, key, target); !named {
			inherited[key] = value
		}
	}
	layers := []valueLayer{{ValueOriginProcess, inherited}, {ValueOriginEntry, e.resolved}}
	for _, key := range sortedKeys(e.supplied) {
		supplied := e.supplied[key]
		layers = append(layers, valueLayer{supplied.origin, map[string]string{key: supplied.value}})
	}
	return layers
}

// Resolved is the values a process on target gets from this table. The
// caller must not change the map.
func (e Environment) Resolved(target SshHostOs) map[string]string {
	if len(e.inherited) == 0 && len(e.supplied) == 0 && len(e.refused) == 0 {
		return e.resolved
	}
	layers := e.layers(target)
	values := make([]map[string]string, len(layers))
	for i, layer := range layers {
		values[i] = layer.values
	}
	resolved := LayerEnvironmentForTarget(nil, target, values...)
	for key := range e.refused {
		RemoveEnvironmentForTarget(resolved, key, target)
	}
	return resolved
}

// source is where the value a process on target reads as key comes from, or
// ValueOriginNone when this table gives it none.
func (e Environment) source(key string, target SshHostOs) ValueSource {
	if _, _, refused := LookupEnvironmentKeyForTarget(e.refused, key, target); refused {
		return ValueSource{}
	}
	layers := e.layers(target)
	for i := len(layers) - 1; i >= 0; i-- {
		name, _, found := LookupEnvironmentKeyForTarget(layers[i].values, key, target)
		if !found {
			continue
		}
		if layers[i].origin == ValueOriginEntry {
			return entrySource(e.sources[name], ValueOriginEntry)
		}
		return ValueSource{Origin: layers[i].origin}
	}
	return ValueSource{}
}

// Get is the value a process on target reads as key.
func (e Environment) Get(key string, target SshHostOs) (string, bool) {
	return LookupEnvironmentForTarget(e.Resolved(target), key, target)
}

// Insert sets a literal entry, returning the value it replaced.
func (e *Environment) Insert(key, value string) (string, bool) {
	previous, had := e.Remove(key)
	setIn[EnvironmentValue](&e.sources, key, EnvironmentValueLiteral{Value: value})
	setIn(&e.resolved, key, value)
	return previous, had
}

// Remove drops everything the table holds under this spelling of key.
func (e *Environment) Remove(key string) (string, bool) {
	previous, had := e.Get(key, SshHostOsPosix)
	delete(e.sources, key)
	delete(e.resolved, key)
	delete(e.unresolved, key)
	delete(e.inherited, key)
	delete(e.supplied, key)
	delete(e.refused, key)
	delete(e.unsupplied, key)
	return previous, had
}

// normalized gives every empty table one representation, nil, so tables Rust
// compares equal also compare equal with reflect.DeepEqual.
func (e Environment) normalized() Environment {
	return Environment{
		sources:    nilIfEmpty(e.sources),
		resolved:   nilIfEmpty(e.resolved),
		unresolved: nilIfEmpty(e.unresolved),
		inherited:  nilIfEmpty(e.inherited),
		supplied:   nilIfEmpty(e.supplied),
		refused:    nilIfEmpty(e.refused),
		unsupplied: nilIfEmpty(e.unsupplied),
	}
}

func nilIfEmpty[V any](values map[string]V) map[string]V {
	if len(values) == 0 {
		return nil
	}
	return values
}

// Equal is Environment's PartialEq: the entries, the values and what each
// unresolved entry needs.
func (e Environment) Equal(other Environment) bool {
	return reflect.DeepEqual(e.normalized(), other.normalized())
}

// Clone is the derived Clone: a copy that shares no table with e, so
// either can be edited, or read on another goroutine, without the other.
func (e Environment) Clone() Environment {
	return Environment{
		sources:    maps.Clone(e.sources),
		resolved:   maps.Clone(e.resolved),
		unresolved: maps.Clone(e.unresolved),
		inherited:  maps.Clone(e.inherited),
		supplied:   maps.Clone(e.supplied),
		refused:    maps.Clone(e.refused),
		unsupplied: maps.Clone(e.unsupplied),
	}
}

func (e *Environment) Clear() { *e = Environment{} }

// MarshalJSON writes the entries as written.
func (e Environment) MarshalJSON() ([]byte, error) {
	if e.sources == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(e.sources)
}

// UnmarshalJSON reads the entries and resolves them with the active
// SecretResolver, unless a sources-only read is in progress.
func (e *Environment) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid type: %s, expected a map", serdeUnexpected(data))
	}
	sources := make(map[string]EnvironmentValue, len(raw))
	for key, encoded := range raw {
		value, err := UnmarshalEnvironmentValueJSON(encoded)
		if err != nil {
			return err
		}
		sources[key] = value
	}
	if !resolvesValues() {
		*e = Environment{sources: sources}.normalized()
		return nil
	}
	*e = EnvironmentFromSources(sources)
	return nil
}

// SecretStore is where secret values are read from.
//
//sumtype:decl
type SecretStore interface {
	isSecretStore()
}

type SecretStoreFile struct{ Value string }

type secretStoreBytes struct {
	path    string
	data    []byte
	readErr error
}

func (secretStoreBytes) isSecretStore() {}

// SecretResolverFromSecretsBytes uses one captured read, reporting errors
// only when a configuration actually references a secret.
func SecretResolverFromSecretsBytes(path string, contents []byte, readErr error) SecretResolver {
	return SecretResolver{secrets: secretStoreBytes{path: path, data: contents, readErr: readErr}}
}

type SecretStoreValues struct{ Value map[string]string }

func (SecretStoreFile) isSecretStore()   {}
func (SecretStoreValues) isSecretStore() {}

// SecretResolver resolves environment references for one configuration read.
type SecretResolver struct {
	// process is nil to read the real process environment.
	process map[string]string
	secrets SecretStore
}

// SecretResolverBeside reads secrets from the file beside configPath and the
// environment from the process.
func SecretResolverBeside(configPath string) SecretResolver {
	return SecretResolver{secrets: SecretStoreFile{Value: SecretsPathBeside(configPath)}}
}

// SecretResolverForInstance reads secrets from this instance's file and the
// environment from the process.
func SecretResolverForInstance() SecretResolver {
	return SecretResolver{secrets: SecretStoreFile{Value: SecretsPath()}}
}

// SecretResolverFixed uses fixed values for both sources.
func SecretResolverFixed(process, secrets map[string]string) SecretResolver {
	if process == nil {
		process = map[string]string{}
	}
	return SecretResolver{process: process, secrets: SecretStoreValues{Value: secrets}}
}

func (r SecretResolver) resolve(key string, value EnvironmentValue) (string, error) {
	switch value := value.(type) {
	case EnvironmentValueLiteral:
		return value.Value, nil
	case EnvironmentValueFromEnv:
		name := value.Value
		var found string
		var ok bool
		if r.process != nil {
			found, ok = r.process[name]
		} else {
			found, ok = os.LookupEnv(name)
		}
		if ok && strings.TrimSpace(found) != "" {
			return found, nil
		}
		return "", l10n.NewError("%s = { from_env = %s } needs %s set, and not empty, in the environment of the process reading the configuration",
			key, debugString(name), name)
	case EnvironmentValueFromSecret:
		name := value.Value
		switch store := r.secrets.(type) {
		case SecretStoreValues:
			if found, ok := store.Value[name]; ok {
				return found, nil
			}
			return "", l10n.NewError("%s = { from_secret = %s } names a secret that is not defined", key, debugString(name))
		case SecretStoreFile:
			secrets, err := LoadSecrets(store.Value)
			return resolveFileSecret(key, name, store.Value, secrets, err)
		case secretStoreBytes:
			secrets, err := store.load()
			return resolveFileSecret(key, name, store.path, secrets, err)
		}
		panic(fmt.Sprintf("unknown secret store %T", r.secrets))
	}
	panic(fmt.Sprintf("unknown environment value %T", value))
}

func resolveFileSecret(key, name, path string, secrets map[string]string, err error) (string, error) {
	if err != nil {
		return "", l10n.NewError("%s = { from_secret = %s } needs %s: %s", key, debugString(name), path, err)
	}
	if found, ok := secrets[name]; ok && strings.TrimSpace(found) != "" {
		return found, nil
	}
	return "", l10n.NewError("%s = { from_secret = %s } needs `%s = \"...\"` in %s", key, debugString(name), name, path)
}

// secretScope is one goroutine's read scope: Rust's thread_local! ACTIVE and
// SOURCES_ONLY.
type secretScope struct {
	// resolver is the resolver of the scoped read in progress, if any.
	resolver *SecretResolver
	// sourcesOnly is set while a projection is read with
	// WithEnvironmentSourcesOnly.
	sourcesOnly bool
}

// secretScopes holds the open scope of each goroutine reading inside one,
// keyed by goroutine id. A goroutine with no entry has the zero scope.
var (
	secretScopes       sync.Map
	activeSecretScopes atomic.Int32
)

// currentGoroutineID is the runtime's id for the calling goroutine, read from
// the first line of its stack trace ("goroutine 123 [running]:").
func currentGoroutineID() uint64 {
	var buffer [64]byte
	line := buffer[:runtime.Stack(buffer[:], false)]
	line = bytes.TrimPrefix(line, []byte("goroutine "))
	if end := bytes.IndexByte(line, ' '); end >= 0 {
		line = line[:end]
	}
	id, err := strconv.ParseUint(string(line), 10, 64)
	if err != nil {
		panic("read the goroutine id from its stack trace: " + err.Error())
	}
	return id
}

func currentSecretScope() secretScope {
	if activeSecretScopes.Load() == 0 {
		return secretScope{}
	}
	if scope, ok := secretScopes.Load(currentGoroutineID()); ok {
		return scope.(secretScope)
	}
	return secretScope{}
}

// withSecretScope runs read with change applied to this goroutine's scope,
// restoring the previous scope when read returns or panics.
func withSecretScope[T any](change func(*secretScope), read func() T) T {
	id := currentGoroutineID()
	previous, had := secretScopes.Load(id)
	scope := secretScope{}
	if had {
		scope = previous.(secretScope)
	}
	change(&scope)
	if !had {
		activeSecretScopes.Add(1)
	}
	secretScopes.Store(id, scope)
	defer func() {
		if had {
			secretScopes.Store(id, previous)
		} else {
			secretScopes.Delete(id)
			activeSecretScopes.Add(-1)
		}
	}()
	return read()
}

// WithEnvironmentSourcesOnly deserializes a configuration projection without
// reading credentials or secret files. Its environments retain their
// configured sources, but have no resolved values: serialize them for
// background resolution before use.
func WithEnvironmentSourcesOnly[T any](read func() T) T {
	return withSecretScope(func(scope *secretScope) { scope.sourcesOnly = true }, read)
}

// resolvesValues is false while a projection is read with
// WithEnvironmentSourcesOnly, which must neither resolve values nor read files
// to find them.
func resolvesValues() bool { return !currentSecretScope().sourcesOnly }

// WithSecretResolver runs read with resolver answering every environment
// reference it meets. Without one, references resolve against this
// instance's secrets file and the process environment.
func WithSecretResolver[T any](resolver SecretResolver, read func() T) T {
	return withSecretScope(func(scope *secretScope) { scope.resolver = &resolver }, read)
}

func resolveActive(key string, value EnvironmentValue) (string, error) {
	if resolver := currentSecretScope().resolver; resolver != nil {
		return resolver.resolve(key, value)
	}
	return SecretResolverForInstance().resolve(key, value)
}

// LoadSecrets reads a secrets file: a flat table of string values.
func LoadSecrets(path string) (map[string]string, error) {
	contents, err := ReadSharedFile(path)
	return (secretStoreBytes{path: path, data: contents, readErr: err}).load()
}

func (s secretStoreBytes) load() (map[string]string, error) {
	if s.readErr != nil {
		return nil, l10n.NewError("read secrets file %s: %s", s.path, s.readErr)
	}
	return parseSecretsBytes(s.path, s.data)
}

func parseSecretsBytes(path string, contents []byte) (map[string]string, error) {
	table, err := decodeTOMLDocument(string(contents))
	if err != nil {
		// The parser displays the source line, which can contain a secret.
		// (Ported from the Rust source after this package's base.)
		var parseError toml.ParseError
		if errors.As(err, &parseError) {
			return nil, l10n.NewError("invalid TOML in secrets file %s at byte %d", path, parseError.Position.Start)
		}
		return nil, l10n.NewError("invalid TOML in secrets file %s", path)
	}
	secrets := make(map[string]string, len(table))
	for _, name := range sortedKeys(table) {
		value, ok := table[name].(string)
		if !ok {
			return nil, fmt.Errorf("%s: `%s` must be a string; the secrets file holds only `NAME = \"value\"` lines", path, name)
		}
		secrets[name] = value
	}
	return secrets, nil
}

// SaveSecrets sets values in the secrets file, keeping its other entries. The
// file is replaced atomically with owner-only permissions, so a value never
// reaches disk readable by other users.
func SaveSecrets(path string, values map[string]string) error {
	existing, err := LoadSecrets(path)
	if errors.Is(err, os.ErrNotExist) {
		existing, err = map[string]string{}, nil
	}
	if err != nil {
		return err
	}
	maps.Copy(existing, values)
	var body bytes.Buffer
	if err := toml.NewEncoder(&body).Encode(existing); err != nil {
		return fmt.Errorf("encode secrets file %s: %w", path, err)
	}
	return AtomicWriteSecret(path, body.Bytes())
}

// Check Unix permissions on the same handle used to read the store.
func secretsPermissionProblem(file *os.File) (string, bool, error) {
	info, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	return secretsModeProblem(file.Name(), info)
}

func secretsModeProblem(path string, info os.FileInfo) (string, bool, error) {
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s is not a regular file", path)
	}
	mode := info.Mode().Perm()
	if mode&0o077 != 0 {
		return fmt.Sprintf("%s is readable by other users (mode %03o)", path, uint32(mode)), true, nil
	}
	return "", false, nil
}

// LooksLikeCredential reports whether an environment variable's name suggests
// a credential, so a literal value under it belongs in the secrets file.
func LooksLikeCredential(name string) bool {
	upper := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}, name)
	for _, word := range []string{"API_KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL"} {
		if strings.Contains(upper, word) {
			return true
		}
	}
	return strings.HasSuffix(upper, "_KEY")
}

// sortedKeys is a map's keys in order, for the BTreeMap iteration order the
// Rust code relies on.
func sortedKeys[K ~string, V any](values map[K]V) []K {
	keys := make([]K, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
