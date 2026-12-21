package feishu

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

const crmEntity = "selected_entity_key"

type crmBridge struct {
	endpoint string
	tokens   map[string]string
	client   *http.Client
	notify   func(context.Context, string, string, string) error
	choices  sync.Map // crmDraft -> *string, expiring independently
}

type crmDraft struct {
	id, operator string
}

func (p *Platform) configureCRM(getenv func(string) string) {
	base := strings.TrimSpace(getenv("CRM_BRIDGE_BASE_URL"))
	if base == "" {
		return
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		slog.Warn("CRM disabled: invalid gateway address")
		return
	}
	var tokens map[string]string
	if json.Unmarshal([]byte(getenv("CRM_BRIDGE_WORKSPACE_TOKENS")), &tokens) != nil || len(tokens) == 0 {
		slog.Warn("CRM disabled: missing or invalid workspace mapping")
		return
	}
	p.crm = &crmBridge{
		endpoint: u.JoinPath("api/plugin/work-partner/v1/tools/call").String(),
		tokens:   tokens,
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		notify: func(ctx context.Context, idType, id, text string) error {
			body, err := json.Marshal(map[string]string{"text": text})
			if err != nil {
				return err
			}
			return p.sendPrivateMessage(ctx, idType, id, larkim.MsgTypeText, string(body), "crm")
		},
	}
}

func crmMode(mode any) bool {
	switch mode {
	case "commit", "followup_only", "discard":
		return true
	}
	return false
}

func isCRMAction(a *callback.CallBackAction) bool {
	v := a.Value
	if _, ok := v["draft_id"]; ok && (crmMode(v["mode"]) || (a.Tag == "select_static" && a.Name == crmEntity)) {
		return true
	}
	for _, marker := range []string{"crm_plugin", "crm_followup"} {
		if _, ok := v[marker]; ok || v["action"] == marker || v["type"] == marker {
			return true
		}
	}
	return false
}

// The SDK's callback.Operator omits union_id. Only the original WebSocket
// event can supply it, never action.value or the submitted form.
func crmOperator(ev *callback.CardActionTriggerEvent) (openID, unionID string) {
	if ev.Event.Operator != nil {
		openID = ev.Event.Operator.OpenID
	}
	if ev.EventReq != nil && len(ev.EventReq.Body) != 0 {
		var raw struct {
			Event struct {
				Operator struct {
					UnionID string `json:"union_id"`
				} `json:"operator"`
			} `json:"event"`
		}
		if err := json.Unmarshal(ev.EventReq.Body, &raw); err != nil {
			slog.Warn("CRM: malformed operator event")
			return "", ""
		}
		unionID = raw.Event.Operator.UnionID
	}
	return openID, unionID
}

// Never infer ownership from sessionKeyFromCardAction's fallback: that key
// belongs to the clicker. Every supplied owner must agree with the operator.
func (p *Platform) ownsCRMDraft(v map[string]any, openID, unionID string) bool {
	session, _ := v["session_key"].(string)
	owner := p.cardOwner(session)
	if owner != "" && owner != openID {
		return false
	}
	matched := owner != ""
	for _, key := range []string{cardOwnerKey, "owner_open_id", "open_id", "owner_union_id", "union_id"} {
		raw, exists := v[key]
		if !exists {
			continue
		}
		id, ok := raw.(string)
		if !ok || id == "" {
			return false
		}
		switch key {
		case "owner_union_id", "union_id":
			if id != unionID {
				return false
			}
		case cardOwnerKey:
			if id != openID && id != unionID {
				return false
			}
		default:
			if id != openID {
				return false
			}
		}
		matched = true
	}
	return matched
}

func (p *Platform) onCRMAction(ev *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
	i := p.welcomeI18n()
	toast := func(kind string, key core.MsgKey) *callback.CardActionTriggerResponse {
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: kind, Content: i.T(key)}}
	}
	b := p.crm
	if b == nil {
		return toast("warning", core.MsgCRMDisabled)
	}
	a := ev.Event.Action
	if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
		if app := ev.EventV2Base.Header.AppID; app != "" && p.appID != "" && app != p.appID {
			return toast("warning", core.MsgCRMDenied)
		}
	}
	openID, unionID := crmOperator(ev)
	idType, id := larkim.CreateMessageV1ReceiveIDTypeOpenId, openID
	if id == "" {
		idType, id = larkim.CreateMessageV1ReceiveIDTypeUnionId, unionID
	}
	if id == "" || !core.AllowList(p.allowFrom, id) || !p.ownsCRMDraft(a.Value, openID, unionID) {
		return toast("warning", core.MsgCRMDenied)
	}
	token := b.tokens[id]
	if token == "" && unionID != "" {
		token = b.tokens[unionID]
	}
	if strings.TrimSpace(token) == "" {
		return toast("warning", core.MsgCRMDisabled)
	}
	draft, _ := a.Value["draft_id"].(string)
	if strings.TrimSpace(draft) == "" {
		return toast("warning", core.MsgCRMInvalid)
	}
	key := crmDraft{draft, id}
	if a.Tag == "select_static" {
		selected := a.Option
		if a.Name != crmEntity || strings.TrimSpace(selected) == "" {
			return toast("warning", core.MsgCRMInvalid)
		}
		b.choices.Store(key, &selected)
		time.AfterFunc(30*time.Minute, func() { b.choices.CompareAndDelete(key, &selected) })
		return toast("info", core.MsgCRMSelected)
	}
	mode, _ := a.Value["mode"].(string)
	if a.Tag != "button" || !crmMode(mode) || (mode == "commit" && a.Value["explicit_confirm"] != true) {
		return toast("warning", core.MsgCRMInvalid)
	}
	choice, _ := b.choices.Load(key)
	args := crmArguments(a, choice)
	if args == nil {
		return toast("warning", core.MsgCRMInvalid)
	}
	if unionID != "" && args[cardOwnerKey] == unionID {
		delete(args, cardOwnerKey)
	}
	go func() {
		result, number := b.call(token, args)
		if result != core.MsgCRMFailed && choice != nil {
			b.choices.CompareAndDelete(key, choice)
		}
		text := i.T(result)
		if result == core.MsgCRMSaved || result == core.MsgCRMDuplicate {
			text = strings.Join(strings.Fields(i.Tf(result, number)), " ")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.notify(ctx, idType, id, text); err != nil {
			slog.Warn("CRM: private notification failed")
		}
	}()
	return toast("info", core.MsgCRMProcessing)
}

// Clone the JSON tree so a background submission cannot mutate a shared
// callback or forward a union_id supplied inside an override.
func crmCopy(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			if key != "union_id" && key != "owner_union_id" {
				out[key] = crmCopy(child)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for k, child := range v {
			out[k] = crmCopy(child)
		}
		return out
	}
	return value
}

func crmArguments(a *callback.CallBackAction, cached any) map[string]any {
	args := crmCopy(a.Value).(map[string]any)
	var selected string
	if value, ok := a.FormValue[crmEntity]; ok {
		selected, _ = value.(string)
		if strings.TrimSpace(selected) == "" {
			return nil
		}
	} else if choice, ok := cached.(*string); ok {
		selected = *choice
	}
	if selected != "" {
		overrides, ok := args["overrides"].(map[string]any)
		if !ok {
			if args["overrides"] != nil {
				return nil
			}
			overrides = make(map[string]any)
			args["overrides"] = overrides
		}
		overrides[crmEntity] = selected
	}
	return args
}
