package brokksessionwiki

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeJSONLRejectsEntirelyMalformedInput(t *testing.T) {
	home := t.TempDir()
	claude := filepath.Join(home, "claude.jsonl")
	codex := filepath.Join(home, "codex.jsonl")
	agy := agyTranscript(t, home, "antigravity-cli", "s", "transcript.jsonl", "{}\n")
	grok := grokFixture(t, home, "%2Frepo", "grok", grokMap{}, nil)
	kimi := kimiFixture(t, home, "kimi", kimiMap{}, nil)
	muse := museWrite(t, home, "muse/session.jsonl", []any{})
	cases := []struct {
		name, file string
		parse      func() (*Session, error)
	}{
		{"claude", claude, func() (*Session, error) { return ClaudeCodeDefault().Parse(claude) }},
		{"codex", codex, func() (*Session, error) { return CodexDefault().Parse(codex) }},
		{"antigravity", agy, func() (*Session, error) { return AntigravityCLIInHome(home).Parse(agy) }},
		{"grok", filepath.Join(grok, "chat_history.jsonl"), func() (*Session, error) { return GrokBuildInHome(home).Parse(grok) }},
		{"kimi", filepath.Join(kimi, "agents/main/wire.jsonl"), func() (*Session, error) { return KimiCodeInHome(home).Parse(kimi) }},
		{"muse", muse, func() (*Session, error) { return MuseInSessionsRoot(home).Parse(muse) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, content := range []struct {
				name, text               string
				wantError, wantMalformed bool
			}{
				{"empty", "", false, false}, {"newline", "\n", true, false}, {"bad", "{bad\n", true, false},
				{"mixed", "{bad\n{}\n", false, true},
				{"blank-lines", " \n{}\n\t\n", false, false},
				{"unknown-valid", "{}\n[]\nnull\n", false, false},
				{"truncated-tail", "{}\n{partial", false, true},
				{"window-bad", strings.Repeat("bad\n", 300), true, false},
				{"window-valid-middle", strings.Repeat("bad\n", 150) + "{}\n" + strings.Repeat("bad\n", 150), false, true},
				{"window-bad-middle", strings.Repeat("{}\n", 150) + "bad\n" + strings.Repeat("{}\n", 150), false, true},
				{"window-cut-valid-line", `{"text":"` + strings.Repeat("x", 400) + `"}` + "\n", false, false},
			} {
				t.Run(content.name, func(t *testing.T) {
					if err := os.WriteFile(tc.file, []byte(content.text), 0600); err != nil {
						t.Fatal(err)
					}
					cdaWindow(t, 100, 40, 40)
					session, err := tc.parse()
					cdaWindowReset()
					if (err != nil) != content.wantError {
						t.Fatalf("error = %v, want error %t", err, content.wantError)
					}
					if err == nil && session.MalformedRecords != content.wantMalformed {
						t.Fatalf("malformed = %t, want %t", session.MalformedRecords, content.wantMalformed)
					}
				})
			}
		})
	}
}
