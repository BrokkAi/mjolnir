package l10n

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/text/language"
)

// Pseudo is a language for tests that is not a language: every message of the
// source, marked so that none can be mistaken for English, accented, and about
// 30% longer. A screen drawn in it shows at a glance which text bypassed the
// catalog (it is plain English among marked text) and which layouts break on
// longer words.
//
// It is never listed by Languages and no configuration file can name it; a
// test selects it with Configure(string(Pseudo)) or For(Pseudo). The tag is
// the one Android and others use for an accented pseudo-locale.
const Pseudo Language = "en-XA"

// pseudoCatalog is the pseudo-language, built from catalogs/source.json.
var pseudoCatalog = sync.OnceValue(func() *catalog {
	data, err := catalogFiles.ReadFile("catalogs/" + sourceFile)
	if err != nil {
		panic(fmt.Sprintf("l10n: %s: %v", sourceFile, err))
	}
	var source struct {
		Messages map[string]pseudoSource            `json:"messages"`
		Contexts map[string]map[string]pseudoSource `json:"contexts"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		panic(fmt.Sprintf("l10n: %s: %v", sourceFile, err))
	}
	pseudo := &catalog{
		language: Pseudo,
		tag:      language.English,
		name:     "Pseudo",
		messages: map[Text]string{},
		forms:    map[Text][pluralForms]string{},
	}
	add := func(key string, message pseudoSource) {
		_, bare, _ := strings.Cut(key, contextSeparator)
		if bare == "" {
			bare = key
		}
		if message.Other == "" {
			pseudo.messages[Text(key)] = pseudoText(bare)
			return
		}
		var forms [pluralForms]string
		forms[pluralIndex("one")] = pseudoText(bare)
		forms[pluralIndex("other")] = pseudoText(message.Other)
		pseudo.forms[Text(key)] = forms
	}
	for key, message := range source.Messages {
		add(key, message)
	}
	for context, messages := range source.Contexts {
		for key, message := range messages {
			add(context+contextSeparator+key, message)
		}
	}
	return pseudo
})

// pseudoSource is one message of source.json: where it is used, and for a
// counted message its plural (the key is its singular).
type pseudoSource struct {
	Other string `json:"other"`
}

func pluralIndex(name string) int {
	for index, candidate := range pluralNames {
		if candidate == name {
			return index
		}
	}
	panic("l10n: no plural category " + name)
}

// formatDirective matches a Go format directive, which pseudoText leaves alone.
var formatDirective = regexp.MustCompile(`%(\[\d+\])?[-+# 0]*(\*|\d+)?(\.(\*|\d+))?(\[\d+\])?[a-zA-Z%]`)

// pseudoAccents maps a letter to a look-alike with a mark.
var pseudoAccents = strings.NewReplacer(
	"a", "á", "b", "ƀ", "c", "ç", "d", "ð", "e", "é", "f", "ƒ", "g", "ĝ", "h", "ĥ",
	"i", "í", "j", "ĵ", "k", "ķ", "l", "ĺ", "n", "ñ", "o", "ó", "p", "þ", "r", "ŕ",
	"s", "š", "t", "ţ", "u", "ú", "w", "ŵ", "y", "ý", "z", "ž",
	"A", "Á", "B", "Ɓ", "C", "Ç", "D", "Ð", "E", "É", "G", "Ĝ", "H", "Ĥ", "I", "Í",
	"J", "Ĵ", "K", "Ķ", "L", "Ĺ", "N", "Ñ", "O", "Ó", "P", "Þ", "R", "Ŕ", "S", "Š",
	"T", "Ţ", "U", "Ú", "W", "Ŵ", "Y", "Ý", "Z", "Ž",
)

// pseudoText marks a message: its words accented, a tail of tildes that
// lengthens it by about 30%, brackets around the whole, and its edge spaces,
// format directives and escapes untouched. Every character it adds is one
// cell wide.
func pseudoText(message string) string {
	body := strings.TrimSpace(message)
	if body == "" {
		return message
	}
	start := strings.Index(message, body)
	lead, trail := message[:start], message[start+len(body):]
	// A message that wraps an error ends with ": %w" in every language
	// (core.ErrorChain cuts the chain there), so the marks go before it.
	wrapped := strings.HasSuffix(body, ": %w")
	if wrapped {
		body = strings.TrimSuffix(body, ": %w")
	}

	var out strings.Builder
	letters := 0
	last := 0
	for _, span := range formatDirective.FindAllStringIndex(body, -1) {
		out.WriteString(pseudoAccents.Replace(body[last:span[0]]))
		out.WriteString(body[span[0]:span[1]])
		last = span[1]
	}
	out.WriteString(pseudoAccents.Replace(body[last:]))
	for _, r := range body {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			letters++
		}
	}
	padding := (letters*3 + 9) / 10
	if padding > 0 {
		out.WriteByte(' ')
		out.WriteString(strings.Repeat("~", padding))
	}
	marked := lead + "[" + out.String() + "]"
	if wrapped {
		marked += ": %w"
	}
	return marked + trail
}
