package l10n

// Worded is an error that keeps its sentence in pieces, to be worded in the
// language of whoever reads it.
type Worded interface {
	error
	Words() Message
}

// Error is a failure whose sentence is a Message. Code that cannot know who
// will read its failure, such as a configuration check that the daemon, the
// command line and the terminal all run, returns one, and whoever shows it to
// a person words it with Localizer.Reason. Error is the English sentence,
// which logs, error chains and programs read.
type Error struct {
	words Message
	cause error
}

// NewError is the failure l10n.F(format, args...) words. An argument that is
// an error stays on the chain, as %w keeps it under fmt.Errorf, and is worded
// with the sentence when it is itself Worded.
func NewError(format Text, args ...any) error {
	failure := &Error{words: Msg(format, args...)}
	for _, argument := range args {
		if cause, ok := argument.(error); ok {
			failure.cause = cause
		}
	}
	return failure
}

func (e *Error) Error() string { return e.words.English() }

// Words is the sentence in pieces.
func (e *Error) Words() Message { return e.words }

// Unwrap is the error the sentence reports, if any.
func (e *Error) Unwrap() error { return e.cause }

// Reason is err's sentence in l's language when err keeps it in pieces, and
// err's own text when it does not. An error that only wraps a Worded one keeps
// its own text, which says what the inner sentence does not.
func (l Localizer) Reason(err error) string {
	if worded, ok := err.(Worded); ok {
		if words := worded.Words(); !words.IsZero() {
			return words.In(l)
		}
	}
	return err.Error()
}
