// Package l10n shows Mjolnir's interface text in the user's language.
//
// The English text in the source is the lookup key. Text is the type of such
// a message, and every compile-time constant of that type is an entry of
// catalogs/source.json and of each language's catalog; go/scripts/l10ncheck
// keeps the three in step and rejects a Text built from anything but a
// constant. So a string is either in the catalogs or cannot be passed to T.
//
// English needs no catalog: T returns its argument. That is also what a test
// sees, because the language comes from the environment only when the mj
// process calls UseEnvironment.
package l10n

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
)

// Text is an English message shown to a person, or a format string for one.
type Text string

// contextSeparator joins a context and a message into one catalog key, as
// gettext does; a catalog file writes such a message under "contexts".
const contextSeparator = "\x04"

// Localizer translates into one language. The package functions translate
// into the process's active language, which is right for anything this
// process draws for its own user. Code that draws for someone else — the
// daemon rendering a browser's settings page — takes a Localizer for that
// person's language instead, so no request changes another's language.
type Localizer struct {
	// catalog is nil for English.
	catalog *catalog
}

// Current is the translator of the process's active language.
func Current() Localizer { return Localizer{catalog: active.Load()} }

// For is the translator of a language; one without a catalog is English.
func For(language Language) Localizer {
	if language == Pseudo {
		return Localizer{catalog: pseudoCatalog()}
	}
	for _, catalog := range catalogs() {
		if catalog.language == language {
			return Localizer{catalog: catalog}
		}
	}
	return Localizer{}
}

// Language is the language l translates into.
func (l Localizer) Language() Language {
	if l.catalog == nil {
		return English
	}
	return l.catalog.language
}

// T is message in l's language.
func (l Localizer) T(message Text) string {
	if l.catalog != nil {
		if text := l.catalog.messages[message]; text != "" {
			return text
		}
	}
	return string(message)
}

// Tc is message in l's language, as it reads in context. A context tells
// apart two uses of the same English that another language words
// differently: "None" for a policy and for a list of files may need two
// genders. The context is never shown.
func (l Localizer) Tc(context string, message Text) string {
	if l.catalog != nil {
		if text := l.catalog.messages[Text(context+contextSeparator+string(message))]; text != "" {
			return text
		}
	}
	return string(message)
}

// F formats args with format in l's language.
func (l Localizer) F(format Text, args ...any) string {
	return fmt.Sprintf(l.T(format), args...)
}

// Errorf is fmt.Errorf with the format in l's language: a %w still wraps its
// error, so the sentence a person reads at the top of a chain is translated
// and what it wraps stays whatever it was.
func (l Localizer) Errorf(format Text, args ...any) error {
	return fmt.Errorf(l.T(format), args...)
}

// Fc formats args with format in l's language, as it reads in context.
func (l Localizer) Fc(context string, format Text, args ...any) string {
	return fmt.Sprintf(l.Tc(context, format), args...)
}

// Count formats args with the form of a message that agrees with n: one for
// English's singular, other for its plural, and in another language whichever
// of its plural forms n takes. n is not formatted unless it is also in args.
func (l Localizer) Count(n int64, one, other Text, args ...any) string {
	if n < 0 {
		n = -n
	}
	form := string(other)
	if n == 1 {
		form = string(one)
	}
	if l.catalog != nil {
		forms := l.catalog.forms[one]
		if translated := forms[pluralForm(l.catalog.tag, uint64(n))]; translated != "" {
			form = translated
		} else if translated := forms[plural.Other]; translated != "" {
			form = translated
		}
	}
	return fmt.Sprintf(form, args...)
}

// T is message in the active language.
func T(message Text) string { return Current().T(message) }

// T is the message in the active language. It is for a message held in a
// table, which must be translated where it is drawn: the table outlives a
// change of language.
func (message Text) T() string { return T(message) }

// Tc is message in the active language, as it reads in context (see
// Localizer.Tc).
func Tc(context string, message Text) string { return Current().Tc(context, message) }

// F formats args with format in the active language.
func F(format Text, args ...any) string { return Current().F(format, args...) }

// Errorf is fmt.Errorf with the format in the active language (see
// Localizer.Errorf).
func Errorf(format Text, args ...any) error { return Current().Errorf(format, args...) }

// Fc formats args with format in the active language, as it reads in
// context.
func Fc(context string, format Text, args ...any) string {
	return Current().Fc(context, format, args...)
}

type integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// Count is Localizer.Count in the active language, for any integer type.
func Count[N integer](n N, one, other Text, args ...any) string {
	// A count past the range of int64 takes the plural form of the largest
	// int64, which every language's rules treat as they treat n.
	count := int64(n)
	if n > 0 && count < 0 {
		count = 1<<63 - 1
	}
	return Current().Count(count, one, other, args...)
}

// pluralForm is the CLDR plural category a whole number takes in a language.
func pluralForm(tag language.Tag, n uint64) plural.Form {
	// The rules read at most the last digits of a large number, and
	// MatchPlural takes an int.
	const keep = 100_000_000
	if n >= keep {
		n = keep + n%keep
	}
	return plural.Cardinal.MatchPlural(tag, int(n), 0, 0, 0, 0)
}

// Language is a language the interface can be shown in, as a BCP 47 tag.
type Language string

// English is the language of the source, and of every message a catalog
// does not have.
const English Language = "en"

// Auto is the configuration value that follows the environment.
const Auto = "auto"

// Languages is English and then every language with a catalog, in tag order.
func Languages() []Language {
	all := []Language{English}
	for _, catalog := range catalogs() {
		all = append(all, catalog.language)
	}
	return all
}

// Name is the language's name in that language, as a person looking for
// their own language reads it.
func (l Language) Name() string {
	if l == English {
		return "English"
	}
	for _, catalog := range catalogs() {
		if catalog.language == l {
			return catalog.name
		}
	}
	return string(l)
}

// detected is the languages Auto may choose. A language joins when its
// translation covers the terminal interface; before that only naming it in
// the configuration selects it, so nobody is handed a partly translated
// interface for having a matching locale.
var detected = []Language{"fr", "es", "pt-BR"}

// The process's language is decided here and nowhere else, from two facts:
// what the configuration asks for and what the environment prefers.
var state struct {
	sync.Mutex
	choice string
	// environment is the locales the environment prefers, best first. It is
	// empty until the process calls UseEnvironment, which a test never does.
	environment []string
	// environmentSet is whether the environment names a locale at all (even
	// the C locale, which asks for no translation). When it does not, the
	// system's own settings are asked.
	environmentSet bool
	// system is the languages the operating system prefers, best first.
	system []string
}

// active is the catalog T reads; nil is English.
var active atomic.Pointer[catalog]

// UseEnvironment records the language the process's environment prefers. The
// mj process calls it once at startup.
//
// It reads what gettext reads, in its order: LANGUAGE (a colon-separated
// list, ignored in the C locale), then the first set of LC_ALL, LC_MESSAGES
// and LANG.
func UseEnvironment(getenv func(string) string) {
	locale := ""
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := getenv(name); value != "" {
			locale = value
			break
		}
	}
	var preferred []string
	if locale != "" && locale != "C" && locale != "POSIX" && !strings.HasPrefix(locale, "C.") {
		for _, name := range strings.Split(getenv("LANGUAGE"), ":") {
			if name != "" {
				preferred = append(preferred, name)
			}
		}
		preferred = append(preferred, locale)
	}
	state.Lock()
	defer state.Unlock()
	state.environment = preferred
	state.environmentSet = locale != "" || getenv("LANGUAGE") != ""
	apply()
}

// UseSystem makes the languages the operating system's settings prefer count
// when the environment names no locale at all: a program started from a
// launcher or a service has no LANG, and the system still knows the person's
// language. find is called only then, because asking the system may cost a
// process. The mj process calls it once at startup, after UseEnvironment.
func UseSystem(find func() []string) {
	state.Lock()
	defer state.Unlock()
	if state.environmentSet {
		return
	}
	state.system = find()
	apply()
}

// Configure sets what the configuration asks for: Auto (or nothing), or a
// language's tag. A tag with no catalog shows English.
func Configure(choice string) {
	state.Lock()
	defer state.Unlock()
	if state.choice == choice {
		return
	}
	state.choice = choice
	apply()
}

// Active is the language T answers in.
func Active() Language {
	if catalog := active.Load(); catalog != nil {
		return catalog.language
	}
	return English
}

// apply decides the active language. The caller holds state.
func apply() {
	chosen := Language(state.choice)
	if state.choice == "" || state.choice == Auto {
		locales := state.environment
		if !state.environmentSet {
			locales = state.system
		}
		chosen = fromEnvironment(locales)
	}
	active.Store(For(chosen).catalog)
}

// fromEnvironment is the first locale the environment prefers that one of
// the detected languages serves. A locale of another region of the same
// language counts (`pt_PT` for `pt-BR`); a locale Mjolnir has nothing for is
// passed over, and English is the answer when none is left.
func fromEnvironment(locales []string) Language {
	offered := []language.Tag{language.English}
	for _, candidate := range detected {
		offered = append(offered, language.MustParse(string(candidate)))
	}
	matcher := language.NewMatcher(offered)
	for _, locale := range locales {
		// `fr_FR.UTF-8@euro` names the language before the codeset.
		name, _, _ := strings.Cut(locale, ".")
		name, _, _ = strings.Cut(name, "@")
		tag, err := language.Parse(strings.ReplaceAll(name, "_", "-"))
		if err != nil {
			continue
		}
		if _, index, confidence := matcher.Match(tag); confidence != language.No {
			if index == 0 {
				return English
			}
			return detected[index-1]
		}
	}
	return English
}

// FromAcceptLanguage is the language that best serves an Accept-Language
// header, or a bare tag such as `fr`: one of the languages with a catalog, or
// English when none fits or the header is empty or malformed. It is how the
// daemon, which serves clients of several languages at once, learns which
// one a request is in.
func FromAcceptLanguage(header string) Language {
	tags, _, err := language.ParseAcceptLanguage(header)
	if err != nil || len(tags) == 0 {
		return English
	}
	offered := []language.Tag{language.English}
	all := catalogs()
	for _, catalog := range all {
		offered = append(offered, catalog.tag)
	}
	_, index, confidence := language.NewMatcher(offered).Match(tags...)
	if confidence == language.No || index == 0 {
		return English
	}
	return all[index-1].language
}
