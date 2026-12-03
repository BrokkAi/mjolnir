// Port of the tests in brokk-sessionwiki 0.34.30 src/redact.rs.

package brokksessionwiki

import (
	"strings"
	"testing"
)

func TestRedactsAJwtButKeepsSurroundingText(t *testing.T) {
	s := "here: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U end"
	out := Redact(s)
	if strings.Contains(out, "eyJhbGci") {
		t.Fatalf("jwt gone: %s", out)
	}
	if !strings.Contains(out, "here:") || !strings.Contains(out, "end") {
		t.Fatalf("context kept: %s", out)
	}
	if !strings.Contains(out, "[redacted:jwt]") {
		t.Fatalf("marker: %s", out)
	}
}

func TestRedactsPrefixedApiTokens(t *testing.T) {
	for _, token := range []struct{ raw, kind string }{
		{"sk-abcdef012345678901234567890123", "openai"},
		{"AKIAIOSFODNN7EXAMPLE", "aws"},
		{"ghp_016C7f9aBcDeFgHiJkLmNoPqRsTuVwXyZ012", "github"},
		// split so GitHub secret-scanning doesn't flag this fake test token
		{"xox" + "b-1234567890-abcdefghijklmnop", "slack"},
	} {
		s := "key=" + token.raw + " rest"
		out := Redact(s)
		if strings.Contains(out, token.raw) {
			t.Fatalf("%s token redacted: %s", token.kind, out)
		}
		if !strings.Contains(out, "key=") || !strings.Contains(out, "rest") {
			t.Fatalf("context kept: %s", out)
		}
		if !strings.Contains(out, "[redacted:") {
			t.Fatalf("marker for %s: %s", token.kind, out)
		}
	}
}

func TestRedactsAPemPrivateKeyBlock(t *testing.T) {
	s := "cfg\n-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAA\nAAAAABG5vbmUAAA\n-----END OPENSSH PRIVATE KEY-----\ndone"
	out := Redact(s)
	if strings.Contains(out, "b3BlbnNz") {
		t.Fatalf("key body gone: %s", out)
	}
	if strings.Contains(out, "BEGIN OPENSSH") {
		t.Fatalf("header gone: %s", out)
	}
	if !strings.Contains(out, "cfg") || !strings.Contains(out, "done") {
		t.Fatalf("context kept: %s", out)
	}
	if !strings.Contains(out, "[redacted:private-key]") {
		t.Fatalf("marker: %s", out)
	}
}

func TestRedactsAJwtWithTrailingPunctuation(t *testing.T) {
	// A JWT ending a sentence: the trailing '.' merges into the token and
	// used to yield 4 segments, missing the secret.
	s := "issued eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.abc123_def-XYZ."
	out := Redact(s)
	if strings.Contains(out, "eyJhbGci") {
		t.Fatalf("jwt gone: %s", out)
	}
	if !strings.Contains(out, "[redacted:jwt]") {
		t.Fatalf("marker: %s", out)
	}
	if !strings.HasSuffix(strings.TrimRightFunc(out, isRustWhitespace), ".") {
		t.Fatalf("trailing period kept: %s", out)
	}
}

func TestRedactsMoreProviderTokens(t *testing.T) {
	for _, raw := range []string{
		"AIzaSyA1234567890abcdefghijklmnopqrstuvw",
		// split so GitHub push protection doesn't flag this fake test token
		"sk_" + "live_0123456789abcdefghijklmnop",
		"github_pat_11ABCDE0000abcdefghij_0123456789abcdefghijklmnopqrstuvwxyzABCD",
	} {
		s := "k=" + raw + " z"
		out := Redact(s)
		if strings.Contains(out, raw) {
			t.Fatalf("redacted: %s", out)
		}
		if !strings.Contains(out, "[redacted:") || !strings.Contains(out, "k=") || !strings.Contains(out, "z") {
			t.Fatal(out)
		}
	}
}

func TestLeavesOrdinaryCodeAndProseUntouched(t *testing.T) {
	for _, ok := range []string{
		"let sk = 3; // a short name, not a secret",
		"the ghost wrote authenticate() and returned early",
		"https://example.com/path?x=1 and a sha like abc123",
		"AKIA is a prefix but AKIAshort is too short",
	} {
		if out := Redact(ok); out != ok {
			t.Fatalf("false positive on: %s (%s)", ok, out)
		}
	}
}

// isRustWhitespace is Rust's char::is_whitespace, which trim_end uses.
func isRustWhitespace(r rune) bool { return strings.TrimSpace(string(r)) == "" }
