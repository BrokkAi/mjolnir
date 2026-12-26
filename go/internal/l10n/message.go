package l10n

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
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
	quoted  bool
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

// In is the message in l's language. An argument that is itself a Message, or
// a Worded error (a refusal's sentence inside the notice that reports it), is
// worded in l too, so a French sentence never holds an English clause.
func (m Message) In(l Localizer) string {
	args := wordedArgs(m.args, l)
	switch {
	case m.format == "":
		return ""
	case m.counted:
		return l.Count(m.n, m.format, m.other, args...)
	case m.context != "":
		return l.Fc(m.context, m.format, args...)
	}
	return l.F(m.format, args...)
}

// wordedArgs is args with each sentence held in pieces put in l's language;
// the slice itself when it holds none.
func wordedArgs(args []any, l Localizer) []any {
	var worded []any
	for i, argument := range args {
		nested, ok := nestedMessage(argument)
		if !ok {
			continue
		}
		if worded == nil {
			worded = append([]any(nil), args...)
		}
		worded[i] = nested.In(l)
	}
	if worded == nil {
		return args
	}
	return worded
}

// nestedMessage is the sentence an argument holds in pieces: a Message, or a
// Worded error's.
func nestedMessage(argument any) (Message, bool) {
	switch value := argument.(type) {
	case Message:
		return value, true
	case *Message:
		if value == nil {
			return Message{}, false
		}
		return *value, true
	case Worded:
		words := value.Words()
		return words, !words.IsZero()
	}
	return Message{}, false
}

// English is the message in the source's language.
func (m Message) English() string { return m.In(Localizer{}) }

// WordedAs is text, an English sentence kept beside the message it was made
// from, in l's language. The message counts only while it says text in English,
// so one left behind by a writer that did not know it changes nothing. A nil
// message leaves text as it is.
func (m *Message) WordedAs(text string, l Localizer) string {
	if m == nil || m.English() != text {
		return text
	}
	return m.In(l)
}

// String is the English message, so a Message formats as the sentence the
// daemon's log and an older client have always had.
func (m Message) String() string { return m.English() }

// WithArg is m with its argument at index replaced by value, and m itself when
// it has no such argument. A line that changes state (a shell command that
// goes from queued to running) changes the argument, never the worded text.
func (m Message) WithArg(index int, value any) Message {
	if index < 0 || index >= len(m.args) {
		return m
	}
	changed := m
	changed.args = append([]any(nil), m.args...)
	changed.args[index] = value
	return changed
}

// AsQuote is m marked as one quoted text, sentences included, for WithQuotes.
func (m Message) AsQuote() Message {
	m.quoted = true
	return m
}

// CutQuote is head, quoted text that was cut short, and on a line of its own
// cut, the sentence that says so, marked as one quote: WithQuotes shortens the
// two together, and cut is worded for each reader while it is kept whole.
func CutQuote(head string, cut Message) Message {
	return Msg("%s\n%s", head, cut).AsQuote()
}

// Within is m when its English fits in limit bytes. Otherwise it is m's head
// and, on a line of its own, cut, marked as one quote as CutQuote marks a cut
// text; limit includes that line in English. The head is cut inside the text m
// quotes where a cut of its English at a UTF-8 boundary falls, so its English
// is that cut. A sentence of m's own that the cut would split is left out
// whole instead, unless the cut falls in the argument that ends it.
func (m Message) Within(limit int, cut Message) Message {
	if len(m.English()) <= limit {
		return m
	}
	return Msg("%s\n%s", m.head(max(limit-len("\n")-len(cut.English()), 0)), cut).AsQuote()
}

// head is m cut to at most n bytes of English, as Within cuts it. Only a
// format made of %s and blank space joins texts without words of its own, so
// only such a format is cut between its arguments; any other is one sentence.
func (m Message) head(n int) Message {
	english := m.English()
	if len(english) <= n {
		return m
	}
	literals, ok := formatLiterals(string(m.format))
	if m.counted || !ok || len(literals) != len(m.args)+1 {
		return Message{}
	}
	blank := true
	for _, literal := range literals {
		blank = blank && strings.TrimSpace(literal) == ""
	}
	format, used := "", 0
	for i, literal := range literals {
		if used+len(literal) > n {
			if !blank {
				return Message{}
			}
			cut := m
			cut.format, cut.args = Text(format+utf8Head(literal, n-used)), m.args[:i:i]
			return cut
		}
		format, used = format+literal, used+len(literal)
		if i == len(m.args) {
			break
		}
		var text string
		nested, isMessage := nestedMessage(m.args[i])
		if isMessage {
			text = nested.English()
		} else {
			text = fmt.Sprintf("%s", m.args[i])
		}
		if used+len(text) <= n {
			format, used = format+"%s", used+len(text)
			continue
		}
		if !blank && (i != len(m.args)-1 || literals[i+1] != "") {
			return Message{}
		}
		var part any = utf8Head(text, n-used)
		if isMessage {
			part = nested.head(n - used)
		}
		cut := m
		if blank {
			cut.format = Text(format + "%s")
		}
		cut.args = append(m.args[:i:i], part)
		return cut
	}
	return m
}

// formatLiterals is the text of format around its verbs, one more than the
// verbs; false when it has a verb other than %s.
func formatLiterals(format string) ([]string, bool) {
	literals := strings.Split(format, "%s")
	for _, literal := range literals {
		if strings.Contains(literal, "%") {
			return nil, false
		}
	}
	return literals, true
}

// utf8Head is text's first n bytes, less the end of a character they split.
func utf8Head(text string, n int) string {
	for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:min(n, len(text))]
}

// WithQuotes is m with quote applied to every text it quotes, at any depth: the
// words of a harness, a provider or an error, never the sentences around them,
// so a long quote is cut without cutting a translation.
// A message marked by AsQuote is quoted as a whole in English. It keeps its
// translations unless the quote changes.
func (m Message) WithQuotes(quote func(string) string) Message {
	if m.quoted {
		english := m.English()
		if q := quote(english); q != english {
			return Msg("%s", q)
		}
		return m
	}
	quoted := m
	quoted.args = append([]any(nil), m.args...)
	for i, argument := range quoted.args {
		if words, ok := nestedMessage(argument); ok {
			quoted.args[i] = words.WithQuotes(quote)
			continue
		}
		switch value := argument.(type) {
		case string:
			quoted.args[i] = quote(value)
		case error:
			quoted.args[i] = quote(value.Error())
		}
	}
	return quoted
}

// MessageArg returns the nested message at index, when present.
func (m Message) MessageArg(index int) (Message, bool) {
	if index < 0 || index >= len(m.args) {
		return Message{}, false
	}
	return nestedMessage(m.args[index])
}

// StringArg returns the string argument at index, when present.
func (m Message) StringArg(index int) (string, bool) {
	if index < 0 || index >= len(m.args) {
		return "", false
	}
	value, ok := m.args[index].(string)
	return value, ok
}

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
	Quote   bool             `json:"quote,omitempty"`
	Counted bool             `json:"counted,omitempty"`
	N       int64            `json:"n,omitempty"`
	Args    []messageArgJSON `json:"args,omitempty"`
}

// messageArgJSON is one argument: {"s": "text"}, {"i": 3} or, for a sentence
// that is itself a message, {"m": {...}}.
type messageArgJSON struct {
	S *string      `json:"s,omitempty"`
	I *int64       `json:"i,omitempty"`
	M *messageJSON `json:"m,omitempty"`
}

// MarshalJSON stores m. An argument that is not a string or an integer is
// stored as the text fmt shows for it.
func (m Message) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.stored())
}

// stored is m in its stored form.
func (m Message) stored() messageJSON {
	stored := messageJSON{Format: m.format, Other: m.other, Context: m.context, Counted: m.counted, N: m.n, Quote: m.quoted}
	for _, argument := range m.args {
		if words, ok := nestedMessage(argument); ok {
			nested := words.stored()
			stored.Args = append(stored.Args, messageArgJSON{M: &nested})
			continue
		}
		switch value := argument.(type) {
		case *Message:
			// A nil one, which says nothing.
			stored.Args = append(stored.Args, messageArgJSON{S: new(string)})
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
	return stored
}

// UnmarshalJSON reads a stored message.
func (m *Message) UnmarshalJSON(data []byte) error {
	var stored messageJSON
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*m = stored.message()
	return nil
}

// message is a stored message read back.
func (stored messageJSON) message() Message {
	m := Message{format: stored.Format, other: stored.Other, context: stored.Context, counted: stored.Counted, n: stored.N, quoted: stored.Quote}
	for _, argument := range stored.Args {
		switch {
		case argument.I != nil:
			m.args = append(m.args, int(*argument.I))
		case argument.S != nil:
			m.args = append(m.args, *argument.S)
		case argument.M != nil:
			m.args = append(m.args, argument.M.message())
		default:
			m.args = append(m.args, "")
		}
	}
	return m
}
