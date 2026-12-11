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

// The help text is chosen before the arguments are parsed, so the instance
// they name is found by looking, in any of the forms the option takes.
func TestTheInstanceNamedOnTheCommandLineIsFoundBeforeItIsParsed(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
		ok   bool
	}{
		{[]string{"--instance", "dev", "--help"}, "dev", true},
		{[]string{"sessions", "-i", "dev"}, "dev", true},
		{[]string{"--instance=dev", "sessions"}, "dev", true},
		{[]string{"prompt", "--", "--instance", "x"}, "", false},
		{[]string{"sessions", "--instance"}, "", false},
		{nil, "", false},
	} {
		got, ok := instanceInArguments(test.args)
		if got != test.want || ok != test.ok {
			t.Errorf("%q: instance %q (%v), want %q (%v)", test.args, got, ok, test.want, test.ok)
		}
	}
}
