package l10n

// Message is a sentence kept in its pieces, the English format and the values
// it formats, until it is worded for the person who reads it. The daemon
// serves several clients at once, each in its own language, so a refusal or a
// notice it creates cannot be worded when it is created: it is a Message, and
// the connection it is delivered on words it with In.
//
// A Message made with Msg is what l10n.F is for one reader; MsgC is Fc, and
// CountMsg is Count. English is the sentence in the source's language, which
// is also what a log line and an older client receive.
type Message struct {
	context string
	format  Text
	// other is the plural form of a counted message; format is its singular.
	other   Text
	counted bool
	n       int64
	args    []any
}

// Msg is the message l10n.F(format, args...) would be.
func Msg(format Text, args ...any) Message { return Message{format: format, args: args} }

// MsgC is the message l10n.Fc(context, format, args...) would be.
func MsgC(context string, format Text, args ...any) Message {
	return Message{context: context, format: format, args: args}
}

// CountMsg is the message l10n.Count(n, one, other, args...) would be.
func CountMsg[N integer](n N, one, other Text, args ...any) Message {
	count := int64(n)
	if n > 0 && count < 0 {
		count = 1<<63 - 1
	}
	return Message{format: one, other: other, counted: true, n: count, args: args}
}

// In is the message in l's language.
func (m Message) In(l Localizer) string {
	switch {
	case m.format == "":
		return ""
	case m.counted:
		return l.Count(m.n, m.format, m.other, m.args...)
	case m.context != "":
		return l.Fc(m.context, m.format, m.args...)
	}
	return l.F(m.format, m.args...)
}

// English is the message in the source's language.
func (m Message) English() string { return m.In(Localizer{}) }

// String is the English message, so a Message formats as the sentence the
// daemon's log and an older client have always had.
func (m Message) String() string { return m.English() }

// IsZero is whether m holds no message.
func (m Message) IsZero() bool { return m.format == "" }
