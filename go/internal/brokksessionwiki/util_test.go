// Port of the truncate tests in brokk-sessionwiki 0.34.30 src/util.rs.

package brokksessionwiki

import (
	"strings"
	"testing"
)

func TestTruncateStripsControlCharacters(t *testing.T) {
	// ESC, DEL, and C1 controls are dropped so an untrusted title cannot
	// inject terminal escape sequences; the remaining literal text stays.
	title := "ok\u001b[31mred\u007f\u009bend"
	out := Truncate(title, 100)
	if strings.ContainsRune(out, '\u001b') {
		t.Fatal("ESC must be stripped")
	}
	if strings.ContainsRune(out, '\u007f') {
		t.Fatal("DEL must be stripped")
	}
	if strings.ContainsRune(out, '\u009b') {
		t.Fatal("C1 must be stripped")
	}
	if out != "ok[31mredend" {
		t.Fatalf("got %q", out)
	}
}

func TestTruncateCollapsesWhitespaceControls(t *testing.T) {
	if out := Truncate("a\nb\tc", 100); out != "a b c" {
		t.Fatalf("got %q", out)
	}
}

func TestTruncateAddsEllipsisWhenTooLong(t *testing.T) {
	if out := Truncate("abcdef", 4); out != "abc…" {
		t.Fatalf("got %q", out)
	}
}

func TestTruncateKeepsUnicodeTitles(t *testing.T) {
	if out := Truncate("한국어 검색", 100); out != "한국어 검색" {
		t.Fatalf("got %q", out)
	}
}
