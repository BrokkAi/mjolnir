package accounts

// The record of a refused refresh token, per login slot, shared by every
// harness whose login this process renews (Claude, Codex, Kimi, Muse), and
// the reading of a token endpoint's failed answer that decides what is
// recorded (#1832, #1860).

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// refusalRecord is a login slot's one record of the refresh token the
// provider refused, and how. It lives in this process's memory, so a
// restarted daemon (an upgrade that fixed a client ID, say) tries once more
// and records it again.
//
// The version grows on every change. A reader that observes the stored
// login snapshots the version first and may change the record afterwards
// only if the version is still the one it saw: an observation that another
// change overtook (a refusal recorded for a newer login while this read was
// in flight) cannot change the record. The lock is held for the snapshot and
// the compare-and-change, never across a read of the login.
type refusalRecord struct {
	mutex   sync.Mutex
	current *slotRefusal
	count   uint64
}

// slotRefusal is the refused exchange: the fingerprint of what it sent (the
// refresh token, and for Claude also the client ID and scopes) and how the
// provider refused it.
type slotRefusal struct {
	fingerprint uint64
	kind        RefusalKind
}

// fingerprintOf is the refused fingerprint GrantFacts takes: nil without a
// refusal.
func (r *slotRefusal) fingerprintOf() *uint64 {
	if r == nil {
		return nil
	}
	fingerprint := r.fingerprint
	return &fingerprint
}

func (r *refusalRecord) version() uint64 {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.count
}

// refused is the refusal as it stands now: the token and how it was refused,
// read together so an answer built from it agrees with itself.
func (r *refusalRecord) refused() *slotRefusal {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.current == nil {
		return nil
	}
	refused := *r.current
	return &refused
}

// setRefused sets the record, whatever it was: for the exchange's own outcome
// and for tests. Every change bumps the version.
func (r *refusalRecord) setRefused(refused *slotRefusal) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.current = refused
	r.count++
}

// endRecordOnSignOut: a login confirmed missing ends the record, if nothing
// changed it since seen, the version before the read.
func (r *refusalRecord) endRecordOnSignOut(seen uint64) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.count == seen && r.current != nil {
		r.current = nil
		r.count++
	}
}

// endRecordIfLoginChanged: a changed login is not the one that was refused:
// the record ends, if nothing changed it since seen, the version before the
// read. current is the fingerprint of the login that read found.
func (r *refusalRecord) endRecordIfLoginChanged(seen uint64, current *uint64) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.count == seen && r.current != nil &&
		(current == nil || *current != r.current.fingerprint) {
		r.current = nil
		r.count++
	}
}

// observe is what a renewer does with each read of the stored login: end the
// record if the login it found (current) is not the refused one, then read
// the record its decision uses. seen is the version taken before the read.
func (r *refusalRecord) observe(seen uint64, current *uint64) *slotRefusal {
	r.endRecordIfLoginChanged(seen, current)
	return r.refused()
}

// recordExchange is what an exchange of spent left: a success ends the
// record, a refusal records spent, and a failure that is not a refusal (a
// network error, a server error, a rejected client) leaves it as it was.
// The caller exchanged under the slot's native lock, so nothing else changed
// the stored login meanwhile.
func (r *refusalRecord) recordExchange(spent *uint64, refused bool, kind RefusalKind) {
	switch {
	case !refused:
		r.setRefused(nil)
	case spent != nil:
		r.setRefused(&slotRefusal{fingerprint: *spent, kind: kind})
	default:
		r.setRefused(nil)
	}
}

// refusalSlotKey is the key of the login slot whose credential file is
// marker: the canonical home LockSlot names, so two profile ids on one home
// share one record.
func refusalSlotKey(kind core.HarnessKind, marker string) string {
	// The same canonical home CredentialWriteGuardAcquire locks, so every
	// spelling of one file that takes one lock reads one record.
	directory := filepath.Dir(marker)
	canonical, err := core.Canonicalize(directory)
	if err != nil {
		canonical, err = filepath.Abs(directory)
		if err != nil {
			canonical = filepath.Clean(directory)
		}
	}
	if spec, err := core.LockSlot(kind, canonical); err == nil {
		return spec.Home
	}
	return canonical
}

var (
	refusalRecordsMutex sync.Mutex
	refusalRecords      = map[core.HarnessKind]map[string]*refusalRecord{}
)

// refusalRecordFor is the refusal record of the Codex, Kimi or Muse
// credential file marker. Claude's record lives in its
// claudeSlot, beside the slot's renewal hold.
func refusalRecordFor(kind core.HarnessKind, marker string) *refusalRecord {
	// One home can hold several logins (Kimi keeps one credential file per
	// deployment), so the record follows the file, not the home: the native
	// lock still serializes them.
	key := filepath.Join(refusalSlotKey(kind, marker), filepath.Base(marker))
	refusalRecordsMutex.Lock()
	defer refusalRecordsMutex.Unlock()
	slots, ok := refusalRecords[kind]
	if !ok {
		slots = map[string]*refusalRecord{}
		refusalRecords[kind] = slots
	}
	record, ok := slots[key]
	if !ok {
		record = &refusalRecord{}
		slots[key] = record
	}
	return record
}

// refreshVerdict is what a token endpoint's failed answer says about the
// refresh token it was sent.
type refreshVerdict int

const (
	// refreshVerdictRetry: nothing says the token is bad (a timeout, a rate
	// limit, a server error, an answer that names no cause): the next renewal
	// tries again.
	refreshVerdictRetry refreshVerdict = iota
	// refreshVerdictRefused: the provider refused this refresh token (an
	// invalid, expired, revoked, reused or consumed grant, or a bare 401 or
	// 403): it is not sent again until the stored login changes.
	refreshVerdictRefused
	// refreshVerdictClientRejected: the provider rejected the OAuth client
	// (its ID, grant type or scope), not the token: reported as such and not
	// recorded against the token.
	refreshVerdictClientRejected
)

// refreshAnswer is the reading of one failed exchange.
type refreshAnswer struct {
	verdict refreshVerdict
	// code is the OAuth error code that decided the verdict, when it is one
	// of the fixed codes below: safe to show and log, unlike the answer
	// itself.
	code string
}

// oauthClientErrorCodes are RFC 6749 section 5.2 codes that blame the client
// or the request, not the grant.
var oauthClientErrorCodes = []string{"invalid_client", "unauthorized_client", "unsupported_grant_type", "invalid_scope"}

// oauthGrantErrorCodes name a refresh grant that cannot be spent: RFC 6749's
// invalid_grant, and the codes Codex's token endpoint answers with
// (`refresh_token_expired`, `refresh_token_reused`,
// `refresh_token_invalidated`).
var oauthGrantErrorCodes = []string{
	"invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated",
	"invalid_refresh_token", "expired_token", "token_expired", "token_revoked",
}

// oauthTransientErrorCodes say the server could not answer now: RFC 6749's
// temporarily_unavailable and server_error, RFC 8628's slow_down, and the
// common rate-limit codes.
var oauthTransientErrorCodes = []string{"temporarily_unavailable", "server_error", "slow_down", "rate_limited", "rate_limit_exceeded", "too_many_requests"}

// grantFailureWords describe a refresh grant that cannot be spent (see
// grantFault, which also takes "used" after "already" or "been" and ignores
// negated ones).
var (
	grantFailureWords = []string{"invalid", "expired", "revoked", "reused", "consumed"}
	negationWords     = []string{"not", "never", "no", "isn", "wasn", "hasn", "hasnt", "isnt", "wasnt"}
)

// clientIDFaultWords, next to a client ID, say it is missing or wrong;
// "no" counts only right before it ("no client ID was provided") and "not"
// only after it ("client ID was not recognized").
var (
	clientIDFaultWords  = []string{"missing", "required", "invalid", "unknown", "rejected", "unrecognized", "unregistered", "mismatch", "mismatched", "wrong", "bad"}
	clientIDFaultBefore = append([]string{"no"}, clientIDFaultWords...)
	clientIDFaultAfter  = append([]string{"not"}, clientIDFaultWords...)
	auxiliaryVerbs      = []string{"is", "are", "was", "were", "be", "been", "has", "have", "had"}
)

// transientWords and transientPhrases say the answer is temporary. A bare
// "try again" is not one: "sign in and try again" asks for a new login.
var (
	transientWords   = []string{"temporarily", "temporary", "throttled", "throttling", "timeout"}
	transientPhrases = [][]string{{"rate", "limit"}, {"rate", "limited"}, {"too", "many"}, {"timed", "out"}, {"try", "again", "later"}, {"retry", "later"}, {"retry", "after"}}
)

// classifyRefreshAnswer reads a token endpoint's failed answer: its HTTP
// status and its body (JSON or text, read only for the fixed words below and
// never returned). The signals are taken in a fixed order, each one able to
// keep a token retryable before anything can record it, so a mixed answer
// errs toward trying again:
//
//  1. 408, 429 and 5xx are retried whatever the body says.
//  2. An OAuth client error code (invalid_client, unauthorized_client,
//     unsupported_grant_type, invalid_scope) is the client's; a structured
//     invalid_request is retried.
//  3. A transient code (temporarily_unavailable, server_error, slow_down,
//     a rate-limit code) or wording (rate limit, try again later,
//     temporarily) is retried.
//  4. A sentence blaming the client ID ("missing client_id", "client id is
//     invalid", "missing required parameter: client_id") is the client's.
//  5. 400, 401 or 403 with a grant error code (invalid_grant,
//     refresh_token_expired/revoked/consumed/..., any code joining a token
//     or grant to how it cannot be spent) or with a sentence saying the
//     refresh token or grant itself is invalid, expired, revoked, reused,
//     consumed or already used is a refusal.
//  6. A bare 401 or 403 is a refusal.
//  7. Anything else is retried.
func classifyRefreshAnswer(status int, body string) refreshAnswer {
	if status == 408 || status == 429 || status >= 500 {
		return refreshAnswer{verdict: refreshVerdictRetry}
	}
	if json.Valid([]byte(body)) {
		var values []string
		var collect func(json.RawMessage)
		collect = func(raw json.RawMessage) {
			var fields map[string]json.RawMessage
			if json.Unmarshal(raw, &fields) != nil {
				return
			}
			for _, name := range []string{"error", "code", "error_code", "error_description", "message", "detail"} {
				value, ok := fields[name]
				if !ok {
					continue
				}
				var s string
				if json.Unmarshal(value, &s) == nil {
					values = append(values, s)
				} else if name == "error" {
					collect(value)
				}
			}
		}
		collect(json.RawMessage(body))
		body = strings.Join(values, "\n")
	}
	words := refreshAnswerWords(body)
	var grant, client *refreshAnswer
	var retry, invalidRequest bool
	for _, word := range words {
		answer, recognized := classifyOAuthCode(word)
		if !recognized {
			continue
		}
		switch answer.verdict {
		case refreshVerdictRetry:
			retry = true
			invalidRequest = invalidRequest || word == "invalid_request"
		case refreshVerdictClientRejected:
			client = &answer
		case refreshVerdictRefused:
			grant = &answer
		}
	}
	if invalidRequest {
		return refreshAnswer{verdict: refreshVerdictRetry}
	}
	if client != nil {
		return *client
	}
	if retry || transient(words) {
		return refreshAnswer{verdict: refreshVerdictRetry}
	}
	sentences := refreshAnswerSentences(body)
	if clientIDFault(sentences) {
		return refreshAnswer{verdict: refreshVerdictClientRejected}
	}
	if status == 400 || status == 401 || status == 403 {
		if grant != nil {
			return *grant
		}
		for _, word := range words {
			if grantErrorCode(word) {
				return refreshAnswer{verdict: refreshVerdictRefused}
			}
		}
		if grantFault(sentences) {
			return refreshAnswer{verdict: refreshVerdictRefused}
		}
		if nonRefreshTokenFault(words, sentences) {
			return refreshAnswer{verdict: refreshVerdictRetry}
		}
		if negatedGrantFault(sentences) {
			return refreshAnswer{verdict: refreshVerdictRetry}
		}
	}
	if status == 401 || status == 403 {
		return refreshAnswer{verdict: refreshVerdictRefused}
	}
	return refreshAnswer{verdict: refreshVerdictRetry}
}

// An explicitly negated grant fault is contrary evidence, not a bare 401.
func negatedGrantFault(sentences [][]string) bool {
	for _, sentence := range sentences {
		var positive []string
		negated := false
		for _, word := range sentence {
			if slices.Contains(negationWords, word) {
				negated = true
				continue
			}
			if word != "t" {
				positive = append(positive, word)
			}
		}
		if negated && grantFault([][]string{positive}) {
			return true
		}
	}
	return false
}

// Every recognized OAuth code is interpreted alike in every error field.
func classifyOAuthCode(code string) (refreshAnswer, bool) {
	switch {
	case code == "invalid_request" || slices.Contains(oauthTransientErrorCodes, code):
		return refreshAnswer{verdict: refreshVerdictRetry}, true
	case slices.Contains(oauthClientErrorCodes, code):
		return refreshAnswer{verdict: refreshVerdictClientRejected, code: code}, true
	case slices.Contains(oauthGrantErrorCodes, code):
		return refreshAnswer{verdict: refreshVerdictRefused, code: code}, true
	default:
		return refreshAnswer{}, false
	}
}

// transient: a transient OAuth code, word or phrase.
func transient(words []string) bool {
	for index, word := range words {
		if slices.Contains(transientWords, word) {
			return true
		}
		for _, phrase := range transientPhrases {
			if index+len(phrase) <= len(words) && slices.Equal(words[index:index+len(phrase)], phrase) {
				return true
			}
		}
	}
	return false
}

// clientIDFault: a sentence blames the client ID ("client_id", "clientId",
// "client id"). Either a fault word is right before it or within two words
// after it (auxiliary verbs aside): "invalid client_id", "no client ID was
// provided", "client ID has been rejected", "client ID was not recognized".
// Or the sentence names the client ID and a fault word and no token or grant
// at all, so the fault can only be the client ID's: "missing required
// parameter: client_id". "Invalid refresh token for this client ID" names
// the token, so its fault is the token's.
func clientIDFault(sentences [][]string) bool {
	for _, words := range sentences {
		named, anchored, faulted := false, false, false
		for index := 0; index < len(words); index++ {
			if slices.Contains(grantAnchors, words[index]) {
				anchored = true
			}
			if slices.Contains(clientIDFaultBefore, words[index]) || slices.Contains(clientIDFaultAfter, words[index]) {
				faulted = true
			}
			start, end := index, index
			switch {
			case words[index] == "client_id" || words[index] == "clientid":
			case words[index] == "client" && index+1 < len(words) && words[index+1] == "id":
				end = index + 1
			default:
				continue
			}
			named = true
			if start > 0 && slices.Contains(clientIDFaultBefore, words[start-1]) {
				return true
			}
			counted := 0
			for after := end + 1; after < len(words) && counted < 2; after++ {
				if slices.Contains(auxiliaryVerbs, words[after]) {
					continue
				}
				if slices.Contains(clientIDFaultAfter, words[after]) {
					return true
				}
				counted++
			}
		}
		if named && faulted && !anchored {
			return true
		}
	}
	return false
}

// grantErrorCode: an error code made of underscore-joined parts that names
// a token or grant and how it cannot be spent (refresh_token_revoked,
// refresh_token_consumed, grant_expired, ...), beyond the listed
// oauthGrantErrorCodes. OAuth client codes such as unsupported_grant_type
// are decided before this is asked.
func grantErrorCode(word string) bool {
	parts := strings.Split(word, "_")
	if len(parts) < 2 {
		return false
	}
	for i := 1; i < len(parts); i++ {
		if parts[i] == "token" && (parts[i-1] == "access" || parts[i-1] == "id") {
			return false
		}
	}
	anchored := slices.ContainsFunc(parts, func(part string) bool {
		return part == "refresh" || part == "grant" || part == "token"
	})
	faulted := slices.ContainsFunc(parts, func(part string) bool {
		return slices.Contains(grantFailureWords, part) || part == "invalidated" || part == "used"
	})
	return anchored && faulted
}

// grantAnchors name the refresh token or grant.
var grantAnchors = []string{"refresh", "grant", "token"}

// Words that continue a clause describing the token rather than naming a
// compound such as "refresh token request".
var grantClauseWords = []string{
	"and", "or", "but", "that", "which", "in", "for", "on", "from", "of", "at", "with", "during", "while", "by", "to",
	"provided", "supplied", "given", "received", "sent", "submitted", "detected", "found", "encountered", "specified", "presented", "used",
}

// grantFault: a sentence says the refresh token or grant itself cannot be
// spent. A fault word (invalid, expired, revoked, reused, consumed, or
// "already used"/"been used") either stands right before the token or grant
// ("invalid refresh token", "expired grant") or follows it as a predicate
// ("the refresh token you provided has
// expired", "the refresh token was already used"). A fault word that
// describes something else ("invalid request for refresh grant") or is
// negated ("refresh token is not expired", "has not been revoked") does not
// count.
func grantFault(sentences [][]string) bool {
	fault := func(words []string, at int) bool {
		word := words[at]
		if word == "used" {
			if at == 0 || (words[at-1] != "already" && words[at-1] != "been") {
				return false
			}
		} else if !slices.Contains(grantFailureWords, word) {
			return false
		}
		// Negated: a negation before it, auxiliary verbs between ("t" is
		// what remains of "isn't" after "isn").
		for before := at - 1; before >= 0; before-- {
			switch {
			case slices.Contains(negationWords, words[before]):
				return false
			case slices.Contains(auxiliaryVerbs, words[before]) || words[before] == "yet" || words[before] == "already" || words[before] == "t":
				continue
			}
			break
		}
		return true
	}
	for _, words := range sentences {
		for index, word := range words {
			if !slices.Contains(grantAnchors, word) {
				continue
			}
			if word == "token" && index > 0 && (words[index-1] == "access" || words[index-1] == "id") {
				continue
			}
			anchorStart := index
			after := index + 1
			if word == "refresh" && after < len(words) && (words[after] == "token" || words[after] == "grant") {
				after++
				index++
			}
			if anchorStart > 0 && fault(words, anchorStart-1) && (after == len(words) || slices.Contains(auxiliaryVerbs, words[after]) || slices.Contains(grantClauseWords, words[after])) {
				return true
			}
			if after+1 < len(words) && words[after] == "you" && words[after+1] == "provided" {
				after += 2
			}
			for ; after < len(words); after++ {
				if fault(words, after) {
					return true
				}
				if !slices.Contains(auxiliaryVerbs, words[after]) && !slices.Contains(negationWords, words[after]) && words[after] != "already" && words[after] != "yet" && words[after] != "t" {
					break
				}
			}
		}
	}
	return false
}

// A 401/403 naming a failed access or ID token is not a bare refusal of
// the refresh token. Apply the same fault grammar to that token explicitly.
func nonRefreshTokenFault(words []string, sentences [][]string) bool {
	for _, word := range words {
		parts := strings.Split(word, "_")
		for i := 1; i < len(parts); i++ {
			if parts[i] == "token" && (parts[i-1] == "access" || parts[i-1] == "id") {
				parts[i-1] = "refresh"
				if grantErrorCode(strings.Join(parts, "_")) {
					return true
				}
			}
		}
	}
	for _, sentence := range sentences {
		for i := 1; i < len(sentence); i++ {
			if sentence[i] == "token" && (sentence[i-1] == "access" || sentence[i-1] == "id") {
				copy := slices.Clone(sentence)
				copy[i-1] = "refresh"
				if grantFault([][]string{copy}) {
					return true
				}
			}
		}
	}
	return false
}

// refreshAnswerSentences splits text into sentences (at '.', ';', '!', '?'
// and line breaks), each as refreshAnswerWords.
func refreshAnswerSentences(text string) [][]string {
	var sentences [][]string
	for _, sentence := range strings.FieldsFunc(text, func(r rune) bool {
		return r == '.' || r == ';' || r == '!' || r == '?' || r == '\n'
	}) {
		if words := refreshAnswerWords(sentence); len(words) > 0 {
			sentences = append(sentences, words)
		}
	}
	return sentences
}

// refreshAnswerWords splits text into lowercase words of letters, digits
// and underscores, so `invalid_grant` is a word and `invalid_grant_result`
// is not `invalid_grant`.
func refreshAnswerWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !(r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
}

// refusalStatus is the status a refusal is described by: the answer's own
// when it is 400, 401 or 403, and 401 otherwise (an answer read from a
// harness's message, which names no status).
func refusalStatus(status int) uint16 {
	switch status {
	case 400, 401, 403:
		return uint16(status)
	}
	return 401
}
