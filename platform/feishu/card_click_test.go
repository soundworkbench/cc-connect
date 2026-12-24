package feishu

import (
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func newClickPlatform(t *testing.T) *interactivePlatform {
	t.Helper()
	raw, err := New(map[string]any{"app_id": "cli_xxx", "app_secret": "secret", "allow_from": "*", "enable_feishu_card": true})
	if err != nil {
		t.Fatal(err)
	}
	ip := raw.(*interactivePlatform)
	ip.userNameCache.Store("ou_member_a", "Member A") // no lookup
	return ip
}

func TestCardClickIsGuardedWithClickerIdentity(t *testing.T) {
	ip := newClickPlatform(t)
	ip.noteChat("oc_test_chat", "topic_group", "")
	msgs := make(chan *core.Message, 1)
	ip.handler = func(_ core.Platform, m *core.Message) { msgs <- m }

	refuse := true
	var guarded, handled []core.CardClick
	ip.SetCardClickHandlers(func(_, _ string, c core.CardClick) *core.Card {
		handled = append(handled, c)
		return &core.Card{Toast: "done"}
	}, func(_, _ string, c core.CardClick) string {
		guarded = append(guarded, c)
		if refuse {
			return "refused"
		}
		return ""
	})

	actions := []string{"nav:/list", "act:/decision x 1", "act:/delete-mode toggle 1", "perm:allow", "askq:0:1", "cmd:/list"}
	for _, action := range actions {
		resp, err := ip.onCardAction(cardActionEvent("ou_member_a", action))
		if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Content != "refused" || resp.Card != nil {
			t.Fatalf("%s: resp=%+v err=%v", action, resp, err)
		}
	}
	waitNoMessage(t, msgs, 50*time.Millisecond, "refused clicks")
	if len(guarded) != len(actions) || len(handled) != 0 {
		t.Fatalf("guarded=%d handled=%d", len(guarded), len(handled))
	}

	refuse = false
	if _, err := ip.onCardAction(cardActionEvent("ou_member_a", "nav:/help")); err != nil {
		t.Fatal(err)
	}
	want := core.CardClick{UserID: "ou_member_a", UserName: "Member A", ChatID: "oc_test_chat", ChatType: core.ChatTypeGroup}
	if len(handled) != 1 || handled[0] != want {
		t.Fatalf("handled = %+v, want %+v", handled, want)
	}
}

func TestDispatchedMessageCarriesChatIdentity(t *testing.T) {
	ip := newClickPlatform(t)
	ip.noteChat("oc_dm", "p2p", "ou_member_a")
	msgs := make(chan *core.Message, 1)
	ip.handler = func(_ core.Platform, m *core.Message) { msgs <- m }
	for _, tc := range []struct {
		rc   replyContext
		want string
	}{
		{replyContext{chatID: "oc_dm"}, core.ChatTypePrivate},
		{replyContext{chatID: "oc_new_group", isGroup: true}, core.ChatTypeGroup},
		{replyContext{chatID: "oc_unknown"}, ""},
	} {
		ip.dispatchCoreMessage(&core.Message{Content: "hi", ReplyCtx: tc.rc})
		m := waitAnyMessage(t, msgs, time.Second, tc.rc.chatID)
		if m.ChatID != tc.rc.chatID || m.ChatType != tc.want {
			t.Errorf("%s: ChatID=%q ChatType=%q, want type %q", tc.rc.chatID, m.ChatID, m.ChatType, tc.want)
		}
	}
}
