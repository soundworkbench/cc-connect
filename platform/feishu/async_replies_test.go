package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestAsyncRepliesOwnerDMOnly(t *testing.T) {
	for _, tc := range []struct {
		allow, admin string
		group        bool
		want         string
	}{
		{"ou_owner", "", false, "ou_owner"},
		{"ou_owner,ou_member", "ou_owner", false, "ou_owner"},
		{"*", "*", false, ""},
		{"ou_owner,ou_member", "", false, ""},
		{"ou_member", "ou_owner", false, ""},
		{"oc_group", "", false, ""},
		{"ou_owner", "", true, ""},
	} {
		p := &Platform{platformName: "feishu", allowFrom: tc.allow, groupOnly: tc.group}
		rc, ok := p.OwnerReplyContext(tc.admin)
		if ok != (tc.want != "") || (ok && rc != ownerDM(tc.want)) {
			t.Fatalf("owner resolution %+v: %v", tc, rc)
		}
	}
}

func TestAsyncRepliesSendByOpenID(t *testing.T) {
	var sent int
	client := &http.Client{Transport: crmRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "tenant_access_token") {
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "mock"})
		} else {
			var body struct {
				ID      string `json:"receive_id"`
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if r.URL.Query().Get("receive_id_type") != "open_id" || body.ID != "ou_owner" || !strings.Contains(body.Content, "answer") {
				t.Fatalf("unexpected DM route %+v", body)
			}
			sent++
			writeJSON(t, w, map[string]any{"code": 0})
		}
		return w.Result(), nil
	})}
	p := &Platform{platformName: "feishu", allowFrom: "ou_owner"}
	p.client = lark.NewClient("owner-dm-test", "mock", lark.WithHttpClient(client))
	rc, _ := p.OwnerReplyContext("")
	if err := p.Send(context.Background(), rc, "answer"); err != nil || sent != 1 {
		t.Fatalf("send count %d error %v", sent, err)
	}
}
