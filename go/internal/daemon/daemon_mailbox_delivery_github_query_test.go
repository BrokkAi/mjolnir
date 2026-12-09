package daemon

import (
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"reflect"
	"strings"
	"testing"
)

func TestAGithubQueryMatchReachesOlderWorkersAsEscapedText(t *testing.T) {
	event := core.MailboxEvent{Key: "github-query:1:acme/widgets#7:2026-12-07T10:00:00Z:session", Source: "github", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyGithubQueryMatch{SubscriptionID: "ghq-1", Query: "repo:acme/widgets is:issue label:bug", ItemKind: core.GithubItemKindIssue, Number: 7, Title: "Crash in <widget>", Author: "alice", Body: "It crashes."}}
	current := core.RelayGithubQueryMatchProtocol
	for _, protocol := range []uint32{current - 1, current} {
		_, encoded := wireOfMailboxEvent(t, event)
		var delivered core.MailboxEvent
		if err := json.Unmarshal(encoded, &delivered); err != nil {
			t.Fatal(err)
		}
		prepareReviewOrReport(&delivered, protocol)
		if protocol < current {
			wire, _ := wireOfMailboxEvent(t, delivered)
			body := wire["body"].(map[string]any)
			if body["type"] != "plain_text" {
				t.Fatalf("body: %#v", body)
			}
			text, ok := body["text"].(string)
			if !ok || !strings.Contains(text, `New issue #7 matches your GitHub query ghq-1: "Crash in ‹widget›"`) || !strings.Contains(text, "Opened by alice.") || !strings.Contains(text, `gh_unsubscribe("ghq-1")`) {
				t.Fatalf("text: %q", text)
			}
		} else if !reflect.DeepEqual(delivered, event) {
			t.Fatalf("event changed: %#v", delivered)
		}
	}
}
