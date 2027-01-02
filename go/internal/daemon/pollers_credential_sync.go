// Port of mj-daemon/src/pollers/credential_sync.rs.

package daemon

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// One immediate sync and notice per session per cooldown for an empty prompt
// response, so a harness that repeats it does not flood the UI. An
// authentication failure is never held back (#1547): repeating it is
// idempotent (a push happens only when the profile's token differs from the
// session's, a refusal is recorded once per token), and holding it let the
// decision run on a later snapshot that mistook a renewal for a refusal.
const ImmediateCredentialSyncCooldown time.Duration = 5 * 60 * time.Second

type pendingCredentialSync struct {
	signal    core.CredentialSyncSignal
	profileID string
}

// Deduplicates the actor's sticky failure marker while retaining a newer
// failure until its session cooldown expires.
//
// Rust derives: Debug, Default
type CredentialSyncSignalTracker struct {
	handledOrdinals map[string]uint64
	lastAttempts    map[string]time.Time
	pending         map[string]pendingCredentialSync
}

func (c *CredentialSyncSignalTracker) Observe(sessionID string, profileID string, signalArg core.CredentialSyncSignal) {
	if handled, found := c.handledOrdinals[sessionID]; found && handled >= signalArg.Ordinal {
		return
	}
	if c.pending == nil {
		c.pending = map[string]pendingCredentialSync{}
	}
	pending := pendingCredentialSync{signal: signalArg, profileID: profileID}
	// A vacant entry takes the signal, and so does one whose ordinal is not
	// newer than this one; a newer pending signal stays.
	if existing, found := c.pending[sessionID]; !found || existing.signal.Ordinal <= pending.signal.Ordinal {
		c.pending[sessionID] = pending
	}
}

func (c *CredentialSyncSignalTracker) drainDue(now time.Time) []struct {
	V0 string
	V1 core.CredentialSyncCause
} {
	due := []string{}
	for sessionID, pending := range c.pending {
		if pending.signal.Reason == core.CredentialSyncReasonAuthenticationFailure {
			due = append(due, sessionID)
			continue
		}
		// saturating_duration_since: an attempt that is not behind now has
		// waited no time.
		if previous, found := c.lastAttempts[sessionID]; !found || now.Sub(previous) >= ImmediateCredentialSyncCooldown {
			due = append(due, sessionID)
		}
	}
	// A BTreeMap walks its keys in order.
	sort.Strings(due)
	drained := make([]struct {
		V0 string
		V1 core.CredentialSyncCause
	}, 0, len(due))
	if len(due) > 0 {
		if c.handledOrdinals == nil {
			c.handledOrdinals = map[string]uint64{}
		}
		if c.lastAttempts == nil {
			c.lastAttempts = map[string]time.Time{}
		}
	}
	for _, sessionID := range due {
		pending := c.pending[sessionID]
		delete(c.pending, sessionID)
		c.handledOrdinals[sessionID] = pending.signal.Ordinal
		c.lastAttempts[sessionID] = now
		drained = append(drained, struct {
			V0 string
			V1 core.CredentialSyncCause
		}{pending.profileID, core.CredentialSyncCause{
			SessionID:        sessionID,
			Ordinal:          pending.signal.Ordinal,
			Reason:           pending.signal.Reason,
			LoginFingerprint: pending.signal.LoginFingerprint,
		}})
	}
	return drained
}

func ScheduleDueCredentialSyncs(tracker *CredentialSyncSignalTracker, credentialSync *core.CredentialSyncHandle, rejected *sessionruntime.DeliveryRegistry, now time.Time) {
	for _, due := range tracker.drainDue(now) {
		profileID, cause := due.V0, due.V1
		logins := rejected.Lock()
		if credentialSync.SyncProfileNow(profileID, &cause) {
			logins.Accept(profileID, &cause)
		}
		rejected.Unlock()
	}
}

// currentProfileLoginBy is the login a session on target copies from profile,
// as its store holds it now; nil when such a session uses no copied login. A
// file login is named by nameFile. A login that cannot be read is the error;
// one that is not there is nil with a nil error.
func currentProfileLoginBy(ctx context.Context, profile *core.HarnessProfile, target core.SshHostOs, nameFile func(core.HarnessKind, string) (core.LoginFingerprint, error)) (core.LoginFingerprint, error) {
	kind := profile.Kind
	if kind == core.HarnessKindClaude {
		// A plain read (also for the Keychain): only the sync pass reads under
		// the native lock and creates a refusal; this re-checks it and may lag.
		token, err := sessionruntime.CurrentClaudeAccessToken(ctx, profile, target)
		if err != nil || token == nil {
			return nil, err
		}
		return core.LoginFingerprintAccessToken{Value: *token}, nil
	}
	file, ok := kind.LoginStore(core.HarnessHostCurrent(), profile.Home).(core.HarnessLoginStoreFile)
	if !ok {
		return nil, nil
	}
	copied := *profile
	type reading struct {
		login core.LoginFingerprint
		err   error
	}
	read, err := core.SpawnBlockingIn(ctx, func() reading {
		// Codex's auth scheme comes from its config file.
		scheme := copied.AuthSchemeAt(nil, core.ProfileOnlySite(target))
		if !core.CopiedLoginCustody(kind, core.LoginSchemeOf(scheme)).HoldsPullableCopy() {
			return reading{}
		}
		login, err := nameFile(kind, file.Marker)
		return reading{login: login, err: err}
	}).Join(ctx)
	if err != nil {
		return nil, err
	}
	return read.login, read.err
}

// A failure key of the notices: the profile, the session (none for a
// whole-sync failure) and the step (none for a session's whole sync). It
// orders as Rust's `(String, Option<String>, Option<SyncStep>)` does.
type credentialFailureKey struct {
	profile    string
	hasSession bool
	session    string
	hasStep    bool
	step       core.SyncStep
}

func credentialFailureKeyOf(profile string, session *string, step *core.SyncStep) credentialFailureKey {
	key := credentialFailureKey{profile: profile}
	if session != nil {
		key.hasSession = true
		key.session = *session
	}
	if step != nil {
		key.hasStep = true
		key.step = *step
	}
	return key
}

func (k credentialFailureKey) compare(other credentialFailureKey) int {
	if byProfile := strings.Compare(k.profile, other.profile); byProfile != 0 {
		return byProfile
	}
	// None sorts before Some.
	if k.hasSession != other.hasSession {
		if !k.hasSession {
			return -1
		}
		return 1
	}
	if bySession := strings.Compare(k.session, other.session); bySession != 0 {
		return bySession
	}
	if k.hasStep != other.hasStep {
		if !k.hasStep {
			return -1
		}
		return 1
	}
	return int(k.step) - int(other.step)
}

func sortedCredentialFailureKeys[V any](entries map[credentialFailureKey]V) []credentialFailureKey {
	keys := make([]credentialFailureKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, credentialFailureKey.compare)
	return keys
}

// Turns finished credential syncs into UI notices.
//
// The periodic cycle revisits every profile, so a session that keeps failing
// the same way would post the same notice forever. The last failure message
// per key is remembered and only a changed one speaks up again. Keys are the
// profile for a whole-sync failure and the profile plus session for a
// per-session failure.
//
// Rust derives: Debug, Default
type CredentialSyncNotices struct {
	lastFailures map[credentialFailureKey]string
}

func LogCredentialSyncActions(result *core.CredentialSyncResult) {
	sessions := result.CredentialSessions()
	if sessions > 0 {
		slog.Info("refreshed harness credentials", "profile_id", result.ProfileID, "sessions", sessions)
	}
}

// One credential-sync notice and whether it only reports routine syncs.
type CredentialNotice struct {
	// Words is the notice for each client's language to word.
	Words   l10n.Message
	Routine bool
}

// Text is the notice in English, for the log.
func (n CredentialNotice) Text() string { return n.Words.English() }

// The notice with the one decision about how loudly to log it. A routine
// summary of syncs that went well is not a warning; a failure, an
// authentication problem, or anything the person has to act on is.
//
// Healthy no-op cycles stay out of the UI; only actions, new failures, and
// answers to an event-triggered reconciliation are worth a notice. A nil
// loginVerdict is Rust's `None`.
func (c *CredentialSyncNotices) LeveledNotice(result *core.CredentialSyncResult, state *core.StateState, loginVerdict core.LoginFailureVerdict) (CredentialNotice, bool) {
	warning := func(words l10n.Message) (CredentialNotice, bool) {
		return CredentialNotice{Words: words, Routine: false}, true
	}
	// Completed event-triggered syncs always speak. An authentication
	// failure is handled once per failed turn; only an empty response
	// waits out the per-session cooldown upstream.
	if trigger := result.Trigger; trigger != nil {
		sessionID := trigger.SessionID
		names := chat.NewSessionNames(state)
		session := names.Notice(sessionID)
		var syncFailure *string
		if result.Failure != nil {
			syncFailure = result.Failure
		} else {
			for _, failure := range result.Failures() {
				if failure.SessionID == sessionID {
					detail := failure.Detail
					syncFailure = &detail
					break
				}
			}
		}
		if trigger.Reason == core.CredentialSyncReasonAuthenticationFailure {
			profile := result.ProfileID
			// The person hears what nothing else will resolve: a refused
			// login, a reconciliation that failed, or a cause that stays
			// unknown. A stale login that was or will be replaced by the
			// renewed one needs nothing from them.
			_, isRefused := loginVerdict.(core.LoginFailureVerdictRefused)
			unrefused, isUnrefused := loginVerdict.(core.LoginFailureVerdictUnrefused)
			_, isRenewed := loginVerdict.(core.LoginFailureVerdictRenewed)
			switch {
			case isRefused:
				return warning(l10n.Msg("Auth failure on profile %s (session %s): the provider refused the login checked during reconciliation. Run `%s`.",
					profile, session, core.MjCommand("login --profile "+profile)))
			case syncFailure != nil:
				return warning(l10n.Msg("Auth failure on profile %s (session %s): credential reconciliation failed: %s.", profile, session, *syncFailure))
			case isRenewed && result.PushedTo(sessionID):
				slog.Info("the session held a stale login. The renewed login was pushed.",
					"profile_id", profile, "session_id", sessionID)
				return CredentialNotice{}, false
			case isRenewed:
				slog.Info("the session failed on a stale login. The profile's login has since been renewed.",
					"profile_id", profile, "session_id", sessionID)
				return CredentialNotice{}, false
			case isUnrefused:
				return warning(l10n.Msg("Auth failure on profile %s (session %s): a refusal of the profile's current login was not established: %s.",
					profile, session, unrefused.Reason))
			default:
				return CredentialNotice{}, false
			}
		}
		if syncFailure != nil {
			return warning(l10n.Msg("Session %s returned no response; credential reconciliation for profile %s failed: %s. The failure is recorded in the transcript.",
				session, result.ProfileID, *syncFailure))
		}
		answered := slices.ContainsFunc(result.Outcomes, func(outcome core.CredentialSyncOutcome) bool {
			return outcome.SessionID == sessionID
		})
		if !answered {
			return CredentialNotice{}, false
		}
		// Either kind of replaced credentials is worth a retry.
		replaced := slices.ContainsFunc(result.Outcomes, func(outcome core.CredentialSyncOutcome) bool {
			return outcome.SessionID == sessionID && outcome.Failure == nil &&
				slices.ContainsFunc(outcome.Actions, func(action core.CredentialSyncAction) bool {
					return action == core.CredentialSyncActionPushed || action == core.CredentialSyncActionAwsCredentialsPushed
				})
		})
		if replaced {
			return warning(l10n.Msg("Session %s returned no response; fresher credentials from profile %s were pushed. Retry the prompt.",
				session, result.ProfileID))
		}
		return warning(l10n.Msg("Session %s returned no response; profile %s had no newer credentials to push. The failure is recorded in the transcript.",
			session, result.ProfileID))
	}

	failures := map[credentialFailureKey]l10n.Message{}
	if result.Failure != nil {
		failures[credentialFailureKeyOf(result.ProfileID, nil, nil)] = l10n.Msg("Credential sync for profile %s failed: %s", result.ProfileID, *result.Failure)
	}
	// Every failure of a step is said: a second one under the same key is
	// added to the first, never put in its place.
	details := map[credentialFailureKey][]string{}
	for _, failure := range result.Failures() {
		sessionID := failure.SessionID
		key := credentialFailureKeyOf(result.ProfileID, &sessionID, failure.Step)
		details[key] = append(details[key], failure.Detail)
	}
	if len(details) > 0 {
		names := chat.NewSessionNames(state)
		for _, key := range sortedCredentialFailureKeys(details) {
			session := names.Notice(key.session)
			failures[key] = l10n.Msg("Credential sync for profile %s (session %s) failed: %s",
				result.ProfileID, session, strings.Join(details[key], "; "))
		}
	}
	// A key that stopped failing is forgotten silently, so the same failure
	// after a clean cycle is reported again. A result can end only the
	// failures of the steps it checked: the renewal task's result is about
	// one session's AWS credentials, and every other result
	// is about everything but those.
	for key := range c.lastFailures {
		if key.profile != result.ProfileID {
			continue
		}
		if _, failing := failures[key]; failing {
			continue
		}
		keep := false
		if result.Partial {
			keep = !(key.hasStep && key.step == core.SyncStepAws && key.hasSession &&
				slices.ContainsFunc(result.Outcomes, func(outcome core.CredentialSyncOutcome) bool {
					return outcome.SessionID == key.session
				}))
		} else {
			keep = key.hasStep && key.step == core.SyncStepAws
		}
		if !keep {
			delete(c.lastFailures, key)
		}
	}
	// Every key is recorded as reported, so every newly failed step is
	// said now, in one notice.
	newMessages := []l10n.Message{}
	if c.lastFailures == nil && len(failures) > 0 {
		c.lastFailures = map[credentialFailureKey]string{}
	}
	for _, key := range sortedCredentialFailureKeys(failures) {
		// The English sentence is the failure's identity: it holds the
		// profile, the session and every detail.
		message := failures[key].English()
		if previous, found := c.lastFailures[key]; !found || previous != message {
			newMessages = append(newMessages, failures[key])
		}
		c.lastFailures[key] = message
	}
	if len(newMessages) > 0 {
		return warning(joinNotices(newMessages))
	}

	parts := []l10n.Message{}
	if skills := result.SkillsSessions(); skills > 0 {
		parts = append(parts, l10n.CountMsg(skills, "Synced skills for profile %s to %d session.", "Synced skills for profile %s to %d sessions.", result.ProfileID, skills))
	}
	if githubPushed := result.GithubTokenPushedSessions(); githubPushed > 0 {
		parts = append(parts, l10n.CountMsg(githubPushed, "Synced the GitHub CLI token to %d session.", "Synced the GitHub CLI token to %d sessions.", githubPushed))
	}
	if githubRemoved := result.GithubTokenRemovedSessions(); githubRemoved > 0 {
		parts = append(parts, l10n.CountMsg(githubRemoved, "Removed the GitHub CLI token from %d session.", "Removed the GitHub CLI token from %d sessions.", githubRemoved))
	}
	if slopcopPushed := result.SlopcopLoginPushedSessions(); slopcopPushed > 0 {
		parts = append(parts, l10n.CountMsg(slopcopPushed, "Synced the slopcop login to %d session.", "Synced the slopcop login to %d sessions.", slopcopPushed))
	}
	if slopcopRemoved := result.SlopcopLoginRemovedSessions(); slopcopRemoved > 0 {
		parts = append(parts, l10n.CountMsg(slopcopRemoved, "Removed the slopcop login from %d session.", "Removed the slopcop login from %d sessions.", slopcopRemoved))
	}
	if len(parts) == 0 {
		return CredentialNotice{}, false
	}
	return CredentialNotice{Words: joinNotices(parts), Routine: true}, true
}
