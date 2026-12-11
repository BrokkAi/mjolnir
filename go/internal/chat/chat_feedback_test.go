// Tests ported from mj-chat/src/chat/feedback.rs.

package chat

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestLocalValidationDoesNotReplaceDashboardNotifications(t *testing.T) {
	worker := snapshot()
	chat := NewChatState(&worker, nil)
	chat.notices.Set("Dashboard notification")
	chat.SetNotice("usage: /model <value>")
	if current, ok := chat.notices.Current(); !ok || current != "Dashboard notification" {
		t.Fatalf("dashboard notice = %q (%t)", current, ok)
	}
	if notice, ok := chat.Notice(); !ok || notice != "usage: /model <value>" {
		t.Fatalf("chat notice = %q (%t)", notice, ok)
	}
	chat.setInput("new draft")
	if notice, ok := chat.Notice(); ok {
		t.Fatalf("chat notice survives a new draft: %q", notice)
	}
}

func TestAConversationFailureSurvivesProjectionRebuildWithoutRepeating(t *testing.T) {
	worker := snapshot()
	chat := NewChatState(&worker, nil)
	chat.conversationNotice(noticeMessage("Cancellation failed: %s", "disconnected"))
	chat.conversationNotice(noticeMessage("Cancellation failed: %s", "disconnected"))
	empty := core.MaterializedSessionEmpty("test")
	chat.ApplyMaterialized(&empty, nil, nil)
	screen := strings.Join(transcriptText(chat, 100), "\n")
	if count := strings.Count(screen, "Cancellation failed"); count != 1 {
		t.Fatalf("notice appears %d times in:\n%s", count, screen)
	}
	if notice, ok := chat.Notice(); ok {
		t.Fatalf("the failure became a chat notice: %q", notice)
	}
}

// The session's transcript stores a conversation notice for every client, so
// the notice is recorded with its words and each reader words it in their own
// language; the English text beside it is what an older worker keeps.
func TestAConversationNoticeIsRecordedWithItsWordsForEveryReader(t *testing.T) {
	worker := snapshot()
	chat := NewChatState(&worker, nil)
	chat.conversationNotice(noticeMessage("Cancellation failed: %s", "disconnected\x1b[31m"))
	notice := chat.conversationNotices[0]
	if notice.Text != "Cancellation failed: disconnected" {
		t.Errorf("the English text is %q", notice.Text)
	}
	if notice.Words == nil || notice.Words.In(l10n.For("fr")) != "L'annulation a échoué : disconnected" {
		t.Fatalf("the words are %+v, want the notice in pieces with the control sequence removed", notice.Words)
	}
	command := core.RecordNoticeOf(*notice.Words)
	if command.Text != notice.Text || command.Words == nil {
		t.Errorf("the command records %+v", command)
	}
}
