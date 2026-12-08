// Port of toml_edit 0.20.2 src/parser/{document,key,table,array,
// inline_table,value,strings,numbers,datetime,state}.rs: the grammar and the
// document state, in the same order and with the same contexts, so that
// toml_error.go's winnow semantics produce the same error. Values are not
// built; a parser returns only what a later rule looks at (a key's text, a
// value's type name).

package core

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

var errTOMLOutOfRange = errors.New("value is out of range")

// ---- numbers.rs ----

var tomlDigit = tpOneOf(tomlIsDigit)

// tomlDigitRun is `*( DIGIT / underscore DIGIT )`.
func tomlDigitRun(digit tomlParser) tomlParser {
	return tpRepeat(0, tpAlt(
		digit,
		tpSeq(tpOneOf(tomlIsByte('_')), tpCtx(tpCut(digit), tomlExpectDescription("digit"))),
	))
}

// tomlRadixInt is hex-int, oct-int and bin-int: the prefix, then the digits,
// which are the output.
func tomlRadixInt(prefix, label string, digit tomlParser) tomlParser {
	return tpCtx(
		tpPreceded(tpTag(prefix), tpRecognize(tpCut(tpSeq(digit, tomlDigitRun(digit))))),
		tomlLabel(label),
	)
}

var (
	tomlHexInt = tomlRadixInt("0x", "hexadecimal integer", tpOneOf(tomlIsHexDigit))
	tomlOctInt = tomlRadixInt("0o", "octal integer", tpOneOf(tomlIsRange('0', '7')))
	tomlBinInt = tomlRadixInt("0b", "binary integer", tpOneOf(tomlIsRange('0', '1')))

	// dec-int = [ minus / plus ] unsigned-dec-int
	tomlDecInt = tpCtx(tpRecognize(tpSeq(
		tpOpt(tpOneOf(tomlIsAnyOf(tomlIsByte('+'), tomlIsByte('-')))),
		tpAlt(
			tpSeq(tpOneOf(tomlIsRange('1', '9')), tomlDigitRun(tomlDigit)),
			tomlDigit,
		),
	)), tomlLabel("integer"))
)

// tomlParseInt is Rust's `i64::from_str_radix`, for a text that holds
// digits and at most a sign: the error is the ParseIntError it displays.
func tomlParseInt(text string, radix int) error {
	if text == "" {
		return errors.New("cannot parse integer from empty string")
	}
	if _, err := strconv.ParseInt(text, radix, 64); err != nil {
		if errors.Is(err, strconv.ErrRange) {
			if strings.HasPrefix(text, "-") {
				return errors.New("number too small to fit in target type")
			}
			return errors.New("number too large to fit in target type")
		}
		return errors.New("invalid digit found in string")
	}
	return nil
}

func tomlParseRadixInt(radix int) func(any) (any, error) {
	return func(digits any) (any, error) {
		return nil, tomlParseInt(strings.ReplaceAll(digits.(string), "_", ""), radix)
	}
}

// tomlInteger is integer: the prefix picks the radix.
func tomlInteger(in *tomlInput) (any, *tomlPErr) {
	return tpDispatch(tpPeek(tpOpt(tpTake(2))), func(selected any) tomlParser {
		prefix := ""
		if some := selected.(*tomlSome); some != nil {
			prefix = some.value.(string)
		}
		switch prefix {
		case "0x":
			return tpCut(tpTryMap(tomlHexInt, tomlParseRadixInt(16)))
		case "0o":
			return tpCut(tpTryMap(tomlOctInt, tomlParseRadixInt(8)))
		case "0b":
			return tpCut(tpTryMap(tomlBinInt, tomlParseRadixInt(2)))
		}
		return tpAndThen(tomlDecInt, func(text string) *tomlPErr {
			if err := tomlParseInt(strings.ReplaceAll(text, "_", ""), 10); err != nil {
				return tomlExternal(err.Error()).asCut()
			}
			return nil
		})
	})(in)
}

var (
	// zero-prefixable-int = DIGIT *( DIGIT / underscore DIGIT )
	tomlZeroPrefixableInt = tpRecognize(tpSeq(tomlDigit, tomlDigitRun(tomlDigit)))
	// frac = decimal-point zero-prefixable-int
	tomlFrac = tpRecognize(tpSeq(
		tpOneOf(tomlIsByte('.')),
		tpCtx(tpCut(tomlZeroPrefixableInt), tomlExpectDescription("digit")),
	))
	// exp = "e" float-exp-part
	tomlExp = tpRecognize(tpSeq(
		tpOneOf(tomlIsAnyOf(tomlIsByte('e'), tomlIsByte('E'))),
		tpOpt(tpOneOf(tomlIsAnyOf(tomlIsByte('+'), tomlIsByte('-')))),
		tpCut(tomlZeroPrefixableInt),
	))
	tomlFloatText = tpRecognize(tpSeq(tomlDecInt, tpAlt(tomlExp, tpSeq(tomlFrac, tpOpt(tomlExp)))))
	tomlInf       = tpTag("inf")
	tomlNaN       = tpTag("nan")
	// special-float = [ minus / plus ] ( inf / nan )
	tomlSpecialFloat = tpSeq(
		tpOpt(tpOneOf(tomlIsAnyOf(tomlIsByte('+'), tomlIsByte('-')))),
		tpAlt(tomlInf, tomlNaN),
	)
	tomlFloatParser = tpCtx(tpAlt(tpAndThen(tomlFloatText, tomlFloatValue), tomlSpecialFloat), tomlLabel("floating-point number"))
	tomlTrue        = tpSeq(tpPeek(tpOneOf(tomlIsByte('t'))), tpCut(tpTag("true")))
	tomlFalse       = tpSeq(tpPeek(tpOneOf(tomlIsByte('f'))), tpCut(tpTag("false")))
)

// tomlFloatValue is `cut_err(rest.try_map(parse::<f64>).verify(!= INFINITY))`
// over the text of a float.
func tomlFloatValue(text string) *tomlPErr {
	value, err := strconv.ParseFloat(strings.ReplaceAll(text, "_", ""), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return tomlExternal("invalid float literal").asCut()
	}
	if math.IsInf(value, 1) {
		return tomlBacktrack().asCut()
	}
	return nil
}

// ---- datetime.rs ----

func tomlTwoDigits(low, high int) tomlParser {
	return tpTryMap(tpTakeWhile(2, 2, tomlIsDigit), func(digits any) (any, error) {
		value, _ := strconv.Atoi(digits.(string))
		if value < low || value > high {
			return nil, errTOMLOutOfRange
		}
		return value, nil
	})
}

var (
	tomlDash = tpOneOf(tomlIsByte('-'))
	// full-date = date-fullyear "-" date-month "-" date-mday
	tomlFullDate = tpSeq(
		tpTakeWhile(4, 4, tomlIsDigit),
		tomlDash,
		tpCut(tpSeq(tomlTwoDigits(1, 12), tomlDash, tomlTwoDigits(1, 31))),
	)
	tomlColon = tpOneOf(tomlIsByte(':'))
	// time-secfrac = "." 1*DIGIT; more digits than a nanosecond holds are
	// cut off and the value always fits, so nothing here can fail.
	tomlSecFrac = tpPreceded(tpOneOf(tomlIsByte('.')), tpTakeWhile(1, -1, tomlIsDigit))
	// partial-time = time-hour ":" time-minute ":" time-second [time-secfrac]
	tomlPartialTime = tpSeq(
		tomlTwoDigits(0, 23),
		tomlColon,
		tpCut(tpSeq(tomlTwoDigits(0, 59), tomlColon, tomlTwoDigits(0, 60), tpOpt(tomlSecFrac))),
	)
	// time-offset = "Z" / time-numoffset. A numeric offset is at most
	// 23:59, inside the range the grammar checks, so that check cannot fail.
	tomlTimeOffset = tpCtx(tpAlt(
		tpOneOf(tomlIsAnyOf(tomlIsByte('Z'), tomlIsByte('z'))),
		tpSeq(
			tpOneOf(tomlIsAnyOf(tomlIsByte('+'), tomlIsByte('-'))),
			tpCut(tpSeq(tomlTwoDigits(0, 23), tomlColon, tomlTwoDigits(0, 59))),
		),
	), tomlLabel("time offset"))
	tomlTimeDelim = tpOneOf(tomlIsAnyOf(tomlIsByte('T'), tomlIsByte('t'), tomlIsByte(' ')))
	tomlDateTime  = tpAlt(
		tpCtx(tpSeq(
			tomlFullDate,
			tpOpt(tpSeq(tomlTimeDelim, tomlPartialTime, tpOpt(tomlTimeOffset))),
		), tomlLabel("date-time")),
		tpCtx(tomlPartialTime, tomlLabel("time")),
	)
)

// ---- strings.rs ----

// tpSuccess is `success`.
func tpSuccess(value any) tomlParser {
	return func(*tomlInput) (any, *tomlPErr) { return value, nil }
}

// tpVerify is `.verify`: a failing check puts the input back.
func tpVerify(p tomlParser, check func(any) bool) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := p(in)
		if err != nil {
			return nil, err
		}
		if !check(value) {
			in.pos = start
			return nil, tomlBacktrack()
		}
		return value, nil
	}
}

// tomlHexEscape is hexescape::<N>: N hexadecimal digits that are a char.
func tomlHexEscape(n int) tomlParser {
	return tpTryMap(
		tpVerify(tpTakeWhile(0, n, tomlIsHexDigit), func(digits any) bool { return len(digits.(string)) == n }),
		func(digits any) (any, error) {
			value, _ := strconv.ParseUint(digits.(string), 16, 32)
			if value >= 0xd800 && value <= 0xdfff || value > 0x10ffff {
				return nil, errTOMLOutOfRange
			}
			return string(rune(value)), nil
		},
	)
}

var tomlEscapeSeqChar = tpDispatch(tpAny, func(selected any) tomlParser {
	switch selected.(byte) {
	case 'b':
		return tpSuccess("\b")
	case 'f':
		return tpSuccess("\f")
	case 'n':
		return tpSuccess("\n")
	case 'r':
		return tpSuccess("\r")
	case 't':
		return tpSuccess("\t")
	case 'u':
		return tpCtx(tpCut(tomlHexEscape(4)), tomlLabel("unicode 4-digit hex code"))
	case 'U':
		return tpCtx(tpCut(tomlHexEscape(8)), tomlLabel("unicode 8-digit hex code"))
	case '\\':
		return tpSuccess("\\")
	case '"':
		return tpSuccess("\"")
	}
	return tpCtx(tpCut(tpFail), tomlLabel("escape sequence"),
		tomlExpectChar('b'), tomlExpectChar('f'), tomlExpectChar('n'), tomlExpectChar('r'),
		tomlExpectChar('t'), tomlExpectChar('u'), tomlExpectChar('U'), tomlExpectChar('\\'),
		tomlExpectChar('"'))
})

var (
	// escaped = escape escape-seq-char
	tomlEscaped = tpPreceded(tpOneOf(tomlIsByte('\\')), tomlEscapeSeqChar)
	// basic-char = basic-unescaped / escaped, a run at a time.
	tomlBasicChars = tpAlt(tpTakeWhile(1, -1, tomlIsBasicChar), tomlEscaped)
)

// tomlBasicStringParser is basic-string; the output is the unescaped text, which a
// key keeps.
func tomlBasicStringParser(in *tomlInput) (any, *tomlPErr) {
	if _, err := tpOneOf(tomlIsByte('"'))(in); err != nil {
		return nil, err
	}
	var value strings.Builder
	for {
		chunk, err := tpOpt(tomlBasicChars)(in)
		if err != nil {
			return nil, err
		}
		some := chunk.(*tomlSome)
		if some == nil {
			break
		}
		value.WriteString(some.value.(string))
	}
	if _, err := tpCtx(tpCut(tpOneOf(tomlIsByte('"'))), tomlLabel("basic string"))(in); err != nil {
		return nil, err
	}
	return value.String(), nil
}

// tomlMultilineQuotes is mlb-quotes and mll-quotes: one or two quotes that
// the terminator follows.
func tomlMultilineQuotes(quote string, terminator tomlParser) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		start := in.pos
		value, err := tpTerminated(tpTag(quote+quote), tpPeek(terminator))(in)
		if err != nil && !err.cut {
			in.pos = start
			return tpTerminated(tpTag(quote), tpPeek(terminator))(in)
		}
		return value, err
	}
}

var (
	tomlMLBEscapedNL = tpRepeat(1, tpSeq(tpOneOf(tomlIsByte('\\')), tomlWS, tomlWSNewlines))
	// mlb-content = mlb-char / newline / mlb-escaped-nl; the order puts
	// `escaped` after the other escape so a bad escape sequence is cut.
	tomlMLBContent = tpAlt(
		tpTakeWhile(1, -1, tomlIsBasicChar),
		tomlMLBEscapedNL,
		tomlEscaped,
		tomlNewline,
	)
)

// tomlMLBasicBody is ml-basic-body.
func tomlMLBasicBody(in *tomlInput) (any, *tomlPErr) {
	content := tpOpt(tomlMLBContent)
	for {
		some, err := content(in)
		if err != nil {
			return nil, err
		}
		if some.(*tomlSome) == nil {
			break
		}
	}
	quotes := tpOpt(tomlMultilineQuotes(`"`, tpNoneOf(tomlIsByte('"'))))
	for {
		some, err := quotes(in)
		if err != nil {
			return nil, err
		}
		if some.(*tomlSome) == nil {
			break
		}
		some, err = content(in)
		if err != nil {
			return nil, err
		}
		if some.(*tomlSome) == nil {
			break
		}
		for {
			some, err := content(in)
			if err != nil {
				return nil, err
			}
			if some.(*tomlSome) == nil {
				break
			}
		}
	}
	return tpOpt(tomlMultilineQuotes(`"`, tpTag(`"""`)))(in)
}

var (
	tomlMLBasicString = tpCtx(tpDelimited(
		tpTag(`"""`),
		tpPreceded(tpOpt(tomlNewline), tpCut(tomlMLBasicBody)),
		tpCut(tpTag(`"""`)),
	), tomlLabel("multiline basic string"))
	// literal-string = apostrophe *literal-char apostrophe
	tomlLiteralString = tpCtx(tpDelimited(
		tpOneOf(tomlIsByte('\'')),
		tpCut(tpTakeWhile(0, -1, tomlIsLiteral)),
		tpCut(tpOneOf(tomlIsByte('\''))),
	), tomlLabel("literal string"))
	tomlMLLContent = tpAlt(tpOneOf(tomlIsLiteral), tomlNewline)
	// ml-literal-body = *mll-content *( mll-quotes 1*mll-content ) [ mll-quotes ]
	tomlMLLiteralBody = tpRecognize(tpSeq(
		tpRepeat(0, tomlMLLContent),
		tpRepeat(0, tpSeq(
			tomlMultilineQuotes("'", tpNoneOf(tomlIsByte('\''))),
			tpRepeat(1, tomlMLLContent),
		)),
		tpOpt(tomlMultilineQuotes("'", tpTag("'''"))),
	))
	tomlMLLiteralString = tpCtx(tpDelimited(
		tpSeq(tpTag("'''"), tpOpt(tomlNewline)),
		tpCut(tomlMLLiteralBody),
		tpCut(tpTag("'''")),
	), tomlLabel("multiline literal string"))
	// string = ml-basic-string / basic-string / ml-literal-string / literal-string
	tomlStringParser = tpAlt(tomlMLBasicString, tomlBasicStringParser, tomlMLLiteralString, tomlLiteralString)
)

// ---- key.rs ----

var (
	// unquoted-key = 1*( ALPHA / DIGIT / %x2D / %x5F )
	tomlUnquotedKey = tpTakeWhile(1, -1, tomlIsUnquoted)
	// simple-key = quoted-key / unquoted-key; the output is the key's text.
	tomlSimpleKey = tpDispatch(tpPeek(tpAny), func(selected any) tomlParser {
		switch selected.(byte) {
		case '"':
			return tomlBasicStringParser
		case '\'':
			return tomlLiteralString
		}
		return tomlUnquotedKey
	})
	tomlKeyPart = tpMap(tpSeq(tomlWS, tomlSimpleKey, tomlWS), func(parts any) any { return parts.([]any)[1] })
	// key = simple-key / dotted-key; the output is the texts of its parts.
	tomlKeyParser = tpTryMap(
		tpCtx(tpSeparated(1, tomlKeyPart, tpOneOf(tomlIsByte('.'))), tomlLabel("key")),
		func(parts any) (any, error) {
			keys := make([]string, 0, len(parts.([]any)))
			for _, part := range parts.([]any) {
				keys = append(keys, part.(string))
			}
			// Inserting the key will require recursion down the line.
			if len(keys) >= tomlRecursionLimit {
				return nil, errTOMLRecursionLimit
			}
			return keys, nil
		},
	)
)

const tomlRecursionLimit = 128

var errTOMLRecursionLimit = errors.New("recursion limit exceeded")

// tomlRecursing is `RecursionCheck::recursing`: one level deeper, or the
// refusal at the limit.
func tomlRecursing(current int) (int, *tomlPErr) {
	current++
	if current < tomlRecursionLimit {
		return current, nil
	}
	return 0, tomlExternal(errTOMLRecursionLimit.Error())
}

// ---- value.rs ----

// tomlValueParser is val: the output is the value's toml_edit type name.
func tomlValueParser(check int) tomlParser {
	quotes := []tomlContext{tomlLabel("string"), tomlExpectChar('"'), tomlExpectChar('\'')}
	return tpDispatch(tpPeek(tpAny), func(selected any) tomlParser {
		switch c := selected.(byte); {
		case c == '"' || c == '\'':
			return tpConst(tomlStringParser, "string")
		case c == '[':
			return tpConst(tomlArray(check), "array")
		case c == '{':
			return tpConst(tomlInlineTable(check), "inline table")
		case c == '+' || c == '-' || tomlIsDigit(c):
			return tpAlt(tpConst(tomlDateTime, "datetime"), tpConst(tomlFloatParser, "float"), tpConst(tomlInteger, "integer"))
		case c == '_':
			// Reported as if it were a number, because it is most likely a typo.
			return tpCtx(tpConst(tomlInteger, "integer"), tomlExpectDescription("leading digit"))
		case c == '.':
			return tpCtx(tpConst(tomlFloatParser, "float"), tomlExpectDescription("leading digit"))
		case c == 't':
			return tpCtx(tpConst(tomlTrue, "boolean"), quotes...)
		case c == 'f':
			return tpCtx(tpConst(tomlFalse, "boolean"), quotes...)
		case c == 'i':
			return tpCtx(tpConst(tomlInf, "float"), quotes...)
		case c == 'n':
			return tpCtx(tpConst(tomlNaN, "float"), quotes...)
		}
		return tpCtx(tpFail, quotes...)
	})
}

// ---- array.rs ----

func tomlArray(check int) tomlParser {
	return tpDelimited(
		tpOneOf(tomlIsByte('[')),
		tpCut(tomlArrayValues(check)),
		tpCtx(tpCut(tpOneOf(tomlIsByte(']'))), tomlLabel("array"), tomlExpectChar(']')),
	)
}

func tomlArrayValues(check int) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		deeper, err := tomlRecursing(check)
		if err != nil {
			return nil, err
		}
		comma := tpOneOf(tomlIsByte(','))
		return tpSeq(
			tpOpt(tpSeq(tpSeparated(1, tomlArrayValue(deeper), comma), tpOpt(comma))),
			tomlWSCommentNewline,
		)(in)
	}
}

func tomlArrayValue(check int) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		return tpSeq(tomlWSCommentNewline, tomlValueParser(check), tomlWSCommentNewline)(in)
	}
}

// ---- inline_table.rs ----

// tomlKeyval is one `key = value` of a document or an inline table: the
// dotted prefix, the last key and the type name of the value.
type tomlKeyval struct {
	path []string
	key  string
	kind string
}

func tomlKeyvalOf(keys []string, kind string) tomlKeyval {
	return tomlKeyval{path: keys[:len(keys)-1], key: keys[len(keys)-1], kind: kind}
}

var tomlEquals = tpCtx(tpOneOf(tomlIsByte('=')), tomlExpectChar('.'), tomlExpectChar('='))

func tomlInlineTable(check int) tomlParser {
	return tpDelimited(
		tpOneOf(tomlIsByte('{')),
		tpCut(tpTryMap(tomlInlineTableKeyvals(check), func(pairs any) (any, error) {
			return nil, tomlTableFromPairs(pairs.([]tomlKeyval))
		})),
		tpCtx(tpCut(tpOneOf(tomlIsByte('}'))), tomlLabel("inline table"), tomlExpectChar('}')),
	)
}

func tomlInlineTableKeyvals(check int) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		deeper, err := tomlRecursing(check)
		if err != nil {
			return nil, err
		}
		parts, err := tpSeq(tpSeparated(0, tomlInlineKeyval(deeper), tpOneOf(tomlIsByte(','))), tomlWS)(in)
		if err != nil {
			return nil, err
		}
		var pairs []tomlKeyval
		for _, pair := range parts.([]any)[0].([]any) {
			pairs = append(pairs, pair.(tomlKeyval))
		}
		return pairs, nil
	}
}

func tomlInlineKeyval(check int) tomlParser {
	return func(in *tomlInput) (any, *tomlPErr) {
		return tpMap(tpSeq(
			tomlKeyParser,
			tpCut(tpSeq(tomlEquals, tpSeq(tomlWS, tomlValueParser(check), tomlWS))),
		), func(parts any) any {
			keyval := parts.([]any)
			value := keyval[1].([]any)[1].([]any)[1].(string)
			return tomlKeyvalOf(keyval[0].([]string), value)
		})(in)
	}
}

// tomlInlineTableValue is an InlineTable as table_from_pairs builds it.
type tomlInlineTableValue struct {
	items    map[string]*tomlInlineTableValue
	kinds    map[string]string
	implicit bool
	dotted   bool
}

func newTOMLInlineTable() *tomlInlineTableValue {
	return &tomlInlineTableValue{items: map[string]*tomlInlineTableValue{}, kinds: map[string]string{}}
}

// tomlTableFromPairs is table_from_pairs: the checks that make an inline
// table's keys valid.
func tomlTableFromPairs(pairs []tomlKeyval) error {
	root := newTOMLInlineTable()
	for _, pair := range pairs {
		table, err := tomlDescendInlinePath(root, pair.path)
		if err != nil {
			return err
		}
		// "Likewise, using dotted keys to redefine tables already defined in
		// [table] form is not allowed"
		if table.dotted == (len(pair.path) == 0) {
			return tomlDuplicateKey(pair.key, nil)
		}
		if _, exists := table.kinds[pair.key]; exists {
			return tomlDuplicateKey(pair.key, nil)
		}
		table.kinds[pair.key] = pair.kind
		if pair.kind == "inline table" {
			table.items[pair.key] = newTOMLInlineTable()
		}
	}
	return nil
}

func tomlDescendInlinePath(table *tomlInlineTableValue, path []string) (*tomlInlineTableValue, error) {
	dotted := len(path) > 0
	for i, key := range path {
		kind, exists := table.kinds[key]
		if !exists {
			child := newTOMLInlineTable()
			child.implicit = dotted
			child.dotted = dotted
			table.kinds[key] = "inline table"
			table.items[key] = child
			kind = "inline table"
		}
		if kind != "inline table" {
			return nil, tomlExtendWrongType(path, i, kind)
		}
		child := table.items[key]
		// Since tables cannot be defined more than once, redefining such
		// tables using a [table] header is not allowed. Likewise, using
		// dotted keys to redefine tables already defined in [table] form is
		// not allowed.
		if dotted && !child.implicit {
			return nil, tomlDuplicateKey(key, nil)
		}
		table = child
	}
	return table, nil
}

// ---- errors.rs: CustomError ----

// tomlDuplicateKey is CustomError::DuplicateKey; a nil table is the form
// without a table.
func tomlDuplicateKey(key string, table []string) error {
	if table == nil {
		return errors.New("duplicate key `" + key + "`")
	}
	if len(table) == 0 {
		return errors.New("duplicate key `" + key + "` in document root")
	}
	return errors.New("duplicate key `" + key + "` in table `" + strings.Join(table, ".") + "`")
}

// tomlExtendWrongType is CustomError::extend_wrong_type.
func tomlExtendWrongType(path []string, i int, actual string) error {
	return errors.New("dotted key `" + strings.Join(path[:i+1], ".") +
		"` attempted to extend non-table type (" + actual + ")")
}

// tomlDuplicateKeyAt is CustomError::duplicate_key: the key at path[i], in
// the table the keys before it name.
func tomlDuplicateKeyAt(path []string, i int) error {
	if i == 0 {
		return tomlDuplicateKey(tomlDisplayRepr(path[i]), []string{})
	}
	return tomlDuplicateKey(tomlDisplayRepr(path[i]), path[:i])
}

// tomlDisplayRepr is `Key::display_repr` of a key the parser has not
// despanned: the key as it is written when it is built, bare when it can be
// and a basic string otherwise (`to_key_repr`).
func tomlDisplayRepr(key string) string {
	bare := key != ""
	for i := 0; i < len(key); i++ {
		if !tomlIsUnquoted(key[i]) {
			bare = false
			break
		}
	}
	if bare {
		return key
	}
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range key {
		switch {
		case r == '\b':
			out.WriteString(`\b`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\f':
			out.WriteString(`\f`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '"':
			out.WriteString(`\"`)
		case r == '\\':
			out.WriteString(`\\`)
		case r <= 0x1f || r == 0x7f:
			out.WriteString(`\u` + strings.ToUpper(strconv.FormatInt(int64(r)+0x10000, 16)[1:]))
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
	return out.String()
}

// ---- state.rs ----

type tomlItemKind int

const (
	tomlItemValue tomlItemKind = iota
	tomlItemTable
	tomlItemArrayOfTables
)

// tomlItem is an `Item`: a value (only its type name is kept), a table or
// an array of tables.
type tomlItem struct {
	kind     tomlItemKind
	typeName string
	table    *tomlDocTable
	array    []*tomlDocTable
}

type tomlDocTable struct {
	items    map[string]*tomlItem
	implicit bool
	dotted   bool
}

func newTOMLTable() *tomlDocTable { return &tomlDocTable{items: map[string]*tomlItem{}} }

// tomlParseState is ParseState: the document so far, and the table the
// parser is filling.
type tomlParseState struct {
	root           *tomlDocTable
	currentTable   *tomlDocTable
	currentIsArray bool
	currentPath    []string
}

func newTOMLParseState() *tomlParseState {
	return &tomlParseState{root: newTOMLTable(), currentTable: newTOMLTable()}
}

// descendPath is ParseState::descend_path.
func (s *tomlParseState) descendPath(table *tomlDocTable, path []string, dotted bool) (*tomlDocTable, error) {
	for i, key := range path {
		entry := table.items[key]
		if entry == nil {
			child := newTOMLTable()
			child.implicit = true
			child.dotted = dotted
			entry = &tomlItem{kind: tomlItemTable, table: child}
			table.items[key] = entry
		}
		switch entry.kind {
		case tomlItemValue:
			return nil, tomlExtendWrongType(path, i, entry.typeName)
		case tomlItemArrayOfTables:
			if len(entry.array) == 0 {
				return nil, errors.New("toml_edit invariant broken: an empty array of tables was descended into")
			}
			table = entry.array[len(entry.array)-1]
		case tomlItemTable:
			// Since tables cannot be defined more than once, redefining such
			// tables using a [table] header is not allowed. Likewise, using
			// dotted keys to redefine tables already defined in [table] form
			// is not allowed.
			if dotted && !entry.table.implicit {
				return nil, tomlDuplicateKey(key, nil)
			}
			table = entry.table
		}
	}
	return table, nil
}

func (s *tomlParseState) onKeyval(keyval tomlKeyval) error {
	table, err := s.descendPath(s.currentTable, keyval.path, true)
	if err != nil {
		return err
	}
	// "Likewise, using dotted keys to redefine tables already defined in
	// [table] form is not allowed"
	if table.dotted == (len(keyval.path) == 0) {
		return tomlDuplicateKey(keyval.key, nil)
	}
	if _, exists := table.items[keyval.key]; exists {
		// "Since tables cannot be defined more than once, redefining such
		// tables using a [table] header is not allowed"
		return tomlDuplicateKey(keyval.key, append([]string{}, s.currentPath...))
	}
	table.items[keyval.key] = &tomlItem{kind: tomlItemValue, typeName: keyval.kind}
	return nil
}

func (s *tomlParseState) startArrayTable(path []string) error {
	// Look up the table on start to ensure the duplicate_key error points to
	// the right line.
	parent, err := s.descendPath(s.root, path[:len(path)-1], false)
	if err != nil {
		return err
	}
	key := path[len(path)-1]
	entry := parent.items[key]
	if entry == nil {
		entry = &tomlItem{kind: tomlItemArrayOfTables}
		parent.items[key] = entry
	}
	if entry.kind != tomlItemArrayOfTables {
		return tomlDuplicateKeyAt(path, len(path)-1)
	}
	s.currentTable.implicit = false
	s.currentTable.dotted = false
	s.currentIsArray = true
	s.currentPath = path
	return nil
}

func (s *tomlParseState) startTable(path []string) error {
	// 1. Look up the table on start to ensure the duplicate_key error points
	// to the right line. 2. Ensure any child tables from an implicit table
	// are preserved.
	parent, err := s.descendPath(s.root, path[:len(path)-1], false)
	if err != nil {
		return err
	}
	key := path[len(path)-1]
	if entry := parent.items[key]; entry != nil {
		delete(parent.items, key)
		if entry.kind != tomlItemTable || !entry.table.implicit || entry.table.dotted {
			// Since tables cannot be defined more than once, redefining such
			// tables using a [table] header is not allowed. Likewise, using
			// dotted keys to redefine tables already defined in [table] form
			// is not allowed.
			return tomlDuplicateKeyAt(path, len(path)-1)
		}
		s.currentTable = entry.table
	}
	s.currentTable.implicit = false
	s.currentTable.dotted = false
	s.currentIsArray = false
	s.currentPath = path
	return nil
}

func (s *tomlParseState) finalizeTable() error {
	table, path := s.currentTable, s.currentPath
	s.currentTable, s.currentPath = newTOMLTable(), nil
	if len(path) == 0 {
		s.root = table
		return nil
	}
	parent, err := s.descendPath(s.root, path[:len(path)-1], false)
	if err != nil {
		return err
	}
	key := path[len(path)-1]
	entry := parent.items[key]
	if s.currentIsArray {
		if entry == nil {
			entry = &tomlItem{kind: tomlItemArrayOfTables}
			parent.items[key] = entry
		}
		if entry.kind != tomlItemArrayOfTables {
			return tomlDuplicateKeyAt(path, len(path)-1)
		}
		entry.array = append(entry.array, table)
		return nil
	}
	if entry == nil {
		parent.items[key] = &tomlItem{kind: tomlItemTable, table: table}
		return nil
	}
	// if [a.b.c] header preceded [a.b]
	if entry.kind == tomlItemTable && entry.table.implicit {
		entry.table = table
		return nil
	}
	return tomlDuplicateKeyAt(path, len(path)-1)
}

func (s *tomlParseState) onStdHeader(path []string) error {
	if err := s.finalizeTable(); err != nil {
		return err
	}
	return s.startTable(path)
}

func (s *tomlParseState) onArrayHeader(path []string) error {
	if err := s.finalizeTable(); err != nil {
		return err
	}
	return s.startArrayTable(path)
}

// ---- table.rs ----

var tomlTrailingAfterHeader = tpCtx(tpCut(tomlLineTrailing), tomlExpectChar('\n'), tomlExpectChar('#'))

func tomlStdTable(state *tomlParseState) tomlParser {
	return tpTryMap(tpSeq(
		tpDelimited(
			tpOneOf(tomlIsByte('[')),
			tpCut(tomlKeyParser),
			tpCtx(tpCut(tpOneOf(tomlIsByte(']'))), tomlExpectChar('.'), tomlExpectString("]")),
		),
		tomlTrailingAfterHeader,
	), func(header any) (any, error) {
		return nil, state.onStdHeader(header.([]any)[0].([]string))
	})
}

func tomlArrayTable(state *tomlParseState) tomlParser {
	return tpTryMap(tpSeq(
		tpDelimited(
			tpTag("[["),
			tpCut(tomlKeyParser),
			tpCtx(tpCut(tpTag("]]")), tomlExpectChar('.'), tomlExpectString("]]")),
		),
		tomlTrailingAfterHeader,
	), func(header any) (any, error) {
		return nil, state.onArrayHeader(header.([]any)[0].([]string))
	})
}

func tomlTableHeader(state *tomlParseState) tomlParser {
	return tpCtx(tpDispatch(tpPeek(tpTake(2)), func(selected any) tomlParser {
		if selected.(string) == "[[" {
			return tomlArrayTable(state)
		}
		return tomlStdTable(state)
	}), tomlLabel("table header"))
}

// ---- document.rs ----

// tomlParseKeyval is parse_keyval.
var tomlParseKeyval = tpMap(tpSeq(
	tomlKeyParser,
	tpCut(tpSeq(
		tomlEquals,
		tpSeq(
			tomlWS,
			tomlValueParser(0),
			tpCtx(tomlLineTrailing, tomlExpectChar('\n'), tomlExpectChar('#')),
		),
	)),
), func(parts any) any {
	keyval := parts.([]any)
	return tomlKeyvalOf(keyval[0].([]string), keyval[1].([]any)[1].([]any)[1].(string))
})

func tomlDocument(state *tomlParseState) tomlParser {
	keyval := tpTryMap(tomlParseKeyval, func(pair any) (any, error) {
		return nil, state.onKeyval(pair.(tomlKeyval))
	})
	return tpSeq(
		// Remove BOM if present.
		tpOpt(tpTag("\xEF\xBB\xBF")),
		tomlWS,
		tpRepeat(0, tpSeq(
			tpDispatch(tpPeek(tpAny), func(selected any) tomlParser {
				switch selected.(byte) {
				case '#':
					return tpCut(tpSeq(tomlComment, tomlLineEnding))
				case '[':
					return tpCut(tomlTableHeader(state))
				case '\n', '\r':
					return tomlNewline
				}
				return tpCut(keyval)
			}),
			tomlWS,
		)),
		tpEOF,
	)
}
