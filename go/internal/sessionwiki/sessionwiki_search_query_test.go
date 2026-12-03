// Port of the tests in mj-sessionwiki/src/sessionwiki/search_query.rs. The
// migration_tests module needs the unported tokenizer migration and is not
// ported.

package sessionwiki

import (
	"database/sql"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

func TestPorterPrecisionAndQuerySyntax(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// One connection: each new connection to :memory: is its own database.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE VIRTUAL TABLE msgs USING fts5(text, tokenize='porter unicode61');"); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"#1031 P2 diff_scoped inventory retry park quoted phrase 1591 mbx foo baz index.rs 6%/h a25b06ab123 59921234",
		"#10311 Ready bar baz",
		"1591 alone",
		"1589 mbx",
		"quoted intervening phrase",
	} {
		if _, err := db.Exec("INSERT INTO msgs(text) VALUES (?1)", text); err != nil {
			t.Fatal(err)
		}
	}
	count := func(compiled string) int64 {
		t.Helper()
		var n int64
		if err := db.QueryRow("SELECT count(*) FROM msgs WHERE msgs MATCH ?1", compiled).Scan(&n); err != nil {
			t.Fatalf("%s: %v", compiled, err)
		}
		return n
	}
	for _, c := range []struct {
		query    string
		expected int64
	}{
		{"#1031", 1},
		{"P2", 1},
		{"diff-scoped", 1},
		{"inventories", 1},
		{"retries", 1},
		{"parked", 1},
		{"read", 0},
		{"a25b06ab*", 1},
		{"a25b06ab", 0},
		{"5992*", 1},
		{`"quoted phrase"`, 1},
		{"1591 OR 1589 mbx", 2},
		{"foo|bar baz", 2},
		{"index.rs", 1},
		{"6%/h", 1},
	} {
		compiled, ok := compileFTSMatch(parseQuery(c.query).groups)
		if !ok {
			t.Fatalf("%s compiled to nothing", c.query)
		}
		if n := count(compiled); n != c.expected {
			t.Fatalf("%s: %s: %d, want %d", c.query, compiled, n, c.expected)
		}
	}
	if got := parseQuery("---").ignoredTerms; !slices.Equal(got, []string{"---"}) {
		t.Fatalf("%q", got)
	}
	punctuation := parseQuery(`foo OR "---" bar`)
	if len(punctuation.groups) != 2 {
		t.Fatalf("%d groups", len(punctuation.groups))
	}
	if !slices.Equal(punctuation.ignoredTerms, []string{"---"}) {
		t.Fatalf("%q", punctuation.ignoredTerms)
	}
	if _, err := db.Exec("DELETE FROM msgs"); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"inventories", "inventory"},
		{"retries", "retry"},
		{"parked", "park"},
	} {
		for _, c := range [][2]string{{pair[0], pair[1]}, {pair[1], pair[0]}} {
			query, text := c[0], c[1]
			if _, err := db.Exec("DELETE FROM msgs"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO msgs(text) VALUES (?1)", text); err != nil {
				t.Fatal(err)
			}
			fts, ok := compileFTSMatch(parseQuery(query).groups)
			if !ok {
				t.Fatal(query)
			}
			if n := count(fts); n != 1 {
				t.Fatalf("%s matching %s: %d", query, text, n)
			}
		}
	}
}
