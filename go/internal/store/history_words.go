package store

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// The daemon decides what a word of a retained message is: it splits, folds
// and stems the text, and hands PostgreSQL finished words. The index, the
// queries, the highlights and the snippets then agree by construction, and
// the server's locale and dictionaries decide nothing. The rules are those of
// the SQLite index this replaces (tokenize='porter unicode61').

// HistoryWord is one word of a text, with the bytes of the text it covers.
type HistoryWord struct {
	Text       string
	Start, End int
}

// MaxHistoryPhraseWords is the longest phrase that one index row is certain
// to hold when the message contains it.
const MaxHistoryPhraseWords = 64

const (
	// Limits of PostgreSQL's tsvector: 2046 bytes in a word, 16383 distinct
	// positions, 255 positions kept for one word, 1 MB in all.
	maxIndexedWordBytes   = 2046
	maxWordPositions      = 16383
	maxPositionsOfOneWord = 255
	maxWordsBytes         = 1<<20 - 1
)

// HistoryWords splits text at everything that is not a letter or a number.
func HistoryWords(text string) []HistoryWord {
	var words []HistoryWord
	for at := 0; at < len(text); {
		r, size := utf8.DecodeRuneInString(text[at:])
		if !isHistoryWordRune(r) {
			at += size
			continue
		}
		word := HistoryWord{Start: at}
		plain := true
		for at < len(text) {
			r, size = utf8.DecodeRuneInString(text[at:])
			if !isHistoryWordRune(r) && !isDiacritic(r) {
				break
			}
			plain = plain && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
			at += size
		}
		word.End = at
		word.Text = text[word.Start:word.End]
		if !plain {
			word.Text = foldHistoryWord(word.Text)
		}
		word.Text = porterStem(word.Text)
		if len(word.Text) > maxIndexedWordBytes {
			cut := maxIndexedWordBytes
			for !utf8.RuneStart(word.Text[cut]) {
				cut--
			}
			word.Text = word.Text[:cut]
		}
		words = append(words, word)
	}
	return words
}

func isHistoryWordRune(r rune) bool {
	if r < utf8.RuneSelf {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
	}
	return r != utf8.RuneError && unicode.In(r, unicode.L, unicode.N, unicode.Co)
}

// isDiacritic reports a combining mark of the kind that folding removes. It
// belongs to the word of the letter before it.
func isDiacritic(r rune) bool { return r >= 0x300 && r <= 0x36F }

func foldHistoryWord(word string) string {
	var out strings.Builder
	for _, r := range word {
		// By way of the capital, so that both forms of a lower-case letter
		// with two of them (σ and ς) fold to the same one.
		r = unicode.ToLower(unicode.ToUpper(r))
		if r < utf8.RuneSelf {
			out.WriteByte(byte(r))
			continue
		}
		for _, part := range norm.NFD.String(string(r)) {
			if !isDiacritic(part) {
				out.WriteRune(part)
			}
		}
	}
	return norm.NFC.String(out.String())
}

type historyWordsRow struct {
	message int64
	text    string
}

// writeHistoryWords replaces the index rows of these messages. Whoever writes
// history_messages.text calls it in the same transaction.
func writeHistoryWords(q Queryer, rows []historyWordsRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]int64, len(rows))
	var chunks [][3]any
	for i, row := range rows {
		ids[i] = row.message
		for n, words := range historyWordVectors(HistoryWords(row.text)) {
			chunks = append(chunks, [3]any{row.message, n, words})
		}
	}
	replaced, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err := q.Exec("DELETE FROM history_message_words WHERE message_id IN (SELECT value::bigint FROM jsonb_array_elements_text($1::jsonb) d(value))", string(replaced)); err != nil {
		return err
	}
	if len(chunks) == 0 {
		return nil
	}
	added, err := json.Marshal(chunks)
	if err != nil {
		return err
	}
	_, err = q.Exec(`INSERT INTO history_message_words(message_id,chunk,words)
 SELECT (value->>0)::bigint,(value->>1)::bigint,(value->>2)::tsvector FROM jsonb_array_elements($1::jsonb) d(value)`, string(added))
	return err
}

// historyWordVectors writes words as tsvector literals. A long text takes
// several, each starting with the end of the one before it, so that a phrase
// of MaxHistoryPhraseWords is whole in one of them.
func historyWordVectors(words []HistoryWord) []string {
	var vectors []string
	for start := 0; start < len(words); {
		positions := map[string][]int{}
		var order []string
		size, end := 0, start
		for ; end < len(words) && end-start < maxWordPositions; end++ {
			word := words[end].Text
			at, known := positions[word]
			// An unaligned count of positions and then two bytes for each.
			cost := 2
			if !known {
				cost += len(word) + 3
			}
			if len(at) == maxPositionsOfOneWord || size+cost > maxWordsBytes {
				break
			}
			if !known {
				order = append(order, word)
			}
			size += cost
			positions[word] = append(at, end-start+1)
		}
		var vector strings.Builder
		for i, word := range order {
			if i > 0 {
				vector.WriteByte(' ')
			}
			// Words hold letters and numbers only, so nothing needs escaping.
			vector.WriteByte('\'')
			vector.WriteString(word)
			vector.WriteByte('\'')
			for j, at := range positions[word] {
				vector.WriteByte(":,"[min(j, 1)])
				vector.WriteString(strconv.Itoa(at))
			}
		}
		vectors = append(vectors, vector.String())
		if end == len(words) {
			break
		}
		start = end - (MaxHistoryPhraseWords - 1)
	}
	return vectors
}

// RebuildHistoryWords indexes the messages of one session from their stored
// text, for a caller that wrote history_messages itself.
func RebuildHistoryWords(q Queryer, sessionID string) error {
	var after int64
	for {
		rows, err := q.Query("SELECT id,text FROM history_messages WHERE session_id=$1 AND id>$2 ORDER BY id LIMIT 200", sessionID, after)
		if err != nil {
			return err
		}
		var batch []historyWordsRow
		for rows.Next() {
			var row historyWordsRow
			if err := rows.Scan(&row.message, &row.text); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(batch) == 0 {
			return err
		}
		if err := writeHistoryWords(q, batch); err != nil {
			return err
		}
		after = batch[len(batch)-1].message
	}
}
