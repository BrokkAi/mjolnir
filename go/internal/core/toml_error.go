// Port of toml_edit 0.20.2 src/parser/{mod,errors,document,trivia,key,table,
// array,inline_table,value,strings,numbers,datetime,state}.rs, and of the
// parts of winnow 0.5.40 those parsers use, reduced to what decides the
// error text of a document toml refuses.
//
// BurntSushi/toml stays the authority on whether a document is valid and on
// the values it holds (DecodeTOML). The Rust build parses with toml 0.8.2 on
// toml_edit 0.20.2 on winnow 0.5.40, and what its `toml::de::Error` prints
// for a refused document is the text of that parser: the position, the
// source line, a caret and the error contexts it collected. rustTOMLParse
// re-parses the text with the same grammar, in the same order, with winnow's
// semantics for where an alternative leaves the input and which error it
// reports, so the Go build prints the same text and points at the same byte.
// It is a pure function of the document text.

package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// tomlContext is one winnow `StrContext`: a `Label` or an `Expected` value.
type tomlContext struct {
	label bool
	// text is the label name, or the `Display` of the expected value.
	text string
}

func tomlLabel(name string) tomlContext { return tomlContext{label: true, text: name} }

// tomlExpectChar is `StrContextValue::CharLiteral(c)`.
func tomlExpectChar(c rune) tomlContext {
	switch c {
	case '\n':
		return tomlContext{text: "newline"}
	case '`':
		return tomlContext{text: "'`'"}
	}
	return tomlContext{text: "`" + string(c) + "`"}
}

// tomlExpectString is `StrContextValue::StringLiteral(s)`.
func tomlExpectString(s string) tomlContext { return tomlContext{text: "`" + s + "`"} }

// tomlExpectDescription is `StrContextValue::Description(s)`.
func tomlExpectDescription(s string) tomlContext { return tomlContext{text: s} }

// tomlPErr is winnow's `ErrMode<ContextError>`: a backtrackable or cut
// error, the contexts added on the way out (innermost first), and the
// external cause, if any.
type tomlPErr struct {
	cut      bool
	contexts []tomlContext
	cause    string
	hasCause bool
}

// tomlBacktrack is `ErrMode::from_error_kind`: a backtrackable error with
// no context.
func tomlBacktrack() *tomlPErr { return &tomlPErr{} }

// tomlExternal is `ErrMode::from_external_error`: a backtrackable error
// that holds only the cause.
func tomlExternal(cause string) *tomlPErr { return &tomlPErr{cause: cause, hasCause: true} }

func (e *tomlPErr) withContexts(contexts []tomlContext) *tomlPErr {
	next := *e
	next.contexts = append(append([]tomlContext(nil), e.contexts...), contexts...)
	return &next
}

func (e *tomlPErr) asCut() *tomlPErr {
	if e.cut {
		return e
	}
	next := *e
	next.cut = true
	return &next
}

// display is `ContextError`'s Display: the first label as "invalid X", the
// expected values in order, then the cause, one per line.
func (e *tomlPErr) display() string {
	var out strings.Builder
	newline := false
	for _, context := range e.contexts {
		if context.label {
			newline = true
			out.WriteString("invalid " + context.text)
			break
		}
	}
	var expected []string
	for _, context := range e.contexts {
		if !context.label {
			expected = append(expected, context.text)
		}
	}
	if len(expected) > 0 {
		if newline {
			out.WriteString("\n")
		}
		newline = true
		out.WriteString("expected " + strings.Join(expected, ", "))
	}
	if e.hasCause {
		if newline {
			out.WriteString("\n")
		}
		out.WriteString(e.cause)
	}
	return out.String()
}

// tomlInput is `Located<&BStr>`: the document bytes and the offset the next
// parser reads from. A parser that fails leaves the offset where it
// stopped, unless it resets it, as winnow does.
type tomlInput struct {
	text string
	pos  int
}

// tomlParser is winnow's `Parser`: it reads from the input and returns its
// output, which only the grammar rules that use it look at.
type tomlParser func(in *tomlInput) (any, *tomlPErr)

// tomlSome is the `Some` of an `opt`.
type tomlSome struct{ value any }

func tomlIsByte(c byte) func(byte) bool { return func(b byte) bool { return b == c } }

func tomlIsRange(low, high byte) func(byte) bool {
	return func(b byte) bool { return b >= low && b <= high }
}

func tomlIsAnyOf(predicates ...func(byte) bool) func(byte) bool {
	return func(b byte) bool {
		for _, predicate := range predicates {
			if predicate(b) {
				return true
			}
		}
		return false
	}
}

var (
	tomlIsWSChar    = tomlIsAnyOf(tomlIsByte(' '), tomlIsByte('\t'))
	tomlIsNonASCII  = tomlIsRange(0x80, 0xff)
	tomlIsNonEOL    = tomlIsAnyOf(tomlIsByte(0x09), tomlIsRange(0x20, 0x7e), tomlIsNonASCII)
	tomlIsDigit     = tomlIsRange('0', '9')
	tomlIsHexDigit  = tomlIsAnyOf(tomlIsDigit, tomlIsRange('A', 'F'), tomlIsRange('a', 'f'))
	tomlIsUnquoted  = tomlIsAnyOf(tomlIsRange('A', 'Z'), tomlIsRange('a', 'z'), tomlIsDigit, tomlIsByte('-'), tomlIsByte('_'))
	tomlIsBasicChar = tomlIsAnyOf(tomlIsWSChar, tomlIsByte(0x21), tomlIsRange(0x23, 0x5b), tomlIsRange(0x5d, 0x7e), tomlIsNonASCII)
	tomlIsLiteral   = tomlIsAnyOf(tomlIsByte(0x09), tomlIsRange(0x20, 0x26), tomlIsRange(0x28, 0x7e), tomlIsNonASCII)
)

// tpAny is `any`: one byte, or a backtrackable error at the end.
func tpAny(in *tomlInput) (any, *tomlPErr) {
	if in.pos >= len(in.text) {
		return nil, tomlBacktrack()
	}
	b := in.text[in.pos]
	in.pos++
	return b, nil
}

// tpOneOf is `one_of`: `any.verify`, which puts the byte back on a mismatch.
func tpOneOf(predicate func(byte) bool) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := tpAny(in)
		if err != nil {
			return nil, err
		}
		if !predicate(value.(byte)) {
			in.pos = start
			return nil, tomlBacktrack()
		}
		return value, nil
	}
}

// tpNoneOf is `none_of`.
func tpNoneOf(predicate func(byte) bool) tomlParser {
	return tpOneOf(func(b byte) bool { return !predicate(b) })
}

// tpTag is `tag`: the literal, consuming nothing when it is not there.
func tpTag(literal string) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		if !strings.HasPrefix(in.text[in.pos:], literal) {
			return nil, tomlBacktrack()
		}
		in.pos += len(literal)
		return literal, nil
	}
}

// tpTake is `take(count)`: that many bytes, or a backtrackable error.
func tpTake(count int) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		if len(in.text)-in.pos < count {
			return nil, tomlBacktrack()
		}
		taken := in.text[in.pos : in.pos+count]
		in.pos += count
		return taken, nil
	}
}

// tpTakeWhile is `take_while(min..=max, set)`; a negative max is unbounded.
func tpTakeWhile(minimum, maximum int, predicate func(byte) bool) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		n := 0
		for in.pos+n < len(in.text) && (maximum < 0 || n < maximum) && predicate(in.text[in.pos+n]) {
			n++
		}
		if n < minimum {
			return nil, tomlBacktrack()
		}
		taken := in.text[in.pos : in.pos+n]
		in.pos += n
		return taken, nil
	}
}

// tpEOF is `eof`.
func tpEOF(in *tomlInput) (any, *tomlPErr) {
	if in.pos != len(in.text) {
		return nil, tomlBacktrack()
	}
	return "", nil
}

// tpFail is `fail`.
func tpFail(in *tomlInput) (any, *tomlPErr) { return nil, tomlBacktrack() }

// tpPeek is `peek`: the result of the parser, with the input put back.
func tpPeek(p tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := p(in)
		in.pos = start
		return value, err
	}
}

// tpOpt is `opt`: a backtrackable failure is `None` with the input put
// back; a cut failure goes on. The output is a *tomlSome, nil for `None`.
func tpOpt(p tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := p(in)
		if err == nil {
			return &tomlSome{value: value}, nil
		}
		if err.cut {
			return nil, err
		}
		in.pos = start
		return (*tomlSome)(nil), nil
	}
}

// tpCut is `cut_err`.
func tpCut(p tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		value, err := p(in)
		if err != nil {
			return nil, err.asCut()
		}
		return value, nil
	}
}

// tpCtx is `.context(a).context(b)...`: the contexts are added in the
// order given, on a backtrackable or a cut error alike.
func tpCtx(p tomlParser, contexts ...tomlContext) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		value, err := p(in)
		if err != nil {
			return nil, err.withContexts(contexts)
		}
		return value, nil
	}
}

// tpAlt is `alt`: each branch starts from where the first started; the
// error is the last branch's, and the input stays where that branch left
// it. A cut error ends the alternatives.
func tpAlt(branches ...tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		var last *tomlPErr
		for _, branch := range branches {
			in.pos = start
			value, err := branch(in)
			if err == nil {
				return value, nil
			}
			if err.cut {
				return nil, err
			}
			last = err
		}
		return nil, last
	}
}

// tpSeq is a tuple of parsers, with the outputs in order.
func tpSeq(parsers ...tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		outputs := make([]any, len(parsers))
		for i, p := range parsers {
			value, err := p(in)
			if err != nil {
				return nil, err
			}
			outputs[i] = value
		}
		return outputs, nil
	}
}

// tpPreceded is `preceded`.
func tpPreceded(first, second tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		if _, err := first(in); err != nil {
			return nil, err
		}
		return second(in)
	}
}

// tpTerminated is `terminated`.
func tpTerminated(first, second tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		value, err := first(in)
		if err != nil {
			return nil, err
		}
		if _, err := second(in); err != nil {
			return nil, err
		}
		return value, nil
	}
}

// tpDelimited is `delimited`.
func tpDelimited(first, second, third tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		if _, err := first(in); err != nil {
			return nil, err
		}
		value, err := second(in)
		if err != nil {
			return nil, err
		}
		if _, err := third(in); err != nil {
			return nil, err
		}
		return value, nil
	}
}

// tpMap is `.map`.
func tpMap(p tomlParser, f func(any) any) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		value, err := p(in)
		if err != nil {
			return nil, err
		}
		return f(value), nil
	}
}

// tpConst is `.value(v)`.
func tpConst(p tomlParser, constant any) tomlParser {
	return tpMap(p, func(any) any { return constant })
}

// tpTryMap is `.try_map`: a failing conversion puts the input back to where
// the parser started and reports the cause alone.
func tpTryMap(p tomlParser, f func(any) (any, error)) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := p(in)
		if err != nil {
			return nil, err
		}
		converted, cause := f(value)
		if cause != nil {
			in.pos = start
			return nil, tomlExternal(cause.Error())
		}
		return converted, nil
	}
}

// tpRecognize is `.recognize()`: the text the parser consumed.
func tpRecognize(p tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		if _, err := p(in); err != nil {
			return nil, err
		}
		return in.text[start:in.pos], nil
	}
}

// tpRepeat is `repeat(0..)` for minimum 0 and `repeat(1..)` for minimum 1.
func tpRepeat(minimum int, p tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		var accumulated []any
		if minimum == 1 {
			value, err := p(in)
			if err != nil {
				return nil, err
			}
			accumulated = append(accumulated, value)
		}
		for {
			start := in.pos
			value, err := p(in)
			if err != nil {
				if err.cut {
					return nil, err
				}
				in.pos = start
				return accumulated, nil
			}
			if in.pos == start {
				// winnow's "`repeat` parsers must always consume" assertion.
				return nil, tomlBacktrack()
			}
			accumulated = append(accumulated, value)
		}
	}
}

// tpSeparated is `separated0` for minimum 0 and `separated1` for 1.
func tpSeparated(minimum int, p, separator tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		var accumulated []any
		start := in.pos
		value, err := p(in)
		if err != nil {
			if minimum == 0 && !err.cut {
				in.pos = start
				return accumulated, nil
			}
			return nil, err
		}
		accumulated = append(accumulated, value)
		for {
			start := in.pos
			_, err := separator(in)
			if err != nil {
				if err.cut {
					return nil, err
				}
				in.pos = start
				return accumulated, nil
			}
			if in.pos == start {
				return nil, tomlBacktrack()
			}
			value, err := p(in)
			if err != nil {
				if err.cut {
					return nil, err
				}
				in.pos = start
				return accumulated, nil
			}
			accumulated = append(accumulated, value)
		}
	}
}

// tpAndThen is `.and_then`: the second step reads the text the first
// consumed, on its own; its failure puts the input back before the first.
func tpAndThen(outer tomlParser, inner func(text string) *tomlPErr) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := outer(in)
		if err != nil {
			return nil, err
		}
		if err := inner(value.(string)); err != nil {
			in.pos = start
			return nil, err
		}
		return value, nil
	}
}

// tpDispatch is `dispatch!`: the arm chosen by the selector's output.
func tpDispatch(selector tomlParser, arm func(selected any) tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		selected, err := selector(in)
		if err != nil {
			return nil, err
		}
		return arm(selected)(in)
	}
}

// ---- trivia.rs ----

var (
	tomlWS      = tpTakeWhile(0, -1, tomlIsWSChar)
	tomlNewline = tpAlt(tpOneOf(tomlIsByte('\n')), tpSeq(tpOneOf(tomlIsByte('\r')), tpOneOf(tomlIsByte('\n'))))
	tomlComment = tpRecognize(tpSeq(tpOneOf(tomlIsByte('#')), tpTakeWhile(0, -1, tomlIsNonEOL)))
	// ws-newline = *( wschar / newline )
	tomlWSNewline = tpRecognize(tpRepeat(0, tpAlt(tomlNewline, tpTakeWhile(1, -1, tomlIsWSChar))))
	// ws-newlines = newline *( wschar / newline )
	tomlWSNewlines = tpRecognize(tpSeq(tomlNewline, tomlWSNewline))
	// ws-comment-newline = *( ws-newline-nonempty / comment )
	tomlWSCommentNewline = tpRecognize(tpRepeat(0, tpAlt(
		tpRepeat(1, tpAlt(tpTakeWhile(1, -1, tomlIsWSChar), tomlNewline)),
		tomlComment,
	)))
	tomlLineEnding = tpAlt(tomlNewline, tpEOF)
	// line-trailing = ws [comment] line-ending
	tomlLineTrailing = tpTerminated(tpSeq(tomlWS, tpOpt(tomlComment)), tomlLineEnding)
)

// ---- errors.rs ----

// tomlTranslatePosition is `translate_position`: the zero-based line and
// column (in characters) of a byte offset.
func tomlTranslatePosition(input string, index int) (line, column int) {
	if input == "" {
		return 0, index
	}
	safeIndex := min(index, len(input)-1)
	columnOffset := index - safeIndex
	index = safeIndex
	lineStart := strings.LastIndexByte(input[:index], '\n') + 1
	line = strings.Count(input[:lineStart], "\n")
	lineText := input[lineStart : index+1]
	if utf8.ValidString(lineText) {
		column = utf8.RuneCountInString(lineText) - 1
	} else {
		column = index - lineStart
	}
	return line, column + columnOffset
}

// tomlRenderError is `TomlError`'s Display for a document and the byte the
// parser stopped at: the position, the source line, a caret, and the message.
func tomlRenderError(text string, offset int, message string) string {
	line, column := tomlTranslatePosition(text, offset)
	lineNumber := line + 1
	gutter := len(strconv.Itoa(lineNumber))
	lines := strings.Split(text, "\n")
	content := ""
	if line < len(lines) {
		content = lines[line]
	}
	var out strings.Builder
	fmt.Fprintf(&out, "TOML parse error at line %d, column %d\n", lineNumber, column+1)
	out.WriteString(strings.Repeat(" ", gutter+1) + "|\n")
	fmt.Fprintf(&out, "%d | %s\n", lineNumber, content)
	out.WriteString(strings.Repeat(" ", gutter+1) + "|" + strings.Repeat(" ", column+1) + "^\n")
	out.WriteString(message + "\n")
	return out.String()
}

// tomlUTF8Error is the `Utf8Error` Display of the first invalid sequence in
// text, which a Rust `&str` can never hold; toml's tests report it for a
// fixture that is not UTF-8.
func tomlUTF8Error(text string) string {
	continuation := func(b byte) bool { return b >= 0x80 && b <= 0xbf }
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		if r != utf8.RuneError || width != 1 {
			i += width
			continue
		}
		// Rust's `error_len`: how many bytes the invalid sequence covers, or
		// none when the text ends inside a sequence that so far is valid.
		first := text[i]
		at := func(offset int) (byte, bool) {
			if i+offset >= len(text) {
				return 0, false
			}
			return text[i+offset], true
		}
		length := 1
		incomplete := false
		switch {
		case first >= 0xc2 && first <= 0xdf:
			_, ok := at(1)
			incomplete = !ok
		case first >= 0xe0 && first <= 0xef:
			second, ok := at(1)
			if !ok {
				incomplete = true
				break
			}
			validSecond := continuation(second)
			switch first {
			case 0xe0:
				validSecond = second >= 0xa0 && second <= 0xbf
			case 0xed:
				validSecond = second >= 0x80 && second <= 0x9f
			}
			if !validSecond {
				break
			}
			third, ok := at(2)
			if !ok {
				incomplete = true
			} else if !continuation(third) {
				length = 2
			}
		case first >= 0xf0 && first <= 0xf4:
			second, ok := at(1)
			if !ok {
				incomplete = true
				break
			}
			validSecond := continuation(second)
			switch first {
			case 0xf0:
				validSecond = second >= 0x90 && second <= 0xbf
			case 0xf4:
				validSecond = second >= 0x80 && second <= 0x8f
			}
			if !validSecond {
				break
			}
			third, ok := at(2)
			if !ok {
				incomplete = true
				break
			}
			if !continuation(third) {
				length = 2
				break
			}
			fourth, ok := at(3)
			if !ok {
				incomplete = true
			} else if !continuation(fourth) {
				length = 3
			}
		}
		if incomplete {
			return fmt.Sprintf("incomplete utf-8 byte sequence from index %d", i)
		}
		return fmt.Sprintf("invalid utf-8 sequence of %d bytes from index %d", length, i)
	}
	return ""
}

// rustTOMLParse parses text as toml_edit 0.20.2's `Document::from_str` does
// and returns what `toml::de::Error` displays for a document it refuses,
// with the byte offset the error points at (`span().start`). refused is
// false when the grammar accepts the document. A text that is not UTF-8
// cannot reach toml; its report is the UTF-8 error, with offset -1.
func rustTOMLParse(text string) (message string, offset int, refused bool) {
	if !utf8.ValidString(text) {
		return tomlUTF8Error(text), -1, true
	}
	state := newTOMLParseState()
	in := &tomlInput{text: text}
	_, err := tomlDocument(state)(in)
	if err == nil {
		if cause := state.finalizeTable(); cause != nil {
			err = tomlExternal(cause.Error())
		}
	}
	if err == nil {
		_, err = tpEOF(in)
	}
	if err == nil {
		return "", 0, false
	}
	return tomlRenderError(text, in.pos, err.display()), in.pos, true
}

// TOMLDocumentError is the error for a document the Go decoder refused
// (refused is its error): what toml 0.8.2 prints for the same text, and the
// byte it points at (TOMLErrorOffset). BurntSushi/toml decides whether a
// document is valid; this only runs after it said no. When the toml_edit
// grammar accepts the text, the two parsers disagree, and the error says so
// and quotes the decoder's message, so the gap is found and not hidden behind
// the decoder's own wording.
func TOMLDocumentError(text string, refused error) error {
	message, offset, found := rustTOMLParse(text)
	switch {
	case !found:
		start := -1
		var parseError toml.ParseError
		if errors.As(refused, &parseError) {
			start = parseError.Position.Start
		}
		return &tomlDocumentError{
			message: fmt.Sprintf("TOML parse error: the TOML parsers disagree: BurntSushi/toml refused the document "+
				"with %q, but toml_edit 0.20.2's grammar accepts it", refused.Error()),
			start: start,
		}
	case offset < 0:
		return &tomlDocumentError{message: "TOML parse error: " + message, start: -1}
	}
	return &tomlDocumentError{message: message, start: offset}
}
