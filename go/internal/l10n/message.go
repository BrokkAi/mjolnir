package l10n

import (
	"encoding/json"
	"fmt"
)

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

// messageJSON is a Message as it is stored and sent: the English format (the
// catalog key), what changes it, and its arguments, each a string or a whole
// number, which is what a person can be shown. A reader that does not know the
// field keeps the English sentence beside it.
type messageJSON struct {
	Format  Text             `json:"format"`
	Other   Text             `json:"other,omitempty"`
	Context string           `json:"context,omitempty"`
	Counted bool             `json:"counted,omitempty"`
	N       int64            `json:"n,omitempty"`
	Args    []messageArgJSON `json:"args,omitempty"`
}

// messageArgJSON is one argument: {"s": "text"} or {"i": 3}.
type messageArgJSON struct {
	S *string `json:"s,omitempty"`
	I *int64  `json:"i,omitempty"`
}

// MarshalJSON stores m. An argument that is not a string or an integer is
// stored as the text fmt shows for it.
func (m Message) MarshalJSON() ([]byte, error) {
	stored := messageJSON{Format: m.format, Other: m.other, Context: m.context, Counted: m.counted, N: m.n}
	for _, argument := range m.args {
		switch value := argument.(type) {
		case int:
			number := int64(value)
			stored.Args = append(stored.Args, messageArgJSON{I: &number})
		case int64:
			stored.Args = append(stored.Args, messageArgJSON{I: &value})
		case int32:
			number := int64(value)
			stored.Args = append(stored.Args, messageArgJSON{I: &number})
		case uint32:
			number := int64(value)
			stored.Args = append(stored.Args, messageArgJSON{I: &number})
		case uint64:
			number := int64(value)
			stored.Args = append(stored.Args, messageArgJSON{I: &number})
		default:
			text := fmt.Sprint(value)
			stored.Args = append(stored.Args, messageArgJSON{S: &text})
		}
	}
	return json.Marshal(stored)
}

// UnmarshalJSON reads a stored message.
func (m *Message) UnmarshalJSON(data []byte) error {
	var stored messageJSON
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*m = Message{format: stored.Format, other: stored.Other, context: stored.Context, counted: stored.Counted, n: stored.N}
	for _, argument := range stored.Args {
		switch {
		case argument.I != nil:
			m.args = append(m.args, int(*argument.I))
		case argument.S != nil:
			m.args = append(m.args, *argument.S)
		default:
			m.args = append(m.args, "")
		}
	}
	return nil
}
