// Port of mj-core/src/state/session_configuration.rs.

package core

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// SessionConfiguration: adapter settings and projected goal state have
// independent owners. Keep the existing flat JSON shape for stores, clients
// and checkpoints: the goal under "mj_goal_state" beside the flattened
// values (serde flatten).
const ModelIdentityProjectionKey = "mj_model_identity"
const ModeSelectorProjectionKey = "mj_mode_selector_id"

type SessionModelIdentity struct {
	OptionID string `json:"option_id,omitempty"`
	Value    string `json:"value"`
	Identity string `json:"identity"`
}

type SessionConfiguration struct {
	Goal          *GoalState
	ModelIdentity *SessionModelIdentity
	// ModeSelectorID distinguishes a catalogue selector from a legacy
	// report across projection cuts. Values holds the actual mode.
	ModeSelectorID string
	Values         map[string]any
}

func (c *SessionConfiguration) IsEmpty() bool {
	return len(c.Values) == 0 && c.Goal == nil && c.ModelIdentity == nil && c.ModeSelectorID == ""
}

// MarshalJSON writes the goal first, then the flattened values in key order.
func (c SessionConfiguration) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	write := func(key string, value any) error {
		encodedKey, err := json.Marshal(key)
		if err != nil {
			return err
		}
		encodedValue, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(encodedKey)
		out.WriteByte(':')
		out.Write(encodedValue)
		return nil
	}
	if c.Goal != nil {
		if err := write(ProjectionKey, c.Goal); err != nil {
			return nil, err
		}
	}
	if c.ModelIdentity != nil {
		if err := write(ModelIdentityProjectionKey, c.ModelIdentity); err != nil {
			return nil, err
		}
	}
	if c.ModeSelectorID != "" {
		if err := write(ModeSelectorProjectionKey, c.ModeSelectorID); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(c.Values))
	for key := range c.Values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := write(key, c.Values[key]); err != nil {
			return nil, err
		}
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func (c *SessionConfiguration) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	c.Goal = nil
	c.ModelIdentity = nil
	c.ModeSelectorID = ""
	c.Values = map[string]any{}
	for key, raw := range fields {
		if key == ProjectionKey {
			if string(bytes.TrimSpace(raw)) == "null" {
				continue
			}
			var goal GoalState
			if err := json.Unmarshal(raw, &goal); err != nil {
				return err
			}
			c.Goal = &goal
			continue
		}
		if key == ModelIdentityProjectionKey {
			if string(bytes.TrimSpace(raw)) != "null" {
				var identity SessionModelIdentity
				if err := json.Unmarshal(raw, &identity); err != nil {
					return err
				}
				c.ModelIdentity = &identity
			}
			continue
		}
		if key == ModeSelectorProjectionKey {
			if err := json.Unmarshal(raw, &c.ModeSelectorID); err != nil {
				return err
			}
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		c.Values[key] = value
	}
	return nil
}

func (c SessionConfiguration) ResolvedModelIdentity(rawModel string) *string {
	if c.ModelIdentity == nil || strings.TrimSpace(c.ModelIdentity.Value) != strings.TrimSpace(rawModel) {
		return nil
	}
	identity := strings.TrimSpace(c.ModelIdentity.Identity)
	if identity == "" {
		return nil
	}
	return &identity
}
