package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

type crmRoundTrip func(*http.Request) (*http.Response, error)

func (fn crmRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type crmRequest struct {
	method, url, auth, contentType, body string
}

type crmNotice struct {
	idType, id, text string
}

type crmFixture struct {
	*Platform
	requests chan crmRequest
	notices  chan crmNotice
	release  chan struct{}
}

func newCRMFixture(t *testing.T, status int, response string) *crmFixture {
	t.Helper()
	f := &crmFixture{
		Platform: &Platform{platformName: "feishu", appID: "cli_xxx"},
		requests: make(chan crmRequest, 8),
		notices:  make(chan crmNotice, 8),
		release:  make(chan struct{}),
	}
	t.Cleanup(func() { close(f.release) })
	f.configureCRM(func(key string) string {
		switch key {
		case "CRM_BRIDGE_BASE_URL":
			return "https://gateway.invalid/bridge/"
		case "CRM_BRIDGE_WORKSPACE_TOKENS":
			return `{"ou_allowed":"workspace-a","ou_other":"workspace-b","on_user":"workspace-c"}`
		}
		return ""
	})
	if f.crm == nil {
		t.Fatal("valid CRM configuration did not enable callbacks")
	}
	f.crm.client.Transport = crmRoundTrip(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		f.requests <- crmRequest{req.Method, req.URL.String(), req.Header.Get("Authorization"), req.Header.Get("Content-Type"), string(body)}
		select {
		case <-f.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	f.crm.notify = func(_ context.Context, idType, id, text string) error {
		f.notices <- crmNotice{idType, id, text}
		return nil
	}
	return f
}

func crmClick(t *testing.T, p *Platform, ev *callback.CardActionTriggerEvent, key core.MsgKey) {
	t.Helper()
	done := make(chan *callback.CardActionTriggerResponse, 1)
	go func() {
		resp, err := p.onCardAction(ev)
		if err != nil {
			resp = nil
		}
		done <- resp
	}()
	select {
	case resp := <-done:
		if resp == nil || resp.Card != nil || resp.Toast == nil || resp.Toast.Content != p.welcomeI18n().T(key) {
			t.Fatalf("expected toast %s, got %+v", key, resp)
		}
	case <-time.After(time.Second):
		t.Fatal("callback did not return while the gateway was blocked")
	}
}

func (f *crmFixture) finish(t *testing.T) (crmRequest, crmNotice) {
	t.Helper()
	var req crmRequest
	select {
	case req = <-f.requests:
		f.release <- struct{}{}
	case <-time.After(time.Second):
		t.Fatal("gateway never called")
	}
	select {
	case notice := <-f.notices:
		return req, notice
	case <-time.After(time.Second):
		t.Fatal("no private feedback")
	}
	return crmRequest{}, crmNotice{}
}

func (f *crmFixture) assertIdle(t *testing.T) {
	t.Helper()
	select {
	case <-f.requests:
		t.Fatal("unexpected submission")
	case <-f.notices:
		t.Fatal("unexpected notification")
	case <-time.After(10 * time.Millisecond):
	}
}

func TestCRMRecognitionAndDecisionPassthrough(t *testing.T) {
	for _, value := range []string{
		`{"draft_id":"d","mode":"commit"}`, `{"draft_id":"d","mode":"followup_only"}`,
		`{"draft_id":"d","mode":"discard"}`, `{"crm_plugin":true}`, `{"type":"crm_followup"}`,
	} {
		if !isCRMAction(formSubmitCallback(t, value, "", "{}").Event.Action) {
			t.Errorf("CRM marker missed in %s", value)
		}
	}
	f := newCRMFixture(t, 200, "{}")
	for _, p := range []*Platform{f.Platform, {platformName: "feishu"}} {
		calls := make(chan navCall, 1)
		p.cardNavHandler = func(action, session string) *core.Card {
			calls <- navCall{action, session}
			return core.NewCard().Title("已决定", "green").Build()
		}
		ev := formSubmitCallback(t, `{"action":"act:/decision-form d7","session_key":"feishu:oc_test_chat:ou_allowed","card_schema":"2"}`, "decision_d7_submit", `{"choice":"1"}`)
		resp, err := p.onCardAction(ev)
		if err != nil || resp == nil || resp.Card == nil || !strings.Contains(plainJSON(resp.Card.Data), "已决定") {
			t.Fatalf("decision response %+v, err %v", resp, err)
		}
		if got := <-calls; got != (navCall{`act:/decision-form d7 {"choice":"1"}`, "feishu:oc_test_chat:ou_allowed"}) {
			t.Fatalf("decision changed: %+v", got)
		}
	}
	f.assertIdle(t)
}

func TestCRMDisabledAndMissingWorkspace(t *testing.T) {
	ev := formSubmitCallback(t, `{"owner":"ou_allowed","draft_id":"d","mode":"discard"}`, "", "{}")
	p := &Platform{}
	p.configureCRM(func(key string) string {
		if key != "CRM_BRIDGE_BASE_URL" {
			t.Fatal("read workspace mapping while disabled")
		}
		return ""
	})
	crmClick(t, p, ev, core.MsgCRMDisabled)
	f := newCRMFixture(t, 200, "{}")
	delete(f.crm.tokens, "ou_allowed")
	crmClick(t, f.Platform, ev, core.MsgCRMDisabled)
	f.assertIdle(t)
}

func TestCRMRefusesForeignOrUnownedDraft(t *testing.T) {
	f := newCRMFixture(t, 200, "{}")
	for _, value := range []string{
		`{"draft_id":"d","mode":"discard","owner":"ou_other"}`,
		`{"draft_id":"d","mode":"discard","session_key":"feishu:oc_test_chat:ou_other","owner":"ou_allowed"}`,
		`{"draft_id":"d","mode":"discard","owner_union_id":"on_other"}`,
		`{"draft_id":"d","mode":"discard","session_key":"feishu:oc_test_chat"}`,
		`{"draft_id":"d","mode":"discard"}`,
	} {
		crmClick(t, f.Platform, formSubmitCallback(t, value, "", "{}"), core.MsgCRMDenied)
	}
	ev := formSubmitCallback(t, `{"draft_id":"d","mode":"commit","owner":"ou_allowed"}`, "", "{}")
	crmClick(t, f.Platform, ev, core.MsgCRMInvalid)
	ev.Event.Action.Value["explicit_confirm"] = true
	f.allowFrom = "ou_other"
	crmClick(t, f.Platform, ev, core.MsgCRMDenied)
	f.assertIdle(t)
}

func TestCRMSelectAndCommit(t *testing.T) {
	f := newCRMFixture(t, 200, `{"ok":true,"result":{"followup_no":"F-42"}}`)
	selectEvent := formSubmitCallback(t, `{"crm_plugin":true,"draft_id":"d","owner":"ou_allowed"}`, crmEntity, "{}")
	selectEvent.Event.Action.Tag = "select_static"
	selectEvent.Event.Action.Option = "cached"
	crmClick(t, f.Platform, selectEvent, core.MsgCRMSelected)
	f.assertIdle(t)

	ev := formSubmitCallback(t, `{"draft_id":"d","mode":"commit","explicit_confirm":true,"owner_open_id":"ou_allowed","union_id":"on_user","overrides":{"note":"keep","union_id":"on_user"},"extra":[{"union_id":"on_user","other":true}]}`, "confirm", `{"selected_entity_key":"form","unrelated":"ignore"}`)
	ev.EventReq = &larkevent.EventReq{Body: []byte(`{"event":{"operator":{"open_id":"ou_allowed","union_id":"on_user"}}}`)}
	before := plainJSON(ev.Event.Action.Value)
	crmClick(t, f.Platform, ev, core.MsgCRMProcessing)
	req, notice := f.finish(t)
	if req.method != "POST" || req.url != "https://gateway.invalid/bridge/api/plugin/work-partner/v1/tools/call" ||
		req.contentType != "application/json" || req.auth != "Bearer workspace-a" {
		t.Fatal("wrong method, endpoint, content type or workspace")
	}
	want := map[string]any{"tool": "crm_commit_followup", "arguments": map[string]any{
		"draft_id": "d", "mode": "commit", "explicit_confirm": true, "owner_open_id": "ou_allowed",
		"overrides": map[string]any{"note": "keep", crmEntity: "form"}, "extra": []any{map[string]any{"other": true}},
	}}
	var got map[string]any
	if err := json.Unmarshal([]byte(req.body), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected request body %s", req.body)
	}
	if before != plainJSON(ev.Event.Action.Value) {
		t.Fatal("callback values mutated")
	}
	if notice.idType != "open_id" || notice.id != "ou_allowed" || !strings.Contains(notice.text, "F-42") || !strings.Contains(notice.text, "30 分钟内可撤回") {
		t.Fatalf("feedback %+v", notice)
	}
	f.assertIdle(t)
}

func TestCRMSelectionIsolationAndFallback(t *testing.T) {
	f := newCRMFixture(t, 200, `{"code":0,"data":{"deduped":true,"followup_id":1234567890123456789}}`)
	ev := formSubmitCallback(t, `{"draft_id":"d","session_key":"feishu:oc_test_chat:ou_allowed"}`, crmEntity, "{}")
	ev.Event.Action.Tag = "select_static"
	ev.Event.Action.Option = "cached"
	crmClick(t, f.Platform, ev, core.MsgCRMSelected)
	for _, tc := range []struct {
		draft, user, workspace string
		cached                 bool
	}{
		{"d", "ou_other", "workspace-b", false},
		{"d2", "ou_allowed", "workspace-a", false},
		{"d", "ou_allowed", "workspace-a", true},
		{"d", "ou_allowed", "workspace-a", false},
	} {
		button := formSubmitCallback(t, `{"mode":"followup_only"}`, "", "{}")
		button.Event.Operator.OpenID = tc.user
		button.Event.Action.Value["draft_id"] = tc.draft
		button.Event.Action.Value["owner"] = tc.user
		crmClick(t, f.Platform, button, core.MsgCRMProcessing)
		req, notice := f.finish(t)
		if strings.Contains(req.body, `"selected_entity_key":"cached"`) != tc.cached || req.auth != "Bearer "+tc.workspace {
			t.Fatal("wrong selection or workspace")
		}
		if notice.id != tc.user || !strings.Contains(notice.text, "无需重复提交") || !strings.Contains(notice.text, "1234567890123456789") {
			t.Fatalf("feedback %+v", notice)
		}
	}
}

func TestCRMUnionOperatorAndFeedback(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   core.MsgKey
	}{
		{200, `{"success":true}`, core.MsgCRMDiscarded},
		{200, `{"ok":true,"result":{"ok":false,"error":"private"}}`, core.MsgCRMFailed},
		{500, `{"message":"private"}`, core.MsgCRMFailed},
		{200, `{}`, core.MsgCRMFailed},
	} {
		f := newCRMFixture(t, tc.status, tc.body)
		ev := formSubmitCallback(t, `{"crm_followup":true,"draft_id":"d","mode":"discard","owner_union_id":"on_user"}`, "", "{}")
		ev.Event.Operator.OpenID = ""
		ev.EventReq = &larkevent.EventReq{Body: []byte(`{"event":{"operator":{"union_id":"on_user"}}}`)}
		crmClick(t, f.Platform, ev, core.MsgCRMProcessing)
		req, notice := f.finish(t)
		if req.auth != "Bearer workspace-c" || strings.Contains(req.body, "union_id") || !strings.Contains(req.body, `"mode":"discard"`) {
			t.Fatal("incorrect union operator mapping or arguments")
		}
		if notice != (crmNotice{"union_id", "on_user", f.welcomeI18n().T(tc.want)}) {
			t.Fatalf("feedback %+v", notice)
		}
	}
}
