package orca

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type itemDecision struct {
	Instance string
	Number   int
	UID, Ask string
	Index    int
	Legacy   bool
}

type itemReceipt struct {
	Item                      itemDecision
	MessageID, Binding, After string
	Version                   int
	Started                   int64
}

type itemChange struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	At   int64  `json:"at"`
	Data struct {
		From, To string
		Ask      json.RawMessage
	} `json:"data"`
}

func encodeDecision[T itemDecision | itemReceipt](v T) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	} // only structs of scalar fields
	return string(b)
}

func decisionText(d core.Decision) string {
	return "【决定】" + d.Question + "：" + d.ChosenLabel()
}

func (a *Agent) decisionInstance() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{a.orcaHome, a.botID, a.senderID, a.dataDir}, "\x00"))))
}

func decisionBinding(d core.Decision) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{d.Project, d.SessionKey, d.MessageID, d.ID, d.Tracking.Source, d.ChosenLabel()}, "\x00"))))
}

// Old cards have no source metadata. Only a still-open identical question
// predating the card may be used to reconstruct the binding.
func (a *Agent) LegacyDecisionSource(d core.Decision) string {
	if d.HasDefault || d.Form != nil || d.Multi || d.Checklist || d.Danger {
		return ""
	}
	m := decisionItemTagRe.FindStringSubmatch(decisionText(d))
	if len(m) != 2 {
		return ""
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return ""
	}
	return encodeDecision(itemDecision{Instance: a.decisionInstance(), Number: n, Legacy: true})
}

func (ref *itemDecision) matches(i *orcaItem, d core.Decision) bool {
	if i.Number != ref.Number || i.UID == "" || i.Status != "needs_you" || i.Question == nil || i.Question.EventID == "" || i.LastEventID == "" || i.Version < 1 || d.ChosenLabel() == "" {
		return false
	}
	if ref.Legacy {
		if i.LastActivityAt <= 0 || i.LastActivityAt > d.CreatedAt.UnixMilli() {
			return false
		}
		ref.UID, ref.Ask = i.UID, i.Question.EventID
	} else if i.UID != ref.UID || i.Question.EventID != ref.Ask {
		return false
	}
	for idx, q := range buildUserQuestions(i) {
		if (!ref.Legacy && idx != ref.Index) || q.Question != d.Question || len(q.Options) != len(d.Options) {
			continue
		}
		match := true
		for k, opt := range q.Options {
			if d.Options[k] != opt.Label {
				match = false
				break
			}
		}
		if match {
			ref.Index = idx
			return true
		}
	}
	return false
}

func (a *Agent) SubmitDecision(ctx context.Context, d core.Decision) (string, core.MsgKey) {
	var ref itemDecision
	if d.Tracking == nil || json.Unmarshal([]byte(d.Tracking.Source), &ref) != nil || ref.Instance != a.decisionInstance() || ref.Number <= 0 {
		return "", core.MsgDecisionStale
	}
	c := a.client()
	i, err := c.showItem(ctx, ref.Number)
	if err != nil {
		return "", core.MsgDecisionRejected
	}
	if i.Owner.BotID != a.botID || (i.Assignee.BotID != "" && i.Assignee.BotID != a.botID) || !ref.matches(i, d) {
		return "", core.MsgDecisionStale
	}
	r := itemReceipt{Item: ref, After: i.LastEventID, Version: i.Version, Started: a.now().UnixMilli(), Binding: decisionBinding(d)}
	req := sendMessageReq{BotID: a.botID, From: a.senderID, Type: "handoff", Subject: fmt.Sprintf("飞书卡片决策 #%d", ref.Number), Body: decisionSyncInstruction(decisionText(d)+d.Actor.Line(), i.Number, i), ItemNumber: ref.Number}
	raw, err := c.runner.Run(ctx, append(messageArgs(req), "--json"), []byte(req.Body))
	var exit *execExitError
	if errors.As(err, &exit) {
		raw = exit.stdout
	}
	var env orcaEnvelope
	if json.Unmarshal(raw, &env) != nil || env.OK == nil {
		return "", core.MsgDecisionUnconfirmed
	}
	if !*env.OK {
		return "", core.MsgDecisionRejected
	}
	var receipt struct {
		MessageID string `json:"messageId"`
		Message   struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	if err != nil || json.Unmarshal(env.Result, &receipt) != nil {
		return "", core.MsgDecisionUnconfirmed
	}
	r.MessageID = strings.TrimSpace(receipt.MessageID)
	if r.MessageID == "" {
		r.MessageID = strings.TrimSpace(receipt.Message.ID)
	}
	if r.MessageID == "" {
		return "", core.MsgDecisionUnconfirmed
	}
	a.mu.Lock()
	p := a.poller
	a.mu.Unlock()
	p.notify()
	return encodeDecision(r), core.MsgDecisionAccepted
}

// DecisionStatus reads only the item event suffix after the pre-submit
// snapshot. A new ask, reopening, or reassignment invalidates this operation.
// The completing actor's chat can differ from the question's chat.
func (a *Agent) DecisionStatus(ctx context.Context, d core.Decision) core.MsgKey {
	var r itemReceipt
	if d.Tracking == nil || d.Tracking.Finished || json.Unmarshal([]byte(d.Tracking.Receipt), &r) != nil || r.Item.Instance != a.decisionInstance() || r.Binding != decisionBinding(d) || r.MessageID == "" || r.After == "" || r.Item.UID == "" || r.Item.Ask == "" {
		return core.MsgDecisionStale
	}
	args := []string{"bot", "item", "show", strconv.Itoa(r.Item.Number), "--after", r.After, "--json"}
	raw, err := a.client().runner.Run(ctx, args, nil)
	var snapshot struct {
		Item   orcaItem
		Events []itemChange
	}
	if err != nil || decodeOrcaResult(raw, &snapshot) != nil {
		return core.MsgDecisionUnknown
	}
	i := snapshot.Item
	if i.UID == "" || i.Number == 0 || i.Owner.BotID == "" || i.Version < r.Version {
		return core.MsgDecisionUnknown
	}
	if i.Number != r.Item.Number || i.UID != r.Item.UID || i.Owner.BotID != a.botID || (i.Assignee.BotID != "" && i.Assignee.BotID != a.botID) || (i.Question != nil && i.Question.EventID != r.Item.Ask) {
		return core.MsgDecisionStale
	}
	status := r.transition(i, snapshot.Events)
	if a.now().Sub(time.UnixMilli(r.Started)) < a.turnTimeout && (status == core.MsgDecisionRunning || (i.Status == "needs_you" && status == core.MsgDecisionUnknown)) {
		return core.MsgDecisionAccepted
	}
	return status
}

func (r itemReceipt) transition(i orcaItem, events []itemChange) core.MsgKey {
	state := "needs_you"
	for _, event := range events {
		if event.ID == "" || event.ID == r.After || event.At < r.Started {
			return core.MsgDecisionUnknown
		}
		if len(event.Data.Ask) > 0 && string(event.Data.Ask) != "null" {
			return core.MsgDecisionStale
		}
		if event.Kind != "status" {
			continue
		}
		if event.Data.To == "needs_you" || state == "done" || state == "completed" || state == "cancelled" || state == "canceled" || state == "failed" || state == "error" {
			return core.MsgDecisionStale
		}
		if event.Data.From != state {
			return core.MsgDecisionUnknown
		}
		state = event.Data.To
	}
	if i.Status != state || len(events) == 0 || i.Version != r.Version+len(events) || i.LastEventID != events[len(events)-1].ID {
		return core.MsgDecisionUnknown
	}
	switch state {
	case "done", "completed":
		return core.MsgDecisionCompleted
	case "failed", "error":
		return core.MsgDecisionFailed
	case "cancelled", "canceled":
		return core.MsgDecisionCancelled
	case "in_progress", "working", "running":
		return core.MsgDecisionRunning
	default:
		return core.MsgDecisionUnknown
	}
}
