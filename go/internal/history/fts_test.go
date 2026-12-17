package history

import (
	"database/sql"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Searches ran on SQLite's FTS5 before; its tokenizer, highlight() and
// snippet() are the reference for what a word and a match are. Emoji are left
// out: its older Unicode tables take characters they do not know for letters.
func TestSearchMatchesAndMarksLikeFTS5(t *testing.T) {
	old, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fts.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	db := isolatedHistory(t)
	if _, err := old.Exec("CREATE VIRTUAL TABLE m USING fts5(text, tokenize='porter unicode61')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO history_sessions(session_id,source,tool) VALUES('s','native','codex')"); err != nil {
		t.Fatal(err)
	}
	// Every ending the stemmer knows, words that only look like one, and
	// text whose words are split, folded or not words at all.
	words := strings.Fields(`relational conditional rational valency hesitancy digitizer apology conformably radically
 differently vilely analogously vietnamization predication operator feudalism decisiveness hopefulness callousness formality
 sensitivity sensibility triplicate formative formalize electricity electrical hopeful goodness revival allowance inference
 airliner gyroscopic adjustable defensible irritant replacement adjustment dependent adoption homologou communism activate
 angularity homologous effective bowdlerize probate rate cease controll roll feed agreed plastered bled motoring sing
 conflated troubled sized hopping tanned falling hissing fizzed failing filing happy sky caresses ponies ties cats
 is a as the running runs ran yes sky syzygy ion session sessions migrated migration migrations
 go/internal/store/x.go database_history.go don't e-mail $PATH --instance v3.1.0 0x7f 12,345.6
 Ünïcode NAÏVE ΣΊΣΥΦΟΣ Straße ЁЛКА 日本語 한국어 x² ½ İstanbul`)
	random := rand.New(rand.NewPCG(1, 2))
	var texts []string
	for range 120 {
		var text strings.Builder
		for n := range 1 + random.IntN(90) {
			if n > 0 {
				text.WriteString([]string{" ", " ", " ", "\n", ". ", ": ", ".", ", ", " ("}[random.IntN(9)])
			}
			text.WriteString(words[random.IntN(len(words))])
		}
		texts = append(texts, text.String())
	}
	// Longer than one index row holds, with a phrase across the cut and
	// the halves of a conjunction at either end.
	texts = append(texts, "alpha "+strings.Repeat("the running session ", 400)+"omega", strings.Repeat("word ", 254)+"cut here")
	for i, text := range texts {
		if _, err := old.Exec("INSERT INTO m(rowid,text) VALUES(?,?)", i+1, text); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO history_messages(id,session_id,item_key,sort_pos,role,text) VALUES($1,'s',$2,$1,'user',$3)", i+1, strconv.Itoa(i), text); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RebuildHistoryWords(db, "s"); err != nil {
		t.Fatal(err)
	}
	queries := []string{"alpha omega", `"session the running"`, `"word word cut here"`, `missing OR alpha`, "migr*", `"` + strings.Repeat("session the running ", 60) + `"`,
		`"` + strings.Repeat("session the running ", 60) + `absent"`}
	queries = append(queries, words...)
	for range 150 {
		a, b, c := words[random.IntN(len(words))], words[random.IntN(len(words))], words[random.IntN(len(words))]
		queries = append(queries, a+" "+b, `"`+a+" "+b+`"`, a+" OR "+b+" "+c, a[:1]+"*")
	}
	for _, query := range queries {
		parsed := parseQuery(query)
		var groups []string
		for _, group := range parsed.groups {
			var atoms []string
			for _, atom := range group {
				quoted := `"` + strings.ReplaceAll(atom.raw, `"`, `""`) + `"`
				if atom.prefix {
					quoted += "*"
				}
				atoms = append(atoms, quoted)
			}
			groups = append(groups, "("+strings.Join(atoms, " OR ")+")")
		}
		if len(groups) == 0 {
			continue
		}
		match, _ := compileMatch(parsed.groups)
		type found struct{ highlight, snippet string }
		want, got := map[int64]found{}, map[int64]found{}
		rows, err := old.Query("SELECT rowid,highlight(m,0,'[',']'),snippet(m,0,'','','…',20) FROM m WHERE m MATCH ?", strings.Join(groups, " AND "))
		if err != nil {
			t.Fatal(query, err)
		}
		for rows.Next() {
			var id int64
			var f found
			if err := rows.Scan(&id, &f.highlight, &f.snippet); err != nil {
				t.Fatal(err)
			}
			want[id] = f
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		ids, err := matchingMessages(db, match, "s", false)
		if err != nil {
			t.Fatal(query, err)
		}
		slices.Sort(ids)
		for _, id := range ids {
			text := texts[id-1]
			got[id] = found{match.marked(text, "[", "]"), match.snippet(text)}
			if got[id] != want[id] {
				t.Fatalf("query %q on message %d\n got %q\nwant %q", query, id, got[id], want[id])
			}
		}
		if len(got) != len(want) {
			t.Fatalf("query %q matches %d messages, not %d", query, len(got), len(want))
		}
	}
}
