// Port of mj-core/src/refusal.rs.

// Refusals: failures whose reason is safe to send to whoever asked.
//
// Most failures name profile homes, project paths, SSH hosts or container
// locators, so they stay on the controller and the caller gets a generic
// answer plus a reference into the daemon log. A refusal is different: it is a
// precondition the caller can fix, and the sentence that says so is written
// for that caller.
//
// The reason travels as a marker on the error chain, so wrapping with
// fmt.Errorf("...: %w") does not hide it:
//
//	return RefusalPrecondition("create a workspace first").Wrap(source)
//
// Anything that is not marked stays internal. That is the safe default: a new
// failure site leaks nothing until someone writes a sentence for it.

package core

import (
	"errors"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Refusal says why a request was refused, in words meant for the person who
// made it.
type Refusal struct {
	kind RefusalKind
	// message is the refusal in English, which logs, error chains and older
	// clients read; words, when the refusal was made with RefusalPreconditionf
	// or RefusalUnusablef, is the same sentence in pieces for the daemon to
	// word in the language of the client it answers.
	message string
	words   l10n.Message
	code    *string
	final   bool
	// source is the error this refusal was attached to as context, the way
	// anyhow's `.context(refusal)` keeps the underlying failure on the chain.
	// It is never compared or shown to the caller.
	source error
}

// RefusalKind is which kind of refusal this is. The two map onto the answers
// the HTTP surfaces already give: a state the caller must change first, and a
// request naming something the controller cannot use.
type RefusalKind int

const (
	// RefusalKindPrecondition: something must be set up or finished before
	// this can run.
	RefusalKindPrecondition RefusalKind = iota
	// RefusalKindUnusable: the request itself names something unusable.
	RefusalKindUnusable
)

// RefusalPrecondition is a state the caller has to change before the request
// can run.
func RefusalPrecondition(message string) Refusal {
	return Refusal{kind: RefusalKindPrecondition, message: message}
}

// RefusalUnusable is a request that names something the controller cannot
// use.
func RefusalUnusable(message string) Refusal {
	return Refusal{kind: RefusalKindUnusable, message: message}
}

// RefusalPreconditionf is RefusalPrecondition for a message the reader's
// language words: format and args are what l10n.F takes.
func RefusalPreconditionf(format l10n.Text, args ...any) Refusal {
	return RefusalPreconditionMsg(l10n.Msg(format, args...))
}

// RefusalPreconditionMsg is RefusalPreconditionf for a message made
// beforehand, when the code chooses between whole sentences.
func RefusalPreconditionMsg(words l10n.Message) Refusal {
	return Refusal{kind: RefusalKindPrecondition, message: words.English(), words: words}
}

// RefusalUnusablef is RefusalUnusable for a message the reader's language
// words.
func RefusalUnusablef(format l10n.Text, args ...any) Refusal {
	return RefusalUnusableMsg(l10n.Msg(format, args...))
}

// RefusalUnusableMsg is RefusalUnusablef for a message made beforehand.
func RefusalUnusableMsg(words l10n.Message) Refusal {
	return Refusal{kind: RefusalKindUnusable, message: words.English(), words: words}
}

// WithCode names the reason for clients that choose their own remedy, so the
// message can stay free of instructions for one surface.
func (r Refusal) WithCode(code string) Refusal {
	r.code = &code
	return r
}

// Final marks a refusal whose guidance replaces retrying this request.
func (r Refusal) Final() Refusal {
	r.final = true
	return r
}

// IsFinal reports whether the caller should omit advice to retry.
func (r Refusal) IsFinal() bool { return r.final }

// Wrap attaches the refusal as context over source: the result reads as the
// refusal's message and still unwraps to source. This is the Go form of
// anyhow's `source.context(refusal)`.
func (r Refusal) Wrap(source error) error {
	r.source = source
	return r
}

// withCause is r with source as its cause, still a Refusal: for a reason that
// is returned as a value, where Wrap would make it an error.
func (r Refusal) withCause(source error) Refusal {
	r.source = source
	return r
}

// Code is the reason's code, if it has one.
func (r Refusal) Code() (string, bool) {
	if r.code == nil {
		return "", false
	}
	return *r.code, true
}

func (r Refusal) Kind() RefusalKind { return r.kind }

// Message is the refusal in English.
func (r Refusal) Message() string { return r.message }

// Words is the refusal in pieces, to be worded in a reader's language; the
// zero Message for a refusal made with only its English sentence.
func (r Refusal) Words() l10n.Message { return r.words }

// Sentence is the refusal as one sentence of a longer message: its words, or
// its English sentence when it was not made in pieces, ending in a full stop.
func (r Refusal) Sentence() l10n.Message {
	words := r.words
	if words.IsZero() {
		words = l10n.Msg("%s", r.message)
	}
	if !strings.HasSuffix(strings.TrimSpace(r.message), ".") {
		words = l10n.Msg("%s.", words)
	}
	return words
}

// MessageIn is the refusal in l's language: its English sentence when it was
// not made in pieces.
func (r Refusal) MessageIn(l l10n.Localizer) string {
	if r.words.IsZero() {
		return r.message
	}
	return r.words.In(l)
}

// Equal compares kind, message, finality and code.
func (r Refusal) Equal(other Refusal) bool {
	codeA, okA := r.Code()
	codeB, okB := other.Code()
	return r.kind == other.kind && r.message == other.message && r.final == other.final && okA == okB && codeA == codeB
}

// listWords folds items into one argument of a message, each next item
// through join (such as "%s, %s"), so that an item's own words are worded
// with the sentence that lists them. items must not be empty.
func listWords(join l10n.Text, items []any) any {
	list := items[0]
	for _, item := range items[1:] {
		list = l10n.Msg(join, list, item)
	}
	return list
}

// RefusalOf is the refusal err carries, if any.
//
// The marker is carried by the error, not by its text, and errors.As walks
// every wrapped layer, so added context does not hide it.
func RefusalOf(err error) (Refusal, bool) {
	var refusal Refusal
	if !errors.As(err, &refusal) {
		return Refusal{}, false
	}
	refusal.source = nil
	return refusal, true
}

// Error is the refusal's message.
func (r Refusal) Error() string { return r.message }

// Unwrap is the error the refusal was attached to, if any.
func (r Refusal) Unwrap() error { return r.source }
