package feishu

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/chenhg5/cc-connect/core"
)

func (b *crmBridge) call(token string, args map[string]any) (core.MsgKey, string) {
	body, err := json.Marshal(map[string]any{
		"tool":      "crm_commit_followup",
		"arguments": args,
	})
	if err != nil {
		slog.Warn("CRM: cannot encode tool arguments")
		return core.MsgCRMFailed, ""
	}
	req, err := http.NewRequest(http.MethodPost, b.endpoint, bytes.NewReader(body))
	if err != nil {
		slog.Warn("CRM: cannot create gateway request")
		return core.MsgCRMFailed, ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := b.client.Do(req)
	if err != nil {
		slog.Warn("CRM: gateway request failed")
		return core.MsgCRMFailed, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("CRM: gateway rejected request", "status", resp.StatusCode)
		return core.MsgCRMFailed, ""
	}
	const maxBody = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	var result crmResult
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err != nil || len(data) > maxBody || !json.Valid(data) || decoder.Decode(&result) != nil {
		slog.Warn("CRM: invalid gateway response")
		return core.MsgCRMFailed, ""
	}
	return result.feedback(args["mode"] == "discard")
}

type crmResult struct {
	OK         *bool      `json:"ok"`
	Success    *bool      `json:"success"`
	Error      any        `json:"error"`
	Code       any        `json:"code"`
	Status     string     `json:"status"`
	Duplicate  bool       `json:"duplicate"`
	Deduped    bool       `json:"deduped"`
	FollowupNo any        `json:"followup_no"`
	FollowupID any        `json:"followup_id"`
	Result     *crmResult `json:"result"`
	Data       *crmResult `json:"data"`
}

// Only return a short record identifier. Gateway messages and errors may
// contain private data and must never be relayed to the chat or logs.
var crmNumber = regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`)

func (r *crmResult) feedback(discard bool) (core.MsgKey, string) {
	var success, duplicate bool
	var number string
	for r != nil {
		if (r.OK != nil && !*r.OK) || (r.Success != nil && !*r.Success) ||
			(r.Error != nil && r.Error != "" && r.Error != false) {
			return core.MsgCRMFailed, ""
		}
		switch r.Code {
		case nil, json.Number("0"), "0", "OK":
		default:
			return core.MsgCRMFailed, ""
		}
		success = success || r.OK != nil || r.Success != nil || r.Code != nil
		duplicate = duplicate || r.Duplicate || r.Deduped
		switch r.Status {
		case "":
		case "ok", "success", "committed", "discarded":
			success = true
		case "duplicate", "deduped", "already_committed":
			duplicate = true
		default:
			return core.MsgCRMFailed, ""
		}
		for _, field := range []any{r.FollowupNo, r.FollowupID} {
			id, _ := field.(string)
			if n, numeric := field.(json.Number); numeric {
				id = n.String()
			}
			if crmNumber.MatchString(id) {
				number = id
				break
			}
		}
		if r.Result != nil {
			r = r.Result
		} else {
			r = r.Data
		}
	}
	switch {
	case discard && (success || duplicate):
		return core.MsgCRMDiscarded, ""
	case duplicate:
		return core.MsgCRMDuplicate, number
	case success || number != "":
		return core.MsgCRMSaved, number
	default:
		return core.MsgCRMFailed, ""
	}
}
