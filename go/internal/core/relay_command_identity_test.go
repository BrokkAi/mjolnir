package core

import (
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

func TestRelayCommandIdentityDigestNormalizesContextCommands(t *testing.T) {
	prompt := func(text string) RelayCommand {
		return RelayCommandPrompt{Prompt: []acpschema.ContentBlock{relayTextBlock(text)}}
	}
	cases := []struct {
		left, right RelayCommand
		equal       bool
	}{
		{prompt("/clear"), RelayCommandClearContext{}, true},
		{prompt("/clear extra"), RelayCommandClearContext{}, false},
		{prompt("/compact   preserve details"), prompt("/compact preserve details"), true},
		{prompt("hello"), prompt("other"), false},
	}
	for _, tc := range cases {
		left, err := RelayCommandIdentityDigest(tc.left)
		if err != nil {
			t.Fatal(err)
		}
		right, err := RelayCommandIdentityDigest(tc.right)
		if err != nil {
			t.Fatal(err)
		}
		if (left == right) != tc.equal {
			t.Errorf("%#v and %#v equality = %v", tc.left, tc.right, left == right)
		}
	}
}
