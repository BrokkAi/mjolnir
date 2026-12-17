// Port of mj-client/src/settings/hidden.rs.

// Literal environment values never leave the daemon for a browser.
//
// A profile, container runtime or MCP server may hold an API key as a literal
// environment value. The browser's copy of a draft carries a marker in its
// place; the browser may replace the value but never reads it. Saving puts
// the stored value back first. A reference (`from_env`, `from_secret`) names
// where a value comes from rather than holding it, so it is shown as is.

package client

import (
	"iter"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const markerKey = "mj_hidden_value"

// IsMarker is whether value stands in for a hidden literal.
func IsMarker(value any) bool {
	object, ok := value.(jsonvalue.Object)
	if !ok || len(object) != 1 {
		return false
	}
	marked, ok := object.Get(markerKey)
	return ok && marked == true
}

// environmentOwner is a configuration section whose named entries each
// hold an environment map.
type environmentOwner struct {
	// changed is the refusal of a hidden value another client changed: the
	// variable, then the entry's name.
	changed l10n.Text
	// collection is the entries' parent, from the configuration root.
	collection []string
	// field is the environment map's key inside one entry.
	field string
}

var environmentOwners = []environmentOwner{
	{
		changed:    "The hidden value of %s in profile %s was changed or removed in another client. Reopen Settings, then enter it again.",
		collection: []string{"profiles"}, field: "environment",
	},
	{
		changed:    "The hidden value of %s in runtime %s was changed or removed in another client. Reopen Settings, then enter it again.",
		collection: []string{"targets"}, field: "environment",
	},
	{
		changed:    "The hidden value of %s in MCP server %s was changed or removed in another client. Reopen Settings, then enter it again.",
		collection: []string{"mcp", "servers"}, field: "env",
	},
}

// hiddenEnvironment is one environment map of a configuration value, with
// what owns it: owner is its section, id the entry's name. entries shares
// its members with the value, so replacing a member's value changes the
// configuration.
type hiddenEnvironment struct {
	owner   *environmentOwner
	id      string
	entries jsonvalue.Object
}

// environmentEntry is the value key has in this environment's counterpart in
// value, or nil.
func (environment hiddenEnvironment) environmentEntry(value any, key string) any {
	value = settingsPath(value, environment.owner.collection...)
	return settingsPath(value, environment.id, environment.owner.field, key)
}

// environmentOwnerOf is the owner whose collection starts at the root key
// section, or nil.
func environmentOwnerOf(section string) *environmentOwner {
	for i := range environmentOwners {
		if environmentOwners[i].collection[0] == section {
			return &environmentOwners[i]
		}
	}
	return nil
}

// environments is the environment maps of a configuration value, with what
// owns each.
func environments(value *any) iter.Seq[hiddenEnvironment] {
	return func(yield func(hiddenEnvironment) bool) {
		root, ok := (*value).(jsonvalue.Object)
		if !ok {
			return
		}
		// In the root's order, as the Rust model walks it.
		for _, section := range root {
			owner := environmentOwnerOf(section.Key)
			if owner == nil {
				continue
			}
			entries, ok := settingsObject(settingsPath(section.Value, owner.collection[1:]...))
			if !ok {
				continue
			}
			for _, entry := range entries {
				environment, ok := settingsObject(settingsGet(entry.Value, owner.field))
				if !ok {
					continue
				}
				if !yield(hiddenEnvironment{owner: owner, id: entry.Key, entries: environment}) {
					return
				}
			}
		}
	}
}

// hiddenMarker is the value that stands in for a hidden literal.
func hiddenMarker() any { return jsonvalue.Object{{Key: markerKey, Value: true}} }

// Hide replaces literal credentials in a configuration or draft value with
// the marker.
func Hide(value *any) {
	for _, pointer := range jevKeyPointers {
		settingsPointerMut(value, pointer, func(key *any) {
			if _, ok := (*key).(string); ok {
				*key = hiddenMarker()
			}
		})
	}
	for environment := range environments(value) {
		for i := range environment.entries {
			if _, ok := environment.entries[i].Value.(string); ok {
				environment.entries[i].Value = hiddenMarker()
			}
		}
	}
}

// RehideRestored hides only literals that were markers in the browser's
// incoming draft. Values newly entered by the user must survive a
// server-side page action.
func RehideRestored(value *any, incoming any) {
	for _, pointer := range jevKeyPointers {
		if incomingKey, _ := settingsPointer(incoming, pointer); IsMarker(incomingKey) {
			settingsPointerMut(value, pointer, func(key *any) {
				if _, ok := (*key).(string); ok {
					*key = hiddenMarker()
				}
			})
		}
	}
	for environment := range environments(value) {
		for i := range environment.entries {
			key := environment.entries[i].Key
			if IsMarker(environment.environmentEntry(incoming, key)) {
				environment.entries[i].Value = hiddenMarker()
			}
		}
	}
}

// Restore puts back each hidden value from stored, the stored shape of the
// configuration as it is now, and returns the values put back, so a caller
// can keep them out of anything else it sends. A marker whose value the file
// no longer holds is refused: saving it would write a value nobody entered.
func Restore(value *any, stored any) ([]string, error) {
	return settingsHere().Restore(value, stored)
}

// Restore is Restore with its refusals in s's language.
func (s SettingsText) Restore(value *any, stored any) ([]string, error) {
	var restored []string
	for environment := range environments(value) {
		for i := range environment.entries {
			if !IsMarker(environment.entries[i].Value) {
				continue
			}
			key := environment.entries[i].Key
			literal, ok := settingsString(environment.environmentEntry(stored, key))
			if !ok {
				return nil, settingsError(s.loc.F(environment.owner.changed, key, buildIdentityDebug(environment.id)))
			}
			restored = append(restored, literal)
			environment.entries[i].Value = literal
		}
	}
	var failure error
	for _, pointer := range jevKeyPointers {
		settingsPointerMut(value, pointer, func(key *any) {
			if !IsMarker(*key) || failure != nil {
				return
			}
			storedKey, _ := settingsPointer(stored, pointer)
			literal, ok := settingsString(storedKey)
			if !ok {
				failure = settingsError(s.loc.T("The hidden key was changed or removed in another client. Reopen Settings, then enter it again."))
				return
			}
			restored = append(restored, literal)
			*key = literal
		})
	}
	if failure != nil {
		return nil, failure
	}
	if containsMarker(*value) {
		return nil, settingsError(s.loc.T("A hidden value is not where Settings left it. Reopen Settings."))
	}
	if restored == nil {
		restored = []string{}
	}
	return restored, nil
}

// Scrub is message with every one of secrets replaced, for a failure that
// might quote a value it was given.
func (s SettingsText) Scrub(message string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, s.loc.T("(hidden)"))
		}
	}
	return message
}

// HasHidden reports whether value holds a hidden value that Restore puts back.
func HasHidden(value any) bool { return containsMarker(value) }

func containsMarker(value any) bool {
	if IsMarker(value) {
		return true
	}
	switch value := value.(type) {
	case jsonvalue.Object:
		for _, member := range value {
			if containsMarker(member.Value) {
				return true
			}
		}
	case []any:
		for _, entry := range value {
			if containsMarker(entry) {
				return true
			}
		}
	}
	return false
}

// jevKeyPointers are the classifier's keys, hidden like environment values.
var jevKeyPointers = []string{"/jev/fastino_key", "/jev/api_key"}
