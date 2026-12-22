package feishu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	callback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func groupACLTransport(t *testing.T, contactDenied bool, membersCalls *atomic.Int32) http.RoundTripper {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "msg": "ok", "expire": 7200, "tenant_access_token": "t-acl"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			if contactDenied {
				writeJSON(t, w, map[string]any{"code": 99991672, "msg": "Access denied"})
				return
			}
			writeJSON(t, w, map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"user": map[string]any{"name": "ContactName"}}})
		case strings.HasSuffix(r.URL.Path, "/members") && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			if membersCalls != nil {
				membersCalls.Add(1)
			}
			pt := r.URL.Query().Get("page_token")
			if pt == "" {
				writeJSON(t, w, map[string]any{
					"code": 0,
					"msg":  "ok",
					"data": map[string]any{
						"has_more":   true,
						"page_token": "page2",
						"items": []map[string]any{
							{"member_id": "ou_owner", "name": "测试群主"},
							{"member_id": "ou_member1", "name": "测试成员甲"},
						},
					},
				})
				return
			}
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "ok",
				"data": map[string]any{
					"has_more": false,
					"items": []map[string]any{
						{"member_id": "ou_member2", "name": "测试成员乙"},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/oc_p2p"):
			writeJSON(t, w, map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"chat_mode": "p2p"}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			writeJSON(t, w, map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"name": "产品工作台", "chat_mode": "group"}})
		default:
			writeJSON(t, w, map[string]any{"code": 0, "msg": "ok"})
		}
	})
	return crmRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})
}

func makeGroupTextEvent(msgID, chatID, userID, text string, mentionBot bool) *larkim.P2MessageReceiveV1 {
	chatType, msgType, senderType := "group", "text", "user"
	content := `{"text":` + strconv.Quote(text) + `}`
	createTime := strconv.FormatInt(time.Now().UnixMilli(), 10)
	var mentions []*larkim.MentionEvent
	if mentionBot {
		mentions = []*larkim.MentionEvent{
			{
				Key: strPtr("@_user_1"),
				Id:  &larkim.UserId{OpenId: strPtr("ou_bot")},
			},
		}
	}
	return &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId:   &larkim.UserId{OpenId: strPtr(userID)},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(msgID),
				ChatId:      strPtr(chatID),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions:    mentions,
			},
		},
	}
}

func newGroupACLPlatform(t *testing.T, transport http.RoundTripper) (*interactivePlatform, chan *core.Message) {
	t.Helper()
	pAny, err := New(map[string]any{
		"app_id":                   "cli_test",
		"app_secret":               "secret_test",
		"allow_from":               "ou_owner",
		"allow_chat":               "oc_allowed_group",
		"group_allow_from":         "*",
		"group_reply_all":          false,
		"share_session_in_channel": true,
		"enable_feishu_card":       true,
		"domain":                   "https://acl.invalid",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ip := pAny.(*interactivePlatform)
	client := &http.Client{Transport: transport}
	ip.client = lark.NewClient(ip.appID, ip.appSecret, lark.WithOpenBaseUrl(ip.domain), lark.WithHttpClient(client))
	ip.replayClient = newFeishuReplayClient(ip.appID, ip.appSecret, ip.domain, lark.WithHttpClient(client))
	ip.botOpenID = "ou_bot"
	msgCh := make(chan *core.Message, 8)
	ip.handler = func(_ core.Platform, msg *core.Message) {
		msgCh <- msg
	}
	return ip, msgCh
}

func TestGroupACL_AllowedGroupMemberWithMentionAndChatMembersFallback(t *testing.T) {
	var membersCalls atomic.Int32
	transport := groupACLTransport(t, true, &membersCalls)
	ip, msgCh := newGroupACLPlatform(t, transport)

	// Member 1 in allowed group with @bot -> allowed + name resolved from Im.ChatMembers.Get page 1.
	ev1 := makeGroupTextEvent("om_g1", "oc_allowed_group", "ou_member1", "@_user_1 帮我出个原型", true)
	if err := ip.handleMessageEvent(context.Background(), ev1, true); err != nil {
		t.Fatalf("handleMessageEvent error = %v", err)
	}
	msg1 := waitAnyMessage(t, msgCh, time.Second, "allowed group member1 with @bot")
	if msg1.UserID != "ou_member1" || msg1.UserName != "测试成员甲" {
		t.Fatalf("got user (%q, %q), want (ou_member1, 测试成员甲)", msg1.UserID, msg1.UserName)
	}
	if msg1.SessionKey != "feishu:oc_allowed_group" {
		t.Fatalf("SessionKey = %q, want feishu:oc_allowed_group", msg1.SessionKey)
	}

	// Member 2 on page 2 was already cached by the first paginated lookup -> zero extra members calls.
	ev2 := makeGroupTextEvent("om_g2", "oc_allowed_group", "ou_member2", "@_user_1 报个Bug", true)
	if err := ip.handleMessageEvent(context.Background(), ev2, true); err != nil {
		t.Fatalf("handleMessageEvent error = %v", err)
	}
	msg2 := waitAnyMessage(t, msgCh, time.Second, "allowed group member2 with @bot")
	if msg2.UserName != "测试成员乙" {
		t.Fatalf("got UserName=%q, want 测试成员乙", msg2.UserName)
	}
	if got := membersCalls.Load(); got != 2 { // 2 pages from the single paginated fetch
		t.Fatalf("expected exactly 2 paginated ChatMembers calls total, got %d", got)
	}
}

func TestGroupACL_BlocksWithoutMentionAndBlocksOtherGroupsAndBlocksMemberP2P(t *testing.T) {
	transport := groupACLTransport(t, true, nil)
	ip, msgCh := newGroupACLPlatform(t, transport)

	// 1. Allowed group WITHOUT @bot -> silently dropped.
	if err := ip.handleMessageEvent(context.Background(), makeGroupTextEvent("om_nomention", "oc_allowed_group", "ou_member1", "随便聊聊", false), true); err != nil {
		t.Fatalf("error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "group message without @bot")

	// 2. Unauthorized group WITH @bot from member -> silently dropped.
	if err := ip.handleMessageEvent(context.Background(), makeGroupTextEvent("om_badgroup1", "oc_other_group", "ou_member1", "@_user_1 hi", true), true); err != nil {
		t.Fatalf("error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "unauthorized group from member")

	// 3. Unauthorized group WITH @bot from owner -> silently dropped.
	if err := ip.handleMessageEvent(context.Background(), makeGroupTextEvent("om_badgroup2", "oc_other_group", "ou_owner", "@_user_1 hi", true), true); err != nil {
		t.Fatalf("error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "unauthorized group from owner")

	// 4. P2P from non-owner member -> REJECTED even though group_allow_from="*".
	if err := ip.handleMessageEvent(context.Background(), p2pTextEvent("om_p2p_member", "oc_p2p_member", "ou_member1", "私聊你"), true); err != nil {
		t.Fatalf("error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "p2p from non-owner member")

	// 5. P2P from owner -> ALLOWED.
	if err := ip.handleMessageEvent(context.Background(), p2pTextEvent("om_p2p_owner", "oc_p2p", "ou_owner", "私聊指令"), true); err != nil {
		t.Fatalf("error = %v", err)
	}
	ownerMsg := waitAnyMessage(t, msgCh, time.Second, "p2p from owner")
	if ownerMsg.UserID != "ou_owner" {
		t.Fatalf("owner p2p got UserID=%q", ownerMsg.UserID)
	}
}

func TestGroupACL_CardActionsStayOwnerOnlyWhileOwnerP2PCardWorks(t *testing.T) {
	transport := groupACLTransport(t, true, nil)
	ip, msgCh := newGroupACLPlatform(t, transport)

	// 1. Non-owner clicking card button in allowed group MUST be blocked even when group_allow_from="*".
	groupCardEv := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_member1"},
			Action:   &callback.CallBackAction{Value: map[string]any{"action": "askq:approve"}},
			Context:  &callback.Context{OpenChatID: "oc_allowed_group", OpenMessageID: "om_card1"},
		},
	}
	if _, err := ip.onCardAction(groupCardEv); err != nil {
		t.Fatalf("onCardAction error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "non-owner card click in allowed group")

	// 2. Owner clicking decision card in P2P chat MUST still work even though allow_chat narrows groups.
	ownerP2PCardEv := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_owner"},
			Action:   &callback.CallBackAction{Value: map[string]any{"action": "askq:option_a"}},
			Context:  &callback.Context{OpenChatID: "oc_p2p", OpenMessageID: "om_card2"},
		},
	}
	if _, err := ip.onCardAction(ownerP2PCardEv); err != nil {
		t.Fatalf("onCardAction error = %v", err)
	}
	got := waitAnyMessage(t, msgCh, time.Second, "owner card click in P2P")
	if got.UserID != "ou_owner" {
		t.Fatalf("got UserID=%q, want ou_owner", got.UserID)
	}

	// 3. Owner clicking card in an unallowed group chat MUST be dropped.
	otherGroupCardEv := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_owner"},
			Action:   &callback.CallBackAction{Value: map[string]any{"action": "askq:option_a"}},
			Context:  &callback.Context{OpenChatID: "oc_other_group", OpenMessageID: "om_card3"},
		},
	}
	if _, err := ip.onCardAction(otherGroupCardEv); err != nil {
		t.Fatalf("onCardAction error = %v", err)
	}
	waitNoMessage(t, msgCh, 150*time.Millisecond, "owner card click in unauthorized group")
}
