package l10n

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"sort"
	"strings"
	"sync"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
)

// The catalogs: source.json lists every message in the source, and each
// other file is one language's translations of exactly those messages.
//
//go:embed catalogs/*.json
var catalogFiles embed.FS

// sourceFile is the list of messages, which is not a language.
const sourceFile = "source.json"

// catalog is one language's translations.
type catalog struct {
	language Language
	tag      language.Tag
	name     string
	messages map[Text]string
	// forms is the plural forms of each counted message, by its singular.
	forms map[Text][pluralForms]string
}

// pluralForms is how many CLDR plural categories there are.
const pluralForms = int(plural.Many) + 1

// pluralNames is the name a catalog gives each category.
var pluralNames = [pluralForms]string{
	plural.Other: "other",
	plural.Zero:  "zero",
	plural.One:   "one",
	plural.Two:   "two",
	plural.Few:   "few",
	plural.Many:  "many",
}

// catalogFile is a catalog as it is stored. A message's value is its
// translation, or for a counted message an object of plural category to
// translation.
//
// A message used in a context (Tc) is written under "contexts", by context
// and then by message.
type catalogFile struct {
	Language string                                `json:"language"`
	Name     string                                `json:"name"`
	Messages map[string]json.RawMessage            `json:"messages"`
	Contexts map[string]map[string]json.RawMessage `json:"contexts"`
}

// catalogs is every language's catalog, in tag order. The files are part of
// the build, so one that does not parse is a defect in the build and panics.
var catalogs = sync.OnceValue(func() []*catalog {
	entries, err := fs.ReadDir(catalogFiles, "catalogs")
	if err != nil {
		panic(fmt.Sprintf("l10n: the embedded catalogs are unreadable: %v", err))
	}
	var all []*catalog
	for _, entry := range entries {
		if entry.Name() == sourceFile {
			continue
		}
		data, err := catalogFiles.ReadFile("catalogs/" + entry.Name())
		if err != nil {
			panic(fmt.Sprintf("l10n: %s: %v", entry.Name(), err))
		}
		parsed, err := parseCatalog(data)
		if err != nil {
			panic(fmt.Sprintf("l10n: %s: %v", entry.Name(), err))
		}
		if string(parsed.language)+".json" != entry.Name() {
			panic(fmt.Sprintf("l10n: %s holds the language %q", entry.Name(), parsed.language))
		}
		all = append(all, parsed)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].language < all[j].language })
	return all
})

func parseCatalog(data []byte) (*catalog, error) {
	var file catalogFile
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	tag, err := language.Parse(file.Language)
	if err != nil {
		return nil, fmt.Errorf("language %q: %w", file.Language, err)
	}
	if strings.TrimSpace(file.Name) == "" {
		return nil, fmt.Errorf("language %q has no name", file.Language)
	}
	parsed := &catalog{
		language: Language(file.Language),
		tag:      tag,
		name:     file.Name,
		messages: make(map[Text]string, len(file.Messages)),
		forms:    map[Text][pluralForms]string{},
	}
	entries := maps.Clone(file.Messages)
	if entries == nil {
		entries = map[string]json.RawMessage{}
	}
	for context, messages := range file.Contexts {
		for message, raw := range messages {
			entries[context+contextSeparator+message] = raw
		}
	}
	for key, raw := range entries {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			parsed.messages[Text(key)] = text
			continue
		}
		var named map[string]string
		if err := json.Unmarshal(raw, &named); err != nil {
			return nil, fmt.Errorf("message %q is neither a translation nor its plural forms", key)
		}
		var forms [pluralForms]string
		for name, text := range named {
			form := -1
			for candidate, candidateName := range pluralNames {
				if candidateName == name {
					form = candidate
				}
			}
			if form < 0 {
				return nil, fmt.Errorf("message %q has the unknown plural category %q", key, name)
			}
			forms[form] = text
		}
		parsed.forms[Text(key)] = forms
	}
	return parsed, nil
}
