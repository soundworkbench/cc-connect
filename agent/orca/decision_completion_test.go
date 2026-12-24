package orca

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type decisionPlatform struct {
	engineStubPlatform
	nav     core.CardNavigationHandler
	updates []string
}

func (p *decisionPlatform) SetCardNavigationHandler(h core.CardNavigationHandler) { p.nav = h }

// SetCardClickHandlers makes every p.nav call a click by the admin user-a.
func (p *decisionPlatform) SetCardClickHandlers(h core.CardClickHandler, _ core.CardClickGuard) {
	p.nav = func(action, key string) *core.Card {
		return h(action, key, core.CardClick{UserID: "user-a", ChatID: "chat-a"})
	}
}

const testOrigin = "feishu:chat-a:user-a"

func (p *decisionPlatform) PatchCard(_ context.Context, id, key string, c *core.Card) error {
	if id != "card-1" || key != testOrigin {
		panic("wrong destination")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updates = append(p.updates, c.RenderText())
	return nil
}

func TestDecisionCrossChatCompletionWithoutAssistant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent, reads, listed atomic.Int32
		runner := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(3, len(args))], " ")
			switch {
			case strings.HasPrefix(cmd, "bot chats"):
				return []byte(`{"chats":[{"id":"home","home":true}]}`), nil
			case strings.HasPrefix(cmd, "bot work"):
				return []byte(`{"items":[]}`), nil
			case strings.HasPrefix(cmd, "agent send"):
				return []byte(`{"ok":true,"result":{}}`), nil
			case strings.HasPrefix(cmd, "agent read"):
				if reads.Add(1) == 1 || strings.Contains(cmd, "other") {
					return []byte(`{"state":"done","entries":[]}`), nil
				}
				return []byte(`{"state":"done","entries":[{"kind":"message","role":"assistant","text":"ok"}]}`), nil
			case cmd == "bot item list":
				if listed.Add(1) == 1 || sent.Load() > 0 {
					return []byte(`{"items":[]}`), nil
				}
				return []byte(`{"items":[{"number":21,"uid":"uid-a","lastEventId":"e8","status":"needs_you"}]}`), nil
			case cmd == "bot item show":
				if sent.Load() > 0 {
					return []byte(`{"item":{"number":21,"uid":"uid-a","version":4,"owner":{"botId":"bot-a"},"assignee":{"botId":"bot-a"},"status":"done","lastEventId":"e11","chat":{"id":"other"}},"events":[{"at":946684820000,"id":"e9","kind":"status","data":{"from":"needs_you","to":"in_progress"}},{"at":946684821000,"id":"e11","kind":"status","actor":{"botId":"bot-a","chatId":"elsewhere"},"data":{"from":"in_progress","to":"done"}}]}`), nil
				}
				return []byte(`{"item":{"number":21,"uid":"uid-a","version":2,"owner":{"botId":"bot-a"},"assignee":{"botId":"bot-a"},"status":"needs_you","lastEventId":"e8","chat":{"id":"other"},"question":{"eventId":"e8","decisions":[{"question":"Deploy?","replies":[{"label":"Yes"},{"label":"No"}]}]}}}`), nil
			case strings.HasPrefix(cmd, "orchestration send"):
				if !strings.Contains(strings.Join(args, " "), "--item 21") {
					return nil, fmt.Errorf("wrong item")
				}
				sent.Add(1)
				return []byte(`{"ok":true,"result":{"messageId":"msg-a","id":"msg-a","status":"sent"}}`), nil
			}
			return nil, fmt.Errorf("unexpected command %s", cmd)
		}}
		ag := newTestAgent(t, runner, map[string]any{"bot_id": "bot-a", "turn_timeout_sec": 1800, "poll_interval_ms": 1000, "item_poll_interval_ms": 5000, "work_poll_interval_ms": 5000})
		p := &decisionPlatform{}
		dir := t.TempDir()
		eng := core.NewEngine("example", ag, []core.Platform{p}, filepath.Join(dir, "sessions.json"), core.LangChinese)
		ds, err := core.NewDecisionStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		eng.SetDecisionStore(ds, 12)
		eng.SetAdminFrom("user-a")
		if err := eng.Start(); err != nil {
			t.Fatal(err)
		}
		defer eng.Stop()
		eng.ReceiveMessage(p, &core.Message{SessionKey: testOrigin, UserID: "user-a", Platform: "feishu", Content: "start", MessageID: "first", ReplyCtx: "ctx"})
		time.Sleep(12 * time.Second)
		synctest.Wait()
		if len(p.cards) != 1 || p.nav == nil {
			t.Fatalf("cards=%d nav=%v", len(p.cards), p.nav != nil)
		}
		var action string
		for _, el := range p.cards[0].Elements {
			if row, ok := el.(core.CardActions); ok {
				action = row.Buttons[0].Value
				break
			}
		}
		if p.nav(action, "feishu:chat-a:user-b") != nil || p.nav(action, "feishu:other:user-a") != nil {
			t.Fatal("foreign click accepted")
		}
		if action == "" || p.nav(action, testOrigin) == nil {
			t.Fatal("click not handled")
		}
		for range 16 {
			go p.nav(action, testOrigin)
		}
		synctest.Wait()
		if sent.Load() != 1 || len(p.updates) != 2 {
			t.Fatal("completion not visible at first observation")
		}
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		t.Logf("business=%d updates=%v sent=%v", sent.Load(), p.updates, p.sent)
		if reads.Load() > 6 || len(p.sent) != 1 || p.sent[0] != "ok" {
			t.Fatal("card used foreground chat or produced a duplicate reply")
		}
		if sent.Load() != 1 || len(p.updates) != 2 || !strings.Contains(p.updates[0], "受理") || !strings.Contains(p.updates[1], "已完成") {
			t.Fatal("expected one acceptance and one completion on original card")
		}
	})
}

const questionSnapshot = `{"item":{"number":21,"uid":"uid-a","version":2,"lastActivityAt":1,"owner":{"botId":"bot-a"},"status":"needs_you","lastEventId":"e8","question":{"eventId":"e7","decisions":[{"question":"Deploy?","replies":[{"label":"Yes"},{"label":"No"}]}]}}}`

func decisionFixture(a *Agent) core.Decision {
	ref := itemDecision{Instance: a.decisionInstance(), Number: 21, UID: "uid-a", Ask: "e7"}
	return core.Decision{Project: "fixture", ID: "choice", SessionKey: testOrigin, MessageID: "card-1", Question: "[#21] Deploy?", Options: []string{"Yes", "No"}, State: "answered", Chosen: 1, CreatedAt: time.Now(), ResolvedAt: time.Now(), Tracking: &core.DecisionTracking{Source: encodeDecision(ref)}}
}

func TestDecisionSubmissionRequiresBoundReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot, receipt string
		want                    core.MsgKey
		calls                   int
	}{
		{"ack", questionSnapshot, `{"ok":true,"result":{"message":{"id":"m"}}}`, core.MsgDecisionAccepted, 1},
		{"refused", questionSnapshot, `{"ok":false,"error":"private"}`, core.MsgDecisionRejected, 1},
		{"empty", questionSnapshot, `{"ok":true,"result":{}}`, core.MsgDecisionUnconfirmed, 1},
		{"transport", questionSnapshot, "", core.MsgDecisionUnconfirmed, 1},
		{"another bot", strings.ReplaceAll(questionSnapshot, "bot-a", "bot-b"), "", core.MsgDecisionStale, 0},
		{"replaced", strings.ReplaceAll(questionSnapshot, "uid-a", "uid-b"), "", core.MsgDecisionStale, 0},
		{"new question", strings.ReplaceAll(questionSnapshot, "e7", "e10"), "", core.MsgDecisionStale, 0},
		{"closed", strings.ReplaceAll(questionSnapshot, "needs_you", "done"), "", core.MsgDecisionStale, 0},
		{"modified option", strings.ReplaceAll(questionSnapshot, "No", "Later"), "", core.MsgDecisionStale, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			a := newTestAgent(t, &mockRunner{handler: func(args []string, body []byte) ([]byte, error) {
				if args[0] == "bot" {
					return []byte(tc.snapshot), nil
				}
				n++
				if !strings.Contains(strings.Join(args, " "), "--to bot:bot-a") || !strings.Contains(strings.Join(args, " "), "--item 21 --body-file - --json") || !strings.Contains(string(body), "Yes") {
					t.Fatal("bad handoff")
				}
				if !strings.Contains(string(body), "orca bot item set 21 --expected-version 2 --status in-progress") {
					t.Fatal("missing versioned first step")
				}
				if tc.receipt == "" {
					return nil, context.DeadlineExceeded
				}
				return []byte(tc.receipt), nil
			}}, map[string]any{"bot_id": "bot-a"})
			d := decisionFixture(a)
			r, got := a.SubmitDecision(t.Context(), d)
			if got != tc.want || n != tc.calls || (r != "") != (got == core.MsgDecisionAccepted) {
				t.Fatalf("got %s, calls=%d", got, n)
			}
			d.Tracking.Source = a.LegacyDecisionSource(d)
			if tc.name == "ack" {
				if _, got = a.SubmitDecision(t.Context(), d); got != tc.want {
					t.Fatal("legacy question not validated")
				}
			}
		})
	}
}

func statusSnapshot(state string) string {
	return fmt.Sprintf(`{"item":{"number":21,"uid":"uid-a","version":3,"owner":{"botId":"bot-a"},"status":%q,"lastEventId":"e9"},"events":[{"at":%d,"id":"e9","kind":"status","data":{"from":"needs_you","to":%q}}]}`, state, time.Now().UnixMilli(), state)
}

func TestDecisionStatusRejectsUnrelatedCompletion(t *testing.T) {
	var result string
	a := newTestAgent(t, &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if strings.Join(args, " ") != "bot item show 21 --after e8 --json" {
			t.Fatal("not scoped to submission baseline")
		}
		return []byte(result), nil
	}}, map[string]any{"bot_id": "bot-a"})
	d := decisionFixture(a)
	d.Tracking.Receipt = encodeDecision(itemReceipt{Item: itemDecision{Instance: a.decisionInstance(), Number: 21, UID: "uid-a", Ask: "e7"}, MessageID: "m", Binding: decisionBinding(d), After: "e8", Version: 2, Started: time.Now().Add(-time.Hour).UnixMilli()})
	for _, tc := range []struct {
		input string
		want  core.MsgKey
	}{
		{statusSnapshot("done"), core.MsgDecisionCompleted},
		{statusSnapshot("canceled"), core.MsgDecisionCancelled},
		{statusSnapshot("failed"), core.MsgDecisionFailed},
		{statusSnapshot("in_progress"), core.MsgDecisionRunning},
		{statusSnapshot("waiting"), core.MsgDecisionUnknown},
		{"{}", core.MsgDecisionUnknown},
		{strings.ReplaceAll(statusSnapshot("done"), "uid-a", "uid-b"), core.MsgDecisionStale},
		{strings.ReplaceAll(statusSnapshot("done"), "bot-a", "bot-b"), core.MsgDecisionStale},
		{strings.ReplaceAll(statusSnapshot("done"), "e9", "e8"), core.MsgDecisionUnknown},
		{strings.ReplaceAll(statusSnapshot("done"), `"from"`, `"ask":{},"from"`), core.MsgDecisionStale},
		{strings.ReplaceAll(statusSnapshot("done"), `"version":3`, `"version":6`), core.MsgDecisionUnknown},
	} {
		result = tc.input
		if got := a.DecisionStatus(t.Context(), d); got != tc.want {
			t.Fatalf("got %v want %v", got, tc.want)
		}
	}
	result = statusSnapshot("done")
	d.SessionKey = "feishu:chat-a:user-b"
	if a.DecisionStatus(t.Context(), d) != core.MsgDecisionStale {
		t.Fatal("accepted a receipt from another user")
	}
}

func TestDecisionTimeoutRecoveryWithoutResubmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var submits, state atomic.Int32
		runner := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
			if args[0] == "orchestration" {
				submits.Add(1)
				return []byte(`{"ok":true,"result":{"messageId":"sent"}}`), nil
			}
			if !strings.Contains(strings.Join(args, " "), "--after") {
				return []byte(questionSnapshot), nil
			}
			switch state.Load() {
			case 0:
				return []byte(statusSnapshot("in_progress")), nil
			case 1:
				return nil, fmt.Errorf("private failure")
			default:
				return []byte(statusSnapshot("done")), nil
			}
		}}
		a := newTestAgent(t, runner, map[string]any{"bot_id": "bot-a", "turn_timeout_sec": 1800})
		p := &decisionPlatform{}
		start := func(first bool) *core.Engine {
			ds, err := core.NewDecisionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if first {
				d := decisionFixture(a)
				if err := ds.Add(&d); err != nil {
					t.Fatal(err)
				}
			}
			e := core.NewEngine("fixture", a, []core.Platform{p}, filepath.Join(dir, "sessions.json"), core.LangChinese)
			e.SetDecisionStore(ds, 12)
			synctest.Wait()
			return e
		}
		eng := start(true)
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if len(p.updates) != 2 || !strings.Contains(p.updates[1], "仍在进行") {
			t.Fatalf("missing running state: %v", p.updates)
		}
		state.Store(1)
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(p.updates) != 3 || !strings.Contains(p.updates[2], "待核验") || strings.Contains(p.updates[2], "private") {
			t.Fatalf("bad unavailable state %v", p.updates)
		}
		if err := eng.Stop(); err != nil {
			t.Fatal(err)
		}
		state.Store(2)
		eng = start(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		if err := eng.Stop(); err != nil {
			t.Fatal(err)
		}
		eng = start(false)
		defer eng.Stop()
		if submits.Load() != 1 || len(p.updates) != 4 || !strings.Contains(p.updates[3], "已完成") {
			t.Fatalf("submits=%d updates=%v", submits.Load(), p.updates)
		}
		t.Log("one handoff, accepted → running → unverified → restart → completed once")
	})
}
