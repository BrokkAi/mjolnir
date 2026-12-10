package cli

import (
	"regexp"
	"strings"
)

// appleLanguage is one entry of the list `defaults read -g AppleLanguages`
// prints, quoted when it has a hyphen: `"fr-FR",` or `en`.
var appleLanguage = regexp.MustCompile(`^\s*"?([A-Za-z]{2,3}(?:-[A-Za-z0-9]+)*)"?,?\s*$`)

// parseAppleLanguages is the language tags of the output of
// `defaults read -g AppleLanguages`, which is a parenthesised list, best
// first:
//
//	(
//	    "fr-FR",
//	    "en-US"
//	)
func parseAppleLanguages(output string) []string {
	var languages []string
	for _, line := range strings.Split(output, "\n") {
		if match := appleLanguage.FindStringSubmatch(line); match != nil {
			languages = append(languages, match[1])
		}
	}
	return languages
}
