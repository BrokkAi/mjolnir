// Port of mj-client/src/web.rs.

// Web-viewer data shared by Mjolnir's daemon and control surfaces.

package client

import (
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"net/netip"
	"slices"
	"strings"
)

// WebBrowserTranscript is the conversation shape the phone reads. The chat
// layer projects its entries into this; the browser API owns the wire form.
//
// Rust's BrowserTranscript. Renamed by the package's collision rule: the
// transcript module's browser_transcript function holds the name.
type WebBrowserTranscript struct {
	LatestSeq uint64 `json:"latest_seq"`
	// PresentationKey is an opaque Rich-presentation topology key. A browser
	// sends the key it last rendered with its next delta request; a mismatch
	// means an append-only feed may contain rows the current presentation has
	// removed.
	PresentationKey string `json:"presentation_key"`
	// WindowStartSeq is the cursor boundary below which a client must replace
	// its feed. Usually this is the oldest retained entry, but presentation
	// coalescing may advance it so an append-only client drops a marker hidden
	// by a newer entry.
	WindowStartSeq uint64 `json:"window_start_seq"`
	Reset          bool   `json:"reset"`
	// ResetThroughSeq records the LatestSeq at which the current projector
	// instance started caching this session so delta requests that omit
	// presentation_key reset instead of missing earlier in-place entry updates.
	ResetThroughSeq uint64 `json:"-"`
	// Entries are shared with the projector so publication retains one copy
	// of each row.
	Entries []*BrowserTranscriptEntry `json:"entries"`
}

func (v WebBrowserTranscript) MarshalJSON() ([]byte, error) {
	type plain WebBrowserTranscript
	return wiretypes.DaemonMarshalStruct(plain(v))
}

type BrowserTranscriptEntry struct {
	// CommandID is the submission identity for replacing a client-local
	// pending row.
	CommandID *string `json:"command_id,omitempty"`
	// StableID is the stable identity for rows with a durable message or
	// tool identity.
	StableID          *string `json:"stable_id,omitempty"`
	ToolDetailTrimmed bool    `json:"tool_detail_trimmed,omitempty"`
	ID                uint64  `json:"id"`
	UpdatedSeq        uint64  `json:"updated_seq"`
	Role              string  `json:"role"`
	Label             string  `json:"label"`
	RecordedAtMs      *int64  `json:"recorded_at_ms"`
	// ToolEndedAtMs is when a finished tool call ended. Nil for every other
	// entry.
	ToolEndedAtMs *int64 `json:"tool_ended_at_ms,omitempty"`
	// Generated marks a user-role prompt that Mjolnir submitted itself, such
	// as a retry, an automatic continuation or another session's message. The
	// server decides this once (ChatEntry's is_user_authored); the viewer
	// must not repeat the rules.
	Generated bool     `json:"generated,omitempty"`
	Lines     []string `json:"lines"`
	// Words is Lines in pieces, for a line the daemon recorded with its
	// message and for the answer to a Decision Card: the conversation is
	// projected once for every viewer, and the response to each request words
	// the line in that request's language (WordedIn). Never sent.
	Words *l10n.Message `json:"-"`
	// WholeLines says that Lines are never clipped, so wording them again does
	// not clip them either. Never sent.
	WholeLines bool `json:"-"`
	// LabelWords is Label in pieces, worded and withheld the same way. Zero
	// for a tool row, whose label is made from ToolStatus, and for the
	// product's name.
	LabelWords l10n.Message `json:"-"`
	// Disclosures are collapsed summaries and complete expanded bodies,
	// interpreted before line clipping by the same presentation rules the
	// terminal uses.
	Disclosures []TranscriptDisclosure `json:"disclosures,omitempty"`
	// Glyph is the glyph the terminal draws for this role, so both surfaces
	// read alike without the browser keeping a second copy of the mapping.
	// Taken from the same entry visual the terminal renders from.
	Glyph string `json:"glyph"`
	// Tone is the semantic colour name, not a colour. The stylesheet decides
	// what `agent` or `failed` looks like; this says which one applies.
	Tone string `json:"tone"`
	// ToolStatus is a tool call's state, for a tool entry. Nil for every
	// other role.
	ToolStatus *string `json:"tool_status,omitempty"`
	// ToolTitle is the full call title an inline tool row shows, for a tool
	// entry under the inline layout. Empty under the grouped layout.
	ToolTitle string `json:"tool_title,omitempty"`
	// ToolTitleWords supplies the inline title only for an invalid call.
	ToolTitleWords *l10n.Message `json:"-"`
	// LastLineWords words the last of Lines, which Mjolnir wrote (how a
	// terminal ended). Never sent.
	LastLineWords *l10n.Message `json:"-"`
	// ToolPreview is the clipped head and tail an inline tool row shows
	// before it is opened. Nil outside the inline layout or when the call has
	// no output to show.
	ToolPreview *BrowserToolPreview `json:"tool_preview,omitempty"`
	// Diffstats are the changed files a tool reported, as data rather than as
	// extra lines appended to Lines. The terminal formats these for a
	// terminal; a browser re-parsing that formatting is how the phone came to
	// render every diffstat as one unsplit path.
	Diffstats []BrowserDiffStat `json:"diffstats,omitempty"`
}

func (v BrowserTranscriptEntry) MarshalJSON() ([]byte, error) {
	type plain BrowserTranscriptEntry
	return wiretypes.DaemonMarshalStruct(plain(v))
}

// WordedIn is the entry as a reader of l's language sees it: its label is
// worded in l, and so is a line recorded with its words. Text a person or an
// agent wrote stays as it is, but a line too long for the browser is clipped
// here, with a marker in l (TruncateBrowserLine).
func (e BrowserTranscriptEntry) WordedIn(l l10n.Localizer) BrowserTranscriptEntry {
	if !e.LabelWords.IsZero() {
		e.Label = e.LabelWords.In(l)
	}
	if e.Role == "tool" && e.ToolStatus != nil {
		if state, ok := toolStatusLabel(l, *e.ToolStatus); ok {
			e.Label = l.Tc("transcript role", "Tool") + " · " + state
		}
	}
	if e.ToolTitleWords != nil {
		e.ToolTitle = e.ToolTitleWords.In(l)
	}
	if e.ToolPreview != nil {
		preview := e.ToolPreview.In(l)
		e.ToolPreview = &preview
	}
	if e.LastLineWords != nil && len(e.Lines) > 0 {
		e.Lines = slices.Clone(e.Lines)
		e.Lines[len(e.Lines)-1] = core.SanitizeTerminalText(e.LastLineWords.In(l))
	}
	if e.Words != nil && !e.Words.IsZero() {
		// Words can quote the harness or the person, as the text beside them does.
		text := core.SanitizeTerminalText(e.Words.In(l))
		if e.Role != "tool" {
			e.Lines = rustLines(text)
			if e.Role == "system" {
				e.Disclosures = TranscriptDisclosures(core.ChatRoleSystem, e.Lines, e.Words)
			}
		} else if len(e.Lines) > 0 {
			e.Lines = slices.Clone(e.Lines)
			e.Lines[0] = text
		}
	}
	if len(e.Disclosures) > 0 {
		disclosures := make([]TranscriptDisclosure, len(e.Disclosures))
		for i, disclosure := range e.Disclosures {
			disclosures[i] = disclosure.In(l)
		}
		e.Disclosures = disclosures
	}
	// The projection keeps a line too long for the browser only as far as
	// any reader is shown it; the reader's language decides where it ends.
	if !e.WholeLines && slices.ContainsFunc(e.Lines, func(line string) bool { return len(line) > BrowserLineBytes }) {
		e.Lines = slices.Clone(e.Lines)
		for i, line := range e.Lines {
			e.Lines[i] = TruncateBrowserLine(l, line)
		}
	}
	return e
}

// previewLineCount is how many lines a session preview shows.
const previewLineCount = 4

// PreviewLines is a session's preview as a reader of l's language sees it:
// the newest non-empty lines of its conversation's entries, in order, each
// entry worded and clipped as the conversation shows it to that reader
// (WordedIn), which leaves a message whole and clips a line before it is
// trimmed here. Only a line that starts its entry carries the entry's label.
func PreviewLines(entries []*BrowserTranscriptEntry, l l10n.Localizer) []string {
	lines := make([]string, 0, previewLineCount)
newest:
	for entryIndex := len(entries) - 1; entryIndex >= 0; entryIndex-- {
		entry := entries[entryIndex].WordedIn(l)
		for index := len(entry.Lines) - 1; index >= 0; index-- {
			line := strings.TrimSpace(entry.Lines[index])
			if line == "" {
				continue
			}
			if index == 0 {
				line = entry.Label + ": " + line
			}
			lines = append(lines, line)
			if len(lines) == previewLineCount {
				break newest
			}
		}
	}
	slices.Reverse(lines)
	return lines
}

// PreviewEntries is what a preview reads in any language: the newest
// previewLineCount entries that show a line, in order, or nil when none does.
// Whether an entry shows a line does not depend on the reader's language, but
// how many lines it shows can, so the entries are counted rather than the
// lines.
func PreviewEntries(entries []*BrowserTranscriptEntry) []*BrowserTranscriptEntry {
	var shown []*BrowserTranscriptEntry
	for index := len(entries) - 1; index >= 0 && len(shown) < previewLineCount; index-- {
		if len(PreviewLines(entries[index:index+1], l10n.For(l10n.English))) > 0 {
			shown = append(shown, entries[index])
		}
	}
	slices.Reverse(shown)
	return shown
}

// toolStatusLabel is the translated state named by a tool row's label, for
// the states the terminal names in the reader's language.
func toolStatusLabel(l l10n.Localizer, state string) (string, bool) {
	switch state {
	case ToolStatusName(core.ToolStatusCompleted):
		return l.Tc("tool status", "done"), true
	case ToolStatusName(core.ToolStatusFailed):
		return l.Tc("tool status", "failed"), true
	case ToolStatusName(core.ToolStatusPending):
		return l.Tc("tool status", "running"), true
	default:
		return "", false
	}
}

// Identity is the entry's stable id, or its ordinal when it has none.
func (e BrowserTranscriptEntry) Identity() string {
	if e.StableID != nil {
		return *e.StableID
	}
	return fmt.Sprintf("ordinal:%d", e.ID)
}

// BrowserDiffStat is one file a tool changed, and by how much.
type BrowserDiffStat struct {
	Path       string `json:"path"`
	Insertions uint32 `json:"insertions"`
	Deletions  uint32 `json:"deletions"`
}

// WebViewerAccess is how a client reaches the web viewer. Externally tagged
// with the Rust variant names. String is Rust's Debug, which redacts the
// viewer credentials.
//
//sumtype:decl
type WebViewerAccess interface {
	isWebViewerAccess()
	String() string
}

type WebViewerAccessStarting struct{}

type WebViewerAccessReady struct {
	ViewerURL      string  `json:"viewer_url"`
	ViewerCode     string  `json:"viewer_code"`
	QrLoginURL     *string `json:"qr_login_url"`
	FallbackReason *string `json:"fallback_reason"`
	// LocalAddress is the address a client on the daemon's host can use to
	// reach this listener. Published only after bind, with wildcard IPs
	// replaced by loopback.
	LocalAddress *netip.AddrPort `json:"local_address,omitempty" serde:"default"`
	// CertificateSha256 is the lowercase hex SHA-256 of the DER certificate
	// the viewer serves when that certificate is one the operator configured
	// (often self-signed). Local clients trust exactly this certificate
	// instead of a CA chain. Nil over plain HTTP and for publicly trusted
	// Tailscale certificates, which renew in place.
	CertificateSha256 *string `json:"certificate_sha256" serde:"default"`
}

type WebViewerAccessFailed struct {
	Address      netip.AddrPort `json:"address"`
	Message      string         `json:"message"`
	PortConflict bool           `json:"port_conflict"`
}

type WebViewerAccessUnavailable struct {
	Message string
}

func (WebViewerAccessStarting) isWebViewerAccess()    {}
func (WebViewerAccessReady) isWebViewerAccess()       {}
func (WebViewerAccessFailed) isWebViewerAccess()      {}
func (WebViewerAccessUnavailable) isWebViewerAccess() {}

func (WebViewerAccessStarting) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("Starting", nil)
}

func (v WebViewerAccessReady) MarshalJSON() ([]byte, error) {
	type plain WebViewerAccessReady
	return wiretypes.SessionExternalStruct("Ready", plain(v))
}

func (v WebViewerAccessFailed) MarshalJSON() ([]byte, error) {
	type plain WebViewerAccessFailed
	return wiretypes.SessionExternalStruct("Failed", plain(v))
}

func (v WebViewerAccessUnavailable) MarshalJSON() ([]byte, error) {
	body, err := wiretypes.DaemonMarshalJSON(v.Message)
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("Unavailable", body)
}

// UnmarshalWebViewerAccessJSON decodes serde's externally tagged form.
func UnmarshalWebViewerAccessJSON(data []byte) (WebViewerAccess, error) {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "Starting":
		return WebViewerAccessStarting{}, nil
	case "Ready":
		return wiretypes.SessionExternalVariant[WebViewerAccessReady, WebViewerAccess](body)
	case "Failed":
		return wiretypes.SessionExternalVariant[WebViewerAccessFailed, WebViewerAccess](body)
	case "Unavailable":
		var v WebViewerAccessUnavailable
		if err := wiretypes.DaemonDecodeValue(body, &v.Message); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"Starting", "Ready", "Failed", "Unavailable"})
}

func (WebViewerAccessStarting) String() string { return "Starting" }

func (v WebViewerAccessReady) String() string {
	reason := "None"
	if v.FallbackReason != nil {
		reason = fmt.Sprintf("Some(%q)", *v.FallbackReason)
	}
	return fmt.Sprintf("Ready { viewer_url: %q, credentials: \"[redacted]\", fallback_reason: %s }", v.ViewerURL, reason)
}

func (v WebViewerAccessFailed) String() string {
	return fmt.Sprintf("Failed { address: %s, message: %q, port_conflict: %t }", v.Address, v.Message, v.PortConflict)
}

func (v WebViewerAccessUnavailable) String() string {
	return fmt.Sprintf("Unavailable(%q)", v.Message)
}

// WebListenerProcess is the identity shown before an explicit stop request
// and checked again before signalling.
type WebListenerProcess struct {
	Pid                uint32  `json:"pid"`
	Name               string  `json:"name"`
	Executable         string  `json:"executable"`
	StartedAt          uint64  `json:"started_at"`
	StopDisabledReason *string `json:"stop_disabled_reason"`
}

func (v WebListenerProcess) MarshalJSON() ([]byte, error) {
	type plain WebListenerProcess
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WebListenerProcess) UnmarshalJSON(data []byte) error {
	type plain WebListenerProcess
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// WebViewerRecovery is how the person asked to recover the web viewer.
// Externally tagged with the Rust variant names.
//
//sumtype:decl
type WebViewerRecovery interface {
	isWebViewerRecovery()
}

type WebViewerRecoveryRetry struct{}

type WebViewerRecoveryAnotherPort struct{}

type WebViewerRecoveryStopAndRetry struct {
	Process WebListenerProcess
}

func (WebViewerRecoveryRetry) isWebViewerRecovery()        {}
func (WebViewerRecoveryAnotherPort) isWebViewerRecovery()  {}
func (WebViewerRecoveryStopAndRetry) isWebViewerRecovery() {}

func (WebViewerRecoveryRetry) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("Retry", nil)
}

func (WebViewerRecoveryAnotherPort) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("AnotherPort", nil)
}

func (v WebViewerRecoveryStopAndRetry) MarshalJSON() ([]byte, error) {
	body, err := wiretypes.DaemonMarshalJSON(v.Process)
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("StopAndRetry", body)
}

// UnmarshalWebViewerRecoveryJSON decodes serde's externally tagged form.
func UnmarshalWebViewerRecoveryJSON(data []byte) (WebViewerRecovery, error) {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "Retry":
		return WebViewerRecoveryRetry{}, nil
	case "AnotherPort":
		return WebViewerRecoveryAnotherPort{}, nil
	case "StopAndRetry":
		var v WebViewerRecoveryStopAndRetry
		if err := wiretypes.DaemonDecodeRequired(body, "StopAndRetry", &v.Process); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"Retry", "AnotherPort", "StopAndRetry"})
}
