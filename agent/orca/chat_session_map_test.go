package orca

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestResolveInitialSessionID_ChatSessionMap(t *testing.T) {
	agAny, err := New(map[string]any{
		"orca_bin": "mock",
		"bot_id":   "bot-ipd",
		"chat_session_map": map[string]any{
			"oc_group_test": "group-chat-test",
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ag := agAny.(*Agent)

	cases := []struct {
		key  string
		want string
	}{
		{"feishu:oc_group_test", "group-chat-test"},
		{"feishu:oc_group_test:ou_member1", "group-chat-test"},
		{"feishu:oc_other_test", ""},
		{"feishu:oc_other_test:ou_owner", ""},
	}
	for _, tc := range cases {
		if got := ag.ResolveInitialSessionID(tc.key); got != tc.want {
			t.Errorf("ResolveInitialSessionID(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestNonHomeSession_IsolatesFromHomeChatAndNeverPollsItemsOrWorkers(t *testing.T) {
	const (
		homeChatID  = "home-chat-test"
		groupChatID = "group-chat-test"
	)

	var (
		workCalls  atomic.Int32
		itemCalls  atomic.Int32
		sentToChat atomic.Value
		readCount  atomic.Int32
	)

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(2, len(args))], " ")
			switch {
			case cmd == "bot chats":
				return []byte(`{"ok":true,"result":{"bot":"bot-ipd","chats":[` +
					`{"id":"` + homeChatID + `","title":"Home","home":true,"closed":false},` +
					`{"id":"` + groupChatID + `","title":"Group","home":false,"closed":false}` +
					`]}}`), nil
			case cmd == "bot work":
				workCalls.Add(1)
				return []byte(`{"ok":true,"result":{"items":[{"id":"w1","status":"running"}]}}`), nil
			case cmd == "bot item":
				itemCalls.Add(1)
				return []byte(`{"ok":true,"result":{"items":[{"number":99,"title":"Owner Secret Decision","status":"needs_you"}]}}`), nil
			case cmd == "agent send":
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "--id" {
						sentToChat.Store(args[i+1])
					}
				}
				return []byte(`{"ok":true,"result":{"status":"ok","receipt":{"requestId":"req-1","orcaSessionId":"` + groupChatID + `"}}}`), nil
			case cmd == "agent read":
				n := readCount.Add(1)
				if n == 1 {
					return []byte(`{"ok":true,"result":{"orcaSessionId":"` + groupChatID + `","state":"done","entries":[]}}`), nil
				}
				if n == 2 {
					return []byte(`{"ok":true,"result":{"orcaSessionId":"` + groupChatID + `","state":"working","entries":[{"kind":"message","role":"user","text":"hi"}]}}`), nil
				}
				return []byte(`{"ok":true,"result":{"orcaSessionId":"` + groupChatID + `","state":"done","entries":[{"kind":"message","role":"user","text":"hi"},{"kind":"message","role":"assistant","text":"群内回复OK"}]}}`), nil
			default:
				return []byte(`{"ok":true,"result":{}}`), nil
			}
		},
	}

	agAny, err := New(map[string]any{
		"orca_bin":              "mock",
		"bot_id":                "bot-ipd",
		"poll_interval_ms":      10,
		"work_poll_interval_ms": 10,
		"item_poll_interval_ms": 10,
		"sync_needs_you":        true,
		"chat_session_map": map[string]any{
			"oc_group_test": groupChatID,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ag := agAny.(*Agent)
	ag.runnerOverride = runner

	sessAny, err := ag.StartSession(context.Background(), groupChatID)
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	sess := sessAny.(*Session)
	defer sess.Close()

	if sess.isHomeChat {
		t.Fatal("expected isHomeChat=false for isolated group chat")
	}

	if err := sess.Send("[cc-connect sender_id=ou_member1 sender_name=\"测试成员甲\" role=member platform=feishu chat_id=oc_group_test]\n你好", "om_1", nil, nil); err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	var gotResult string
	deadline := time.After(3 * time.Second)
loop:
	for {
		select {
		case ev := <-sess.Events():
			if ev.Type == core.EventPermissionRequest || ev.Type == core.EventTask {
				t.Fatalf("non-home session leaked restricted event: %+v", ev)
			}
			if ev.Type == core.EventResult && ev.Done {
				gotResult = ev.Content
				break loop
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventResult")
		}
	}
	if gotResult != "群内回复OK" {
		t.Fatalf("got result %q, want 群内回复OK", gotResult)
	}

	// Let backgroundLoop tick a few times and ensure still zero worker/item polls.
	time.Sleep(80 * time.Millisecond)

	if target, _ := sentToChat.Load().(string); target != "orca_session_id:"+groupChatID {
		t.Fatalf("sent to %q, want orca_session_id:%s", target, groupChatID)
	}
	if workCalls.Load() != 0 {
		t.Fatalf("non-home session must not poll workers, got %d calls", workCalls.Load())
	}
	if itemCalls.Load() != 0 {
		t.Fatalf("non-home session must not poll needs_you items, got %d calls", itemCalls.Load())
	}
}

func TestNonHomeSession_NeverFallsBackToHomeChatOnTransientLookupFailure(t *testing.T) {
	const groupChatID = "group-chat-test"

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			return nil, &orcaCLIError{Message: "temporary timeout"}
		},
	}
	agAny, err := New(map[string]any{
		"orca_bin": "mock",
		"bot_id":   "bot-ipd",
		"chat_session_map": map[string]any{
			"oc_group_test": groupChatID,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ag := agAny.(*Agent)
	ag.runnerOverride = runner

	sessAny, err := ag.StartSession(context.Background(), groupChatID)
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	sess := sessAny.(*Session)
	defer sess.Close()

	if sess.isHomeChat {
		t.Fatal("mapped group session must fail closed to isHomeChat=false even when findHomeChat errors")
	}

	// Even if chatID were somehow cleared, Send must fail rather than falling back to findHomeChat.
	sess.chatID.Store("")
	if err := sess.Send("test", "om_x", nil, nil); err == nil {
		t.Fatal("expected error when non-home session has empty chatID, got nil")
	}
}
