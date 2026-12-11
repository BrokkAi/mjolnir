// Port of mj-cli/src/dashboard/composer_drafts.rs.
//
// Process-local composer ownership and ordered, coalescing durability.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// composerDraftCache is this terminal's composer text for each session and
// the durability of each. The zero value is Rust's Default. It is part of
// the upgrade handoff, so its JSON is serde's for the Rust struct:
// {"drafts": {...}, "persistence": {...}}, with persistence optional when
// read (older handoffs carry only drafts).
type composerDraftCache struct {
	drafts      map[string]core.DetachedSessionDraft
	persistence map[string]*draftPersistence
}

type draftPersistence struct {
	desired uint64
	saved   uint64
	// pendingRetirements are the recovered source drafts each revision
	// retires when it saves, with the revision that first carried them.
	pendingRetirements []pendingRetirement
	// inFlight and failed are serde(skip): a resumed handoff starts with
	// nothing in flight and nothing failed.
	inFlight *uint64
	failed   bool
}

// pendingRetirement is Rust's `(u64, RetiredDetachedDraft)`: the revision
// that added the retirement and the source snapshot it retires.
type pendingRetirement struct {
	revision uint64
	source   core.RetiredDetachedDraft
}

// MarshalJSON writes serde's tuple form, `[revision, {"draft_id": ...}]`.
func (r pendingRetirement) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{r.revision, r.source})
}

func (s *draftPersistence) scheduleSave() {
	if s.desired == math.MaxUint64 {
		panic("terminal draft revision exhausted")
	}
	s.desired++
	s.failed = false
}

// composerDraftCacheJSON and draftPersistenceJSON are the serde shapes.
type composerDraftCacheJSON struct {
	Drafts      map[string]core.DetachedSessionDraft `json:"drafts"`
	Persistence map[string]draftPersistenceJSON      `json:"persistence"`
}

type draftPersistenceJSON struct {
	Desired            uint64              `json:"desired"`
	Saved              uint64              `json:"saved"`
	PendingRetirements []pendingRetirement `json:"pending_retirements,omitempty"`
}

func (c composerDraftCache) MarshalJSON() ([]byte, error) {
	wire := composerDraftCacheJSON{
		Drafts:      map[string]core.DetachedSessionDraft{},
		Persistence: map[string]draftPersistenceJSON{},
	}
	maps.Copy(wire.Drafts, c.drafts)
	for id, state := range c.persistence {
		wire.Persistence[id] = draftPersistenceJSON{
			Desired:            state.desired,
			Saved:              state.saved,
			PendingRetirements: state.pendingRetirements,
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON reads serde's struct: drafts is required, persistence
// defaults to empty, each persistence entry requires desired and saved, and
// pending_retirements defaults to empty. A handoff that carries a null where
// serde wants a value is refused, as serde refuses it.
func (c *composerDraftCache) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return errors.New("invalid type: null, expected struct ComposerDraftCache") //l10n:ignore the decoder's error for a draft file
	}
	var wire struct {
		Drafts      json.RawMessage `json:"drafts"`
		Persistence json.RawMessage `json:"persistence"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Drafts == nil {
		return errors.New("missing field `drafts`") //l10n:ignore the decoder's error for a draft file
	}
	rawDrafts, err := decodeComposerDraftMap(wire.Drafts)
	if err != nil {
		return err
	}
	drafts := make(map[string]core.DetachedSessionDraft, len(rawDrafts))
	for id, raw := range rawDrafts {
		draft, err := decodeDetachedSessionDraft(raw)
		if err != nil {
			return err
		}
		drafts[id] = draft
	}
	persistence := map[string]*draftPersistence{}
	if wire.Persistence != nil {
		rawPersistence, err := decodeComposerDraftMap(wire.Persistence)
		if err != nil {
			return err
		}
		for id, raw := range rawPersistence {
			if isJSONNull(raw) {
				return errors.New("invalid type: null, expected struct DraftPersistence") //l10n:ignore the decoder's error for a draft file
			}
			var entry struct {
				Desired            *uint64             `json:"desired"`
				Saved              *uint64             `json:"saved"`
				PendingRetirements []pendingRetirement `json:"pending_retirements"`
			}
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			if entry.Desired == nil {
				return errors.New("missing field `desired`") //l10n:ignore the decoder's error for a draft file
			}
			if entry.Saved == nil {
				return errors.New("missing field `saved`") //l10n:ignore the decoder's error for a draft file
			}
			persistence[id] = &draftPersistence{
				desired:            *entry.Desired,
				saved:              *entry.Saved,
				pendingRetirements: entry.PendingRetirements,
			}
		}
	}
	c.drafts = drafts
	c.persistence = persistence
	return nil
}

func isJSONNull(data []byte) bool { return string(bytes.TrimSpace(data)) == "null" }

// decodeComposerDraftMap reads a serde map, which is never null.
func decodeComposerDraftMap(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, errors.New("invalid type: null, expected a map") //l10n:ignore the decoder's error for a draft file
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// decodeDetachedSessionDraft reads serde's DetachedSessionDraft: text is
// required, inherited_input is an Option, retired_drafts defaults to empty.
func decodeDetachedSessionDraft(raw json.RawMessage) (core.DetachedSessionDraft, error) {
	if isJSONNull(raw) {
		return core.DetachedSessionDraft{}, errors.New("invalid type: null, expected struct DetachedSessionDraft") //l10n:ignore the decoder's error for a draft file
	}
	var wire struct {
		Text           *string           `json:"text"`
		InheritedInput *string           `json:"inherited_input"`
		RetiredDrafts  []json.RawMessage `json:"retired_drafts"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return core.DetachedSessionDraft{}, err
	}
	if wire.Text == nil {
		return core.DetachedSessionDraft{}, errors.New("missing field `text`") //l10n:ignore the decoder's error for a draft file
	}
	draft := core.DetachedSessionDraft{Text: *wire.Text, InheritedInput: wire.InheritedInput}
	for _, source := range wire.RetiredDrafts {
		retired, err := decodeRetiredDetachedDraft(source)
		if err != nil {
			return core.DetachedSessionDraft{}, err
		}
		draft.RetiredDrafts = append(draft.RetiredDrafts, retired)
	}
	return draft, nil
}

// decodeRetiredDetachedDraft reads serde's RetiredDetachedDraft: draft_id is
// required, revision is optional.
func decodeRetiredDetachedDraft(raw json.RawMessage) (core.RetiredDetachedDraft, error) {
	if isJSONNull(raw) {
		return core.RetiredDetachedDraft{}, errors.New("invalid type: null, expected struct RetiredDetachedDraft") //l10n:ignore the decoder's error for a draft file
	}
	var wire struct {
		DraftID  *string `json:"draft_id"`
		Revision *int64  `json:"revision"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return core.RetiredDetachedDraft{}, err
	}
	if wire.DraftID == nil {
		return core.RetiredDetachedDraft{}, errors.New("missing field `draft_id`") //l10n:ignore the decoder's error for a draft file
	}
	return core.RetiredDetachedDraft{DraftID: *wire.DraftID, Revision: wire.Revision}, nil
}

// UnmarshalJSON reads serde's tuple form, `[revision, {"draft_id": ...}]`.
func (r *pendingRetirement) UnmarshalJSON(data []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	if len(parts) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(parts)) //l10n:ignore the decoder's error for a draft file
	}
	var revision uint64
	if err := json.Unmarshal(parts[0], &revision); err != nil {
		return err
	}
	source, err := decodeRetiredDetachedDraft(parts[1])
	if err != nil {
		return err
	}
	r.revision = revision
	r.source = source
	return nil
}

func (c *composerDraftCache) remember(sessionID string) {
	draft := c.drafts[sessionID]
	if c.persistence == nil {
		c.persistence = map[string]*draftPersistence{}
	}
	if _, ok := c.persistence[sessionID]; ok {
		return
	}
	// Older upgrade handoffs contain only drafts. An adopted seed still
	// needs retirement even if its composer has already been cleared.
	var desired uint64
	if draft.Text != "" || (draft.InheritedInput != nil && *draft.InheritedInput != "") {
		desired = 1
	}
	c.persistence[sessionID] = &draftPersistence{desired: desired}
}

// open is the session's draft, seeding it from inheritedInput the first
// time. The returned copy shares only the immutable inherited string.
func (c *composerDraftCache) open(sessionID string, inheritedInput string) core.DetachedSessionDraft {
	if c.drafts == nil {
		c.drafts = map[string]core.DetachedSessionDraft{}
	}
	if _, ok := c.drafts[sessionID]; !ok {
		inherited := inheritedInput
		c.drafts[sessionID] = core.DetachedSessionDraft{Text: inheritedInput, InheritedInput: &inherited}
	}
	c.remember(sessionID)
	return c.drafts[sessionID]
}

func (c *composerDraftCache) capture(sessionID string, text string, inheritedInput string) core.DetachedSessionDraft {
	c.open(sessionID, inheritedInput)
	entry := c.drafts[sessionID]
	if entry.Text != text {
		entry.Text = text
		c.drafts[sessionID] = entry
		c.persistence[sessionID].scheduleSave()
	}
	return entry
}

// retireDraft schedules a save that retires the recovered source draft
// with it, and returns that save's revision.
func (c *composerDraftCache) retireDraft(sessionID string, source core.RetiredDetachedDraft) uint64 {
	state, ok := c.persistence[sessionID]
	if !ok {
		panic("capture the recovered draft first")
	}
	state.scheduleSave()
	state.pendingRetirements = append(state.pendingRetirements, pendingRetirement{revision: state.desired, source: source})
	return state.desired
}

// discard: removed sessions retain their empty local composer but have no
// writes to retry. Their records and physical persistence belong to
// lifecycle.
func (c *composerDraftCache) discard(sessionID string) {
	if c.drafts == nil {
		c.drafts = map[string]core.DetachedSessionDraft{}
	}
	c.drafts[sessionID] = core.DetachedSessionDraft{}
	// Keep the in-flight revision until its completion arrives, so quit
	// cannot lose a request whose tracker guard has just been released.
	if state, ok := c.persistence[sessionID]; ok {
		state.saved = state.desired
		state.pendingRetirements = nil
		state.failed = false
	}
}

func (c *composerDraftCache) get(sessionID string) (core.DetachedSessionDraft, bool) {
	draft, ok := c.drafts[sessionID]
	return draft, ok
}

// start begins a save of the session's latest revision, when one is unsaved,
// none is in flight, and the last attempt did not fail (unless retry).
func (c *composerDraftCache) start(sessionID string, retry bool) (uint64, core.DetachedSessionDraft, bool) {
	if _, ok := c.drafts[sessionID]; !ok {
		return 0, core.DetachedSessionDraft{}, false
	}
	c.remember(sessionID)
	state := c.persistence[sessionID]
	if state.inFlight != nil {
		return 0, core.DetachedSessionDraft{}, false
	}
	if state.desired <= state.saved || (state.failed && !retry) {
		return 0, core.DetachedSessionDraft{}, false
	}
	state.failed = false
	revision := state.desired
	state.inFlight = &revision
	draft := c.drafts[sessionID]
	draft.RetiredDrafts = nil
	for _, pending := range state.pendingRetirements {
		if pending.revision <= state.desired {
			draft.RetiredDrafts = append(draft.RetiredDrafts, pending.source)
		}
	}
	return revision, draft, true
}

func (c *composerDraftCache) complete(sessionID string, revision uint64, succeeded bool) {
	state, ok := c.persistence[sessionID]
	if !ok {
		return
	}
	if state.inFlight == nil || *state.inFlight != revision {
		return
	}
	state.inFlight = nil
	if succeeded {
		state.saved = max(state.saved, revision)
		state.pendingRetirements = slices.DeleteFunc(state.pendingRetirements, func(pending pendingRetirement) bool {
			return pending.revision <= revision
		})
		draft, ok := c.drafts[sessionID]
		if !ok {
			panic("composer draft persistence without a draft for " + sessionID)
		}
		draft.InheritedInput = nil
		c.drafts[sessionID] = draft
	}
	// A new edit is its own retry trigger; a failed unchanged revision
	// stays dirty until an explicit flush, without a polling retry loop.
	state.failed = !succeeded && state.desired == revision
}

func (c *composerDraftCache) sessionIDs() []string {
	return slices.Sorted(maps.Keys(c.drafts))
}

func (c *composerDraftCache) isSaving() bool {
	for _, state := range c.persistence {
		if state.inFlight != nil {
			return true
		}
	}
	return false
}
