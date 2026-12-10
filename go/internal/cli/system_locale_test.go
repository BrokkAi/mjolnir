package cli

import (
	"slices"
	"testing"
)

// `defaults read -g AppleLanguages` quotes a tag with a hyphen and leaves a
// bare one as it is.
func TestAppleLanguagesAreReadFromWhatDefaultsPrints(t *testing.T) {
	output := "(\n    \"fr-FR\",\n    en,\n    \"pt-BR\",\n    \"zh-Hans-CN\"\n)\n"
	want := []string{"fr-FR", "en", "pt-BR", "zh-Hans-CN"}
	if got := parseAppleLanguages(output); !slices.Equal(got, want) {
		t.Fatalf("languages %q, want %q", got, want)
	}
	if got := parseAppleLanguages("The domain/default pair of (kCFPreferencesAnyApplication, AppleLanguages) does not exist\n"); got != nil {
		t.Fatalf("languages %q from an error", got)
	}
}
