package store

import "strings"

// porterStem reduces an English word to its stem with Porter's algorithm
// (https://tartarus.org/martin/PorterStemmer/def.txt), working on bytes as
// SQLite's porter tokenizer does.
func porterStem(word string) string {
	if len(word) < 3 || len(word) > 64 {
		return word
	}
	w := word
	// Step 1a.
	switch {
	case strings.HasSuffix(w, "sses") && len(w) > 4, strings.HasSuffix(w, "ies") && len(w) > 3:
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		w = w[:len(w)-1]
	}
	// Step 1b.
	removed := false
	if stem, ok := porterCut(w, "eed"); ok {
		if porterMeasure(stem) > 0 {
			w = stem + "ee"
		}
	} else {
		for _, suffix := range []string{"ed", "ing"} {
			if stem, ok := porterCut(w, suffix); ok && porterHasVowel(stem) {
				w, removed = stem, true
				break
			}
		}
	}
	if removed {
		switch {
		case len(w) > 2 && (strings.HasSuffix(w, "at") || strings.HasSuffix(w, "bl") || strings.HasSuffix(w, "iz")):
			w += "e"
		case porterDoubled(w):
			if last := w[len(w)-1]; last != 'l' && last != 's' && last != 'z' {
				w = w[:len(w)-1]
			}
		case porterMeasure(w) == 1 && porterShort(w):
			w += "e"
		}
	}
	// Step 1c.
	if strings.HasSuffix(w, "y") && porterHasVowel(w[:len(w)-1]) {
		w = w[:len(w)-1] + "i"
	}
	w = porterReplace(w, porterStep2, 0)
	w = porterReplace(w, porterStep3, 0)
	w = porterReplace(w, porterStep4, 1)
	// Step 5.
	if stem, ok := strings.CutSuffix(w, "e"); ok {
		if m := porterMeasure(stem); m > 1 || m == 1 && !porterShort(stem) {
			w = stem
		}
	}
	if strings.HasSuffix(w, "ll") && porterMeasure(w[:len(w)-1]) > 1 {
		w = w[:len(w)-1]
	}
	return w
}

// A suffix that ends another one comes after it.
var (
	porterStep2 = [][2]string{{"ational", "ate"}, {"tional", "tion"}, {"enci", "ence"}, {"anci", "ance"}, {"izer", "ize"},
		{"logi", "log"}, {"bli", "ble"}, {"alli", "al"}, {"entli", "ent"}, {"eli", "e"}, {"ousli", "ous"}, {"ization", "ize"},
		{"ation", "ate"}, {"ator", "ate"}, {"alism", "al"}, {"iveness", "ive"}, {"fulness", "ful"}, {"ousness", "ous"},
		{"aliti", "al"}, {"iviti", "ive"}, {"biliti", "ble"}}
	porterStep3 = [][2]string{{"icate", "ic"}, {"ative", ""}, {"alize", "al"}, {"iciti", "ic"}, {"ical", "ic"}, {"ful", ""}, {"ness", ""}}
	porterStep4 = [][2]string{{"al", ""}, {"ance", ""}, {"ence", ""}, {"er", ""}, {"ic", ""}, {"able", ""}, {"ible", ""},
		{"ant", ""}, {"ement", ""}, {"ment", ""}, {"ent", ""}, {"sion", "s"}, {"tion", "t"}, {"ou", ""}, {"ism", ""},
		{"ate", ""}, {"iti", ""}, {"ous", ""}, {"ive", ""}, {"ize", ""}}
)

// porterReplace applies the rule of the first suffix that w ends with, if
// what stays measures more than above.
func porterReplace(w string, rules [][2]string, above int) string {
	for _, rule := range rules {
		stem, ok := porterCut(w, rule[0])
		if !ok {
			continue
		}
		measured := stem
		if rule[0] == "sion" || rule[0] == "tion" {
			measured += rule[1]
		}
		if porterMeasure(measured) > above {
			return stem + rule[1]
		}
		return w
	}
	return w
}

// porterCut removes a suffix that is not the whole word.
func porterCut(w, suffix string) (string, bool) {
	stem, ok := strings.CutSuffix(w, suffix)
	return stem, ok && stem != ""
}

func porterVowel(w string, i int) bool {
	switch w[i] {
	case 'a', 'e', 'i', 'o', 'u':
		return true
	case 'y':
		return i > 0 && !porterVowel(w, i-1)
	}
	return false
}

func porterHasVowel(w string) bool {
	for i := range len(w) {
		if porterVowel(w, i) {
			return true
		}
	}
	return false
}

// porterMeasure counts the times a run of vowels is followed by a consonant.
func porterMeasure(w string) int {
	n, vowel := 0, false
	for i := range len(w) {
		now := porterVowel(w, i)
		if vowel && !now {
			n++
		}
		vowel = now
	}
	return n
}

func porterDoubled(w string) bool {
	n := len(w)
	return n > 1 && w[n-1] == w[n-2] && !porterVowel(w, n-1)
}

// porterShort reports a word ending consonant, vowel, consonant, where the
// last is not w, x or y.
func porterShort(w string) bool {
	n := len(w)
	return n > 2 && !porterVowel(w, n-3) && porterVowel(w, n-2) && !porterVowel(w, n-1) &&
		w[n-1] != 'w' && w[n-1] != 'x' && w[n-1] != 'y'
}
