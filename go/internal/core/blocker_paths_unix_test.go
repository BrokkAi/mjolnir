//go:build unix

package core

import (
	"os/exec"
	"testing"
)

func TestShellQuoteVisibleBash(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Setenv("BASH_ENV", "")
	for _, name := range trickyBlockerNames {
		word, ansiC := ShellQuoteVisible(name)
		if ansiC != (word != PosixQuote(name)) {
			t.Errorf("word %q, ansiC=%t", word, ansiC)
		}
		if VisibleText(word) != word {
			t.Errorf("unsafe command argument %q", word)
		}
		result, err := RunCapturingStdout(exec.Command("bash", "-c", "printf %s "+word))
		if err != nil {
			t.Fatal(err)
		}
		if !result.Status.Success() || string(result.Stdout) != name {
			t.Errorf("%q printed %q, stderr %q", word, result.Stdout, result.Stderr)
		}
	}
}
