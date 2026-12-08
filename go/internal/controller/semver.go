// Go-only: the semantic version Rust's `semver` crate parses, orders and
// prints, as `controller/update.rs` uses it (`semver::Version`). Go's standard
// library has no semantic versions, and the repository has no Go module for
// them: golang.org/x/mod/semver wants a `v` prefix, accepts shorthand such as
// `1.2`, and words its errors differently, where the startup notice shows
// the crate's own message.

package controller

import (
	"cmp"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// semverVersion is `semver::Version`: three numbers, a pre-release and build
// metadata.
type semverVersion struct {
	major, minor, patch uint64
	pre, build          string
}

// semverPosition is where the crate's parser stands when it fails.
type semverPosition string

const (
	semverMajor semverPosition = "major version number"
	semverMinor semverPosition = "minor version number"
	semverPatch semverPosition = "patch version number"
	semverPre   semverPosition = "pre-release identifier"
	semverBuild semverPosition = "build metadata"
)

// semverQuotedChar is the crate's `QuotedChar`: `{:?}` of the character,
// except that NUL is written `'\0'`.
func semverQuotedChar(c rune) string {
	if c == 0 {
		return `'\0'`
	}
	text := core.RustDebugString(string(c))
	text = strings.TrimSuffix(strings.TrimPrefix(text, `"`), `"`)
	if text == `\"` {
		text = `"`
	}
	if text == "'" {
		text = `\'`
	}
	return "'" + text + "'"
}

func semverUnexpectedEnd(pos semverPosition) error {
	return fmt.Errorf("unexpected end of input while parsing %s", pos)
}

func semverUnexpectedChar(pos semverPosition, input string) error {
	if input == "" {
		return semverUnexpectedEnd(pos)
	}
	c, _ := utf8.DecodeRuneInString(input)
	return fmt.Errorf("unexpected character %s while parsing %s", semverQuotedChar(c), pos)
}

func semverUnexpectedCharAfter(pos semverPosition, input string) error {
	c, _ := utf8.DecodeRuneInString(input)
	return fmt.Errorf("unexpected character %s after %s", semverQuotedChar(c), pos)
}

// semverParse is `Version::parse`: exactly `MAJOR.MINOR.PATCH`, without
// leading zeros, then an optional `-pre-release` and `+build`, and nothing
// else.
func semverParse(text string) (semverVersion, error) {
	var version semverVersion
	if text == "" {
		return version, fmt.Errorf("empty string, expected a semver version")
	}
	pos := semverMajor
	var err error
	if version.major, text, err = semverNumeric(text, pos); err != nil {
		return version, err
	}
	if text, err = semverDot(text, pos); err != nil {
		return version, err
	}
	pos = semverMinor
	if version.minor, text, err = semverNumeric(text, pos); err != nil {
		return version, err
	}
	if text, err = semverDot(text, pos); err != nil {
		return version, err
	}
	pos = semverPatch
	if version.patch, text, err = semverNumeric(text, pos); err != nil {
		return version, err
	}
	if text == "" {
		return version, nil
	}
	if rest, ok := strings.CutPrefix(text, "-"); ok {
		pos = semverPre
		var pre string
		if pre, text, err = semverIdentifier(rest, pos); err != nil {
			return version, err
		}
		if pre == "" {
			return version, fmt.Errorf("empty identifier segment in %s", pos)
		}
		version.pre = pre
	}
	if rest, ok := strings.CutPrefix(text, "+"); ok {
		pos = semverBuild
		var build string
		if build, text, err = semverIdentifier(rest, pos); err != nil {
			return version, err
		}
		if build == "" {
			return version, fmt.Errorf("empty identifier segment in %s", pos)
		}
		version.build = build
	}
	if text != "" {
		return version, semverUnexpectedCharAfter(pos, text)
	}
	return version, nil
}

func semverNumeric(input string, pos semverPosition) (uint64, string, error) {
	var value uint64
	length := 0
	for length < len(input) && input[length] >= '0' && input[length] <= '9' {
		if value == 0 && length > 0 {
			return 0, "", fmt.Errorf("invalid leading zero in %s", pos)
		}
		digit := uint64(input[length] - '0')
		if value > (^uint64(0)-digit)/10 {
			return 0, "", fmt.Errorf("value of %s exceeds u64::MAX", pos)
		}
		value = value*10 + digit
		length++
	}
	if length > 0 {
		return value, input[length:], nil
	}
	return 0, "", semverUnexpectedChar(pos, input)
}

func semverDot(input string, pos semverPosition) (string, error) {
	if rest, ok := strings.CutPrefix(input, "."); ok {
		return rest, nil
	}
	if input != "" {
		return "", semverUnexpectedCharAfter(pos, input)
	}
	return "", semverUnexpectedEnd(pos)
}

// semverIdentifier reads dot-separated identifiers of ASCII letters, digits
// and hyphens; the crate's `identifier`.
func semverIdentifier(input string, pos semverPosition) (string, string, error) {
	accumulated, segment := 0, 0
	segmentHasNondigit := false
	for {
		var boundary byte
		atEnd := accumulated+segment >= len(input)
		if !atEnd {
			boundary = input[accumulated+segment]
		}
		switch {
		case !atEnd && (boundary >= 'A' && boundary <= 'Z' || boundary >= 'a' && boundary <= 'z' || boundary == '-'):
			segment++
			segmentHasNondigit = true
			continue
		case !atEnd && boundary >= '0' && boundary <= '9':
			segment++
			continue
		}
		if segment == 0 {
			if accumulated == 0 && (atEnd || boundary != '.') {
				return "", input, nil
			}
			return "", "", fmt.Errorf("empty identifier segment in %s", pos)
		}
		if pos == semverPre && segment > 1 && !segmentHasNondigit && input[accumulated] == '0' {
			return "", "", fmt.Errorf("invalid leading zero in %s", pos)
		}
		accumulated += segment
		if !atEnd && boundary == '.' {
			accumulated++
			segment = 0
			segmentHasNondigit = false
			continue
		}
		return input[:accumulated], input[accumulated:], nil
	}
}

// String is `Version`'s Display.
func (v semverVersion) String() string {
	text := fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	if v.pre != "" {
		text += "-" + v.pre
	}
	if v.build != "" {
		text += "+" + v.build
	}
	return text
}

// semverCompare is `Version`'s `Ord`: major, minor, patch, then a
// pre-release below its release, then build metadata.
func semverCompare(left, right semverVersion) int {
	if order := cmp.Compare(left.major, right.major); order != 0 {
		return order
	}
	if order := cmp.Compare(left.minor, right.minor); order != 0 {
		return order
	}
	if order := cmp.Compare(left.patch, right.patch); order != 0 {
		return order
	}
	switch {
	case left.pre == right.pre:
	case left.pre == "":
		return 1
	case right.pre == "":
		return -1
	default:
		if order := semverCompareIdentifiers(left.pre, right.pre, false); order != 0 {
			return order
		}
	}
	if left.build == right.build {
		return 0
	}
	if left.build == "" {
		return -1
	}
	if right.build == "" {
		return 1
	}
	return semverCompareIdentifiers(left.build, right.build, true)
}

// semverCompareIdentifiers orders dot-separated identifiers: numeric ones
// numerically and below the others, the others by their bytes, and a shorter
// list that is a prefix of the other first. Build metadata orders numeric
// identifiers that differ only by leading zeros, shortest first.
func semverCompareIdentifiers(left, right string, build bool) int {
	a, b := strings.Split(left, "."), strings.Split(right, ".")
	numeric := func(text string) bool {
		for i := 0; i < len(text); i++ {
			if text[i] < '0' || text[i] > '9' {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		var order int
		switch leftNumeric, rightNumeric := numeric(a[i]), numeric(b[i]); {
		case leftNumeric && rightNumeric && build:
			l, r := strings.TrimLeft(a[i], "0"), strings.TrimLeft(b[i], "0")
			order = cmp.Compare(len(l), len(r))
			if order == 0 {
				order = strings.Compare(l, r)
			}
			if order == 0 {
				order = cmp.Compare(len(a[i]), len(b[i]))
			}
		case leftNumeric && rightNumeric:
			order = cmp.Compare(len(a[i]), len(b[i]))
			if order == 0 {
				order = strings.Compare(a[i], b[i])
			}
		case leftNumeric:
			return -1
		case rightNumeric:
			return 1
		default:
			order = strings.Compare(a[i], b[i])
		}
		if order != 0 {
			return order
		}
	}
	return cmp.Compare(len(a), len(b))
}
