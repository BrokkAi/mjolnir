//go:build !darwin && !windows

package cli

// SystemLocales is nil where the environment is the whole story: Linux and
// the BSDs say a person's language through LANG, LANGUAGE and LC_*.
func SystemLocales() []string { return nil }
