package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestReplyMarkdownNewlinesOnWire(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{1, 160} {
		body := strings.Repeat("**title**\n\n- *first*\n- `second`\n\n\n", n) + "end"
		var sent []string
		var settled string
		client := &http.Client{Transport: crmRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "tenant_access_token") {
				writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "mock"})
				return w.Result(), nil
			}
			var req struct {
				Content string
				Card    struct{ Data string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			if req.Card.Data != "" {
				card := parsePreviewJSON(t, req.Card.Data)
				if card["config"].(map[string]any)["streaming_mode"] != true {
					settled = previewElements(card)[0].(map[string]any)["content"].(string)
				}
			} else if strings.HasSuffix(r.URL.Path, "/messages") {
				card := parsePreviewJSON(t, req.Content)
				if card["schema"] == "2.0" {
					sent = append(sent, previewElements(card)[0].(map[string]any)["content"].(string))
				}
			}
			writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"card_id": "card", "message_id": "message"}})
			return w.Result(), nil
		})}
		p := &Platform{platformName: "feishu", useInteractiveCard: true, progressStyle: "compact", stepIcons: stepIconKeys{spinner: "fixture"}}
		p.client = lark.NewClient(t.Name(), "mock", lark.WithHttpClient(client))
		h := startStepFixturePreview(t, p)
		if err := p.SetPreviewBody(ctx, h, body); err != nil {
			t.Fatal(err)
		}
		if err := p.FinishSegmentedPreview(ctx, h, body); err != nil {
			t.Fatal(err)
		}
		if settled != body {
			t.Fatalf("preview changed %d bytes to %d", len(body), len(settled))
		}
		chunks := core.SplitMessageCodeFenceAware(body, 4000)
		for _, rc := range []any{replyContext{chatID: "chat"}, ownerDM("owner")} {
			sent = nil
			for _, chunk := range chunks {
				if err := p.Send(ctx, rc, chunk); err != nil {
					t.Fatal(err)
				}
			}
			if len(sent) != len(chunks) || strings.Join(sent, "") != body {
				t.Fatalf("%T: changed %d bytes in %d messages", rc, len(body), len(sent))
			}
		}
		postBody := body + strings.Repeat("\n\n|a|b|\n|---|---|\n|1|2|", 6)
		kind, raw := buildReplyContent(postBody)
		if kind != "post" {
			t.Fatalf("expected post, got %s", kind)
		}
		rows := parsePreviewJSON(t, raw)["zh_cn"].(map[string]any)["content"].([]any)
		if rows[0].([]any)[0].(map[string]any)["text"] != postBody {
			t.Fatal("post markdown changed")
		}
	}
}
