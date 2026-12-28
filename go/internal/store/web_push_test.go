// Port of the tests in mj-store/src/web_push.rs.

package store

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestEachCardItemPushTargetsItsOwnSessionOrFormHolder(t *testing.T) {
	var runtime wiretypes.RuntimeProjection
	holder := "child"
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("parent", wiretypes.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    1,
			CompletedOrdinal: 4,
			Kind:             core.NotificationKindNeedsInput,
			Message:          core.EntryMessageNone{},
		}},
		Dismissal: core.NotificationDismissalStack{Revision: 1},
		Holder:    &holder,
		Form: &wiretypes.CardForm{
			Source:     wiretypes.CardFormSourceElicitation,
			RaisedAtMs: 2,
			RequestID:  "r1",
			Message:    "form",
		},
	})
	runtime.Metadata.NotificationCards = &cards
	entries, ok := CardEntries(&runtime)
	if !ok {
		t.Fatal("published cards must yield entries")
	}
	var question, form *PushEntry
	for _, entry := range entries {
		entry := entry
		if entry.CompletedOrdinal != nil && *entry.CompletedOrdinal == 4 {
			question = &entry
		}
		if entry.CompletedOrdinal == nil {
			form = &entry
		}
	}
	if question == nil || form == nil {
		t.Fatalf("entries = %+v", entries)
	}
	if question.Holder != "parent" {
		t.Fatalf("question holder = %s", question.Holder)
	}
	if url := question.Notice(&runtime, "question", nil).URL; url != "/#conversation/parent" {
		t.Fatalf("question url = %s", url)
	}
	if form.Holder != "child" {
		t.Fatalf("form holder = %s", form.Holder)
	}
	if url := form.Notice(&runtime, "form", nil).URL; url != "/#conversation/child" {
		t.Fatalf("form url = %s", url)
	}
}

func webPushDecode(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := webPushBase64.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestRfc8291PublishedEncryptionVectorAndVapidSignatureVerify(t *testing.T) {
	// RFC 8291 Appendix A: independent, published interoperability fixture.
	receiver := webPushDecode(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	sender := webPushDecode(t, "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8")
	info := append([]byte("WebPush: info\x00"), receiver...)
	info = append(info, sender...)
	ikm, err := expand(
		webPushDecode(t, "BTBZMqHH6r4Tts7J_aSIgg"),
		webPushDecode(t, "kyrL1jIIOHEzg3sM2ZWRHDRB62YACZhhSlknJ672kSs"),
		info,
		32,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := webPushBase64.EncodeToString(ikm); got != "S4lYMb_L0FxCeq0WhDx813KgSYqU26kOyzWUdsXYyrg" {
		t.Fatalf("ikm = %s", got)
	}
	var salt [16]byte
	copy(salt[:], webPushDecode(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	encrypted, err := encryptRecord(ikm, salt, sender, []byte("When I grow up, I want to be a watermelon"))
	if err != nil {
		t.Fatal(err)
	}
	if got := webPushBase64.EncodeToString(encrypted[86:]); got != "8pfeW0KbunFT06SuDKoJH9Ql87S1QUrdirN6GcG7sFz1y1sqLgVi1VhjVkHsUoEsbI_0LpXMuGvnzQ" {
		t.Fatalf("record = %s", got)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	vapid := &Vapid{key: key}
	header, err := vapid.Authorization("https://push.example.com/send/device")
	if err != nil {
		t.Fatal(err)
	}
	token, ok := strings.CutPrefix(header, "vapid t=")
	if !ok {
		t.Fatalf("header = %s", header)
	}
	token, _, _ = strings.Cut(token, ",")
	parts := strings.Split(token, ".")
	signature := webPushDecode(t, parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])
	if len(signature) != 64 || !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		t.Fatal("the VAPID signature does not verify")
	}
	var claims map[string]any
	if err := json.Unmarshal(webPushDecode(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims["aud"] != "https://push.example.com" {
		t.Fatalf("aud = %v", claims["aud"])
	}
	if exp, ok := claims["exp"].(float64); !ok || int64(exp) <= time.Now().Unix() {
		t.Fatalf("exp = %v", claims["exp"])
	}
}

func TestWebPushDecisionCardsStableAcrossContext(t *testing.T) {
	var runtime wiretypes.RuntimeProjection
	runtime.DecisionCards.Insert("dec_a", core.DecisionCard{DecisionID: "dec_a", SessionID: "session", Headline: "Choose"})
	before, ok := CardEntries(&runtime)
	if !ok || before["decision:dec_a"].Text == nil {
		t.Fatalf("missing card: %#v", before)
	}
	entry := before["decision:dec_a"]
	if notice := entry.Notice(&runtime, "decision:dec_a", entry.Text); notice.URL != "/#notifications" {
		t.Fatalf("a decision push opens %q, want the notifications inbox that renders its card", notice.URL)
	}
	updated, _ := runtime.DecisionCards.Get("dec_a")
	updated.ContextQA = []core.DecisionQA{{Question: "Why?", Answer: "Because"}}
	runtime.DecisionCards.Insert("dec_a", updated)
	after, _ := CardEntries(&runtime)
	if _, ok := after["decision:dec_a"]; !ok || len(after) != len(before) {
		t.Fatalf("identity changed: %#v", after)
	}
	runtime.Records.Insert("session", core.SessionRecord{NotificationsIgnored: true})
	after, _ = CardEntries(&runtime)
	if entry, ok := after["decision:dec_a"]; !ok || !entry.PhoneEligible || !entry.SuppressAlert {
		t.Fatalf("muted decision: %#v", after)
	}
}

func TestWebPushMutedLiveFormKeepsIdentityWithoutCard(t *testing.T) {
	runtime := pushTestRuntime(true)
	runtime.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateRunning})
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{pushTestCompletion(1, core.EntryMessageNone{})})
	card := runtime.Metadata.NotificationCards.GetMut("s")
	card.Form = &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RequestID: "q", RaisedAtMs: 1, Message: "Allow?"}
	identity, ok := card.ItemIdentity("s", len(card.Entries))
	if !ok {
		t.Fatal("missing identity")
	}
	runtime.Records.GetMut("s").NotificationsIgnored = true
	entries, _ := CardEntries(&runtime)
	if len(entries) != 1 || !entries[identity].SuppressAlert || !entries[identity].PhoneEligible {
		t.Fatalf("muted card: %+v", entries)
	}
	runtime.Metadata.NotificationCards = nil
	runtime.LiveFormSessions.Insert("s", struct{}{})
	runtime.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "s", Holder: "s", RequestID: "q", CreatedAtMs: 1, FormMessage: &card.Form.Message}}
	entries, ok = CardEntries(&runtime)
	entry := entries[identity]
	if !ok || len(entries) != 1 || !entry.PhoneEligible || !entry.SuppressAlert || entry.Text == nil || *entry.Text != "Allow?" {
		t.Fatalf("live form: %+v", entries)
	}
	// An unmuted session relies on its representative notification card alone;
	// extra live forms do not generate additional terminal alerts.
	runtime.Records.GetMut("s").NotificationsIgnored = false
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	runtime.Metadata.NotificationCards = &cards
	pushTestShow(&runtime, "s", nil)
	runtime.Metadata.NotificationCards.GetMut("s").Form = &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RequestID: "q", RaisedAtMs: 1, Message: "Allow?"}
	second := "Second?"
	runtime.ActivityForms = append(runtime.ActivityForms, core.ActivityFeedEntry{Kind: core.ActivityForm, SessionID: "s", Holder: "s", RequestID: "q2", CreatedAtMs: 2, FormMessage: &second})
	entries, ok = CardEntries(&runtime)
	if !ok || len(entries) != 1 || entries[identity].SuppressAlert {
		t.Fatalf("unmuted session leaked extra form: %+v", entries)
	}
}
