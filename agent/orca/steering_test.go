package orca

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func extractAgentSendText(args []string) (string, bool) {
	for _, arg := range args {
		if text, ok := strings.CutPrefix(arg, "--text="); ok {
			return text, true
		}
	}
	return "", false
}

func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func TestMidTurnSteerMergedIntoTurn1(t *testing.T) {
	var mu sync.Mutex
	var steerArgs []string
	var sent bool
	var steerAccepted bool
	var waitCalls int
	turn1Working := make(chan struct{}, 1)
	allowFinish := make(chan struct{})

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-steer-1", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				mu.Lock()
				if hasFlag(args, "--now") {
					steerArgs = append([]string(nil), args...)
					steerAccepted = true
					mu.Unlock()
					return mustEnvelope(t, map[string]any{
						"status": "accepted",
						"receipt": map[string]any{
							"v":             1,
							"kind":          "chat",
							"orcaSessionId": "home-steer-1",
							"requestId":     "req-steer-shared",
							"delivery":      "admitted_submitted",
						},
					}), nil
				}
				sent = true
				mu.Unlock()
				return mustEnvelope(t, map[string]any{
					"status": "accepted",
					"receipt": map[string]any{
						"requestId": "req-turn-1",
						"delivery":  "admitted_submitted",
					},
				}), nil
			case "agent wait":
				mu.Lock()
				waitCalls++
				mu.Unlock()
				<-allowFinish
				return mustEnvelope(t, map[string]any{
					"requestId":     "req-steer-shared",
					"orcaSessionId": "home-steer-1",
					"status":        "done",
					"turn":          "shared",
					"outcome":       "success",
				}), nil
			case "agent read":
				mu.Lock()
				started := sent
				steered := steerAccepted
				mu.Unlock()
				select {
				case <-allowFinish:
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "帮我分析下架构"},
							{"kind": "message", "role": "assistant", "text": "正在读代码。"},
							{"kind": "tool", "name": "Read", "state": "completed"},
							{"kind": "message", "role": "user", "text": "简短点，三行总结"},
							{"kind": "message", "role": "assistant", "text": "三行总结：1. 解耦 2. 可测 3. 零丢包。"},
						},
					}), nil
				default:
				}
				if !steered {
					// The first read is Send's baseline. Signal only after the turn starts.
					if !started {
						return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
					}

					select {
					case turn1Working <- struct{}{}:
					default:
					}
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "帮我分析下架构"},
							{"kind": "message", "role": "assistant", "text": "正在读代码。"},
							{"kind": "tool", "name": "Read", "state": "running"},
						},
					}), nil
				}
				return mustEnvelope(t, map[string]any{
					"state": "working",
					"entries": []map[string]any{
						{"kind": "message", "role": "user", "text": "帮我分析下架构"},
						{"kind": "message", "role": "assistant", "text": "正在读代码。"},
						{"kind": "tool", "name": "Read", "state": "completed"},
						{"kind": "message", "role": "user", "text": "简短点，三行总结"},
					},
				}), nil
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})

	// Verify Session implements core.AgentSessionSteerer.
	directSess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := directSess.(core.AgentSessionSteerer); !ok {
		t.Fatal("orca Session must implement core.AgentSessionSteerer")
	}
	_ = directSess.Close()

	p := &engineStubPlatform{}
	dataDir := t.TempDir()
	eng := core.NewEngine("partner-orca-steer", ag, []core.Platform{p}, filepath.Join(dataDir, "sessions.json"), core.LangChinese)
	eng.SetAdminFrom("ou_1")
	eng.SetDisplayConfig(core.DisplayCfg{Mode: "quiet", ProgressHistory: "append", HideAgentFooter: true})
	eng.SetStreamPreviewCfg(core.ProductStreamPreviewCfg())
	t.Cleanup(func() { _ = eng.Stop() })

	eng.ReceiveMessage(p, &core.Message{
		SessionKey: "feishu:oc_s:ou_1",
		Platform:   "feishu",
		MessageID:  "om_s1",
		UserID:     "ou_1",
		Content:    "帮我分析下架构",
		ReplyCtx:   "ctx",
	})

	select {
	case <-turn1Working:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Turn 1 to enter working state")
	}

	// Send mid-turn steer while Turn 1 is active.
	eng.ReceiveMessage(p, &core.Message{
		SessionKey: "feishu:oc_s:ou_1",
		Platform:   "feishu",
		MessageID:  "om_s2",
		UserID:     "ou_1",
		Content:    "简短点，三行总结",
		ReplyCtx:   "ctx",
	})

	// Wait until `orca agent send --now` is observed.
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		ok := steerAccepted && waitCalls > 0
		mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for mid-turn steer + agent wait")
		}
		time.Sleep(10 * time.Millisecond)
	}

	close(allowFinish)

	// Wait for the single merged final reply.
	deadline = time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.finished)
		p.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			p.mu.Lock()
			t.Fatalf("timed out waiting for merged reply; finished=%v sent=%v", p.finished, p.sent)
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	gotSteerArgs := append([]string(nil), steerArgs...)
	mu.Unlock()
	if !hasFlag(gotSteerArgs, "--now") {
		t.Fatalf("expected --now flag in steer args, got %v", gotSteerArgs)
	}
	gotText, ok := extractAgentSendText(gotSteerArgs)
	if !ok || !strings.Contains(gotText, "简短点，三行总结") {
		t.Fatalf("steer text = (%q, %v), want substring 简短点，三行总结", gotText, ok)
	}

	p.mu.Lock()
	finished := append([]string(nil), p.finished...)
	p.mu.Unlock()
	if len(finished) != 1 {
		t.Fatalf("expected 1 merged final reply, got %d: %v", len(finished), finished)
	}
	if !strings.Contains(finished[0], "三行总结：1. 解耦 2. 可测 3. 零丢包。") {
		t.Fatalf("final reply mismatch: %q", finished[0])
	}
}

// TestMidTurnSteer0540RaceTurn2NeverDropped reproduces the exact 05:40 race:
// `--now` arrives just before Turn 1 finishes -> Turn 1 finishes with assistant1
// and hits state="done" for several polls while Orca queues `--now` as Turn 2 ->
// pollTurn MUST NOT exit early on assistant1, must wait until `agent wait`
// confirms Turn 2 ("own") is done, flush assistant1 as progress, and deliver
// assistant2 with 0% drop.
func TestMidTurnSteer0540RaceTurn2NeverDropped(t *testing.T) {
	var mu sync.Mutex
	var phase int // 0=baseline, 1=turn1 working, 2=turn1 done (race window!), 3=turn2 working, 4=turn2 done
	var donePollsInRaceWindow int
	var waitStep int
	turn1Working := make(chan struct{}, 1)
	steerSent := make(chan struct{}, 1)
	raceWindowObserved := make(chan struct{}, 1)
	releaseTurn2Done := make(chan struct{})

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-race-0540", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				if hasFlag(args, "--now") {
					mu.Lock()
					phase = 2 // Turn 1 finishes right after --now arrives!
					mu.Unlock()
					select {
					case steerSent <- struct{}{}:
					default:
					}
					return mustEnvelope(t, map[string]any{
						"status": "accepted",
						"receipt": map[string]any{
							"v":             1,
							"kind":          "chat",
							"orcaSessionId": "home-race-0540",
							"requestId":     "req-race-0540",
							"delivery":      "admitted_queued",
						},
					}), nil
				}
				mu.Lock()
				phase = 1
				mu.Unlock()
				return mustEnvelope(t, map[string]any{
					"status": "accepted",
					"receipt": map[string]any{
						"requestId": "req-t1",
						"delivery":  "admitted_submitted",
					},
				}), nil
			case "agent wait":
				mu.Lock()
				waitStep++
				ws := waitStep
				mu.Unlock()
				if ws == 1 {
					// Simulate exit code 2 (`timed_out`, stage=queued) during the race window.
					payload := mustEnvelope(t, map[string]any{
						"requestId":     "req-race-0540",
						"orcaSessionId": "home-race-0540",
						"status":        "timed_out",
						"stage":         "queued",
					})
					return nil, &execExitError{exitCode: 2, stdout: payload, err: errors.New("exit status 2")}
				}
				// Wait until Turn 2 is actually done.
				<-releaseTurn2Done
				return mustEnvelope(t, map[string]any{
					"requestId":     "req-race-0540",
					"orcaSessionId": "home-race-0540",
					"status":        "done",
					"turn":          "own",
					"outcome":       "success",
				}), nil
			case "agent read":
				mu.Lock()
				ph := phase
				if ph == 2 {
					donePollsInRaceWindow++
					if donePollsInRaceWindow >= 4 {
						select {
						case raceWindowObserved <- struct{}{}:
						default:
						}
					}
				}
				mu.Unlock()

				switch ph {
				case 0:
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				case 1:
					select {
					case turn1Working <- struct{}{}:
					default:
					}
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "跑一下三网测试"},
							{"kind": "message", "role": "assistant", "text": "正在跑三网测试。"},
							{"kind": "tool", "name": "Bash", "state": "running"},
						},
					}), nil
				case 2:
					// Exact 05:40 race: Turn 1 is DONE and state="done", while req-race-0540 is still queued!
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "跑一下三网测试"},
							{"kind": "message", "role": "assistant", "text": "正在跑三网测试。"},
							{"kind": "tool", "name": "Bash", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "测试跑完了，三网均不丢包。"},
						},
					}), nil
				case 3:
					// Orca starts Turn 2 for the steered message.
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "跑一下三网测试"},
							{"kind": "message", "role": "assistant", "text": "正在跑三网测试。"},
							{"kind": "tool", "name": "Bash", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "测试跑完了，三网均不丢包。"},
							{"kind": "message", "role": "user", "text": "对比下几个协议"},
							{"kind": "tool", "name": "Bash", "state": "running"},
						},
					}), nil
				default:
					// Turn 2 finished!
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "跑一下三网测试"},
							{"kind": "message", "role": "assistant", "text": "正在跑三网测试。"},
							{"kind": "tool", "name": "Bash", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "测试跑完了，三网均不丢包。"},
							{"kind": "message", "role": "user", "text": "对比下几个协议"},
							{"kind": "tool", "name": "Bash", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "主力保持 AnyTLS，备用可选 VLESS + REALITY。"},
						},
					}), nil
				}
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Send("跑一下三网测试", "om_r1", nil, nil); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	select {
	case <-turn1Working:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Turn 1 working")
	}

	accepted, err := sess.(core.AgentSessionSteerer).Steer("对比下几个协议", "om_r2", nil, nil)
	if err != nil || !accepted {
		t.Fatalf("Steer() = (%v, %v), want (true, nil)", accepted, err)
	}

	// Wait until pollTurn has seen >=4 consecutive state="done" polls for Turn 1
	// during the race window, proving it did NOT prematurely emit EventResult!
	select {
	case <-raceWindowObserved:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for race window polls")
	}

	// Drain any events emitted so far and verify NO EventResult{Done: true} was emitted!
	drainDone := false
	var progressTexts []string
	for !drainDone {
		select {
		case ev := <-sess.Events():
			if ev.Type == core.EventResult && ev.Done {
				t.Fatalf("05:40 RACE BUG: pollTurn exited early on Turn 1 reply %q before Turn 2 even started!", ev.Content)
			}
			if ev.Type == core.EventProgress {
				progressTexts = append(progressTexts, ev.Content)
			}
		default:
			drainDone = true
		}
	}

	// Now advance to Turn 2 working, wait briefly, then Turn 2 done + release agent wait.
	mu.Lock()
	phase = 3
	mu.Unlock()
	time.Sleep(45 * time.Millisecond)

	mu.Lock()
	phase = 4
	mu.Unlock()
	close(releaseTurn2Done)

	events := collectTurnEvents(t, sess.Events(), 5*time.Second)
	var finalResult string
	for _, ev := range events {
		if ev.Type == core.EventProgress {
			progressTexts = append(progressTexts, ev.Content)
		}
		if ev.Type == core.EventResult && ev.Done {
			finalResult = ev.Content
		}
	}
	if finalResult != "主力保持 AnyTLS，备用可选 VLESS + REALITY。" {
		t.Fatalf("finalResult = %q, want Turn 2 reply", finalResult)
	}
	// Verify Turn 1's assistant1 was preserved on the progress card rather than dropped.
	sawTurn1InProgress := false
	for _, pt := range progressTexts {
		if strings.Contains(pt, "测试跑完了，三网均不丢包。") {
			sawTurn1InProgress = true
			break
		}
	}
	if !sawTurn1InProgress {
		t.Fatalf("expected Turn 1 reply to be flushed as EventProgress when Turn 2 started; progressTexts=%v", progressTexts)
	}
}

func TestSteerEdgeCasesAndWaitExitCodes(t *testing.T) {
	t.Run("idle_returns_false_nil", func(t *testing.T) {
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-idle", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		accepted, err := sess.(core.AgentSessionSteerer).Steer("hello while idle", "om_idle", nil, nil)
		if err != nil || accepted {
			t.Fatalf("Steer while idle = (%v, %v), want (false, nil)", accepted, err)
		}
	})

	t.Run("cli_error_returns_false_nil_and_does_not_wedge_turn", func(t *testing.T) {
		var mu sync.Mutex
		var sent, releaseDone bool
		turnWorking := make(chan struct{}, 1)
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-err-steer", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					if hasFlag(args, "--now") {
						return nil, errors.New("orca agent send: transient failure")
					}
					mu.Lock()
					sent = true
					mu.Unlock()
					return mustEnvelope(t, map[string]any{"status": "accepted"}), nil
				case "agent read":
					mu.Lock()
					started, done := sent, releaseDone
					mu.Unlock()
					// Send reads the baseline before submitting the prompt.
					// Signal turnWorking only once the poller sees that prompt.
					if !started {
						return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
					}
					if !done {
						select {
						case turnWorking <- struct{}{}:
						default:
						}
						return mustEnvelope(t, map[string]any{
							"state": "working",
							"entries": []map[string]any{
								{"kind": "message", "role": "user", "text": "任务一"},
							},
						}), nil
					}
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "任务一"},
							{"kind": "message", "role": "assistant", "text": "任务一完成。"},
						},
					}), nil
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Send("任务一", "om_e1", nil, nil); err != nil {
			t.Fatal(err)
		}
		<-turnWorking

		accepted, err := sess.(core.AgentSessionSteerer).Steer("追问失败", "om_e2", nil, nil)
		if err != nil || accepted {
			t.Fatalf("Steer on CLI error = (%v, %v), want (false, nil)", accepted, err)
		}

		// Turn 1 must still settle cleanly (inFlight was decremented on error).
		mu.Lock()
		releaseDone = true
		mu.Unlock()
		events := collectTurnEvents(t, sess.Events(), 3*time.Second)
		if len(events) == 0 || events[len(events)-1].Content != "任务一完成。" {
			t.Fatalf("Turn 1 did not finish cleanly after failed Steer: %+v", events)
		}
	})

	t.Run("wait_agent_request_decodes_nonzero_exit_json", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			exitCode int
			status   string
			extra    map[string]any
		}{
			{"timed_out_exit_2", 2, "timed_out", map[string]any{"stage": "turn_running"}},
			{"unproven_exit_1", 1, "unproven", map[string]any{"reason": "receipt_unavailable"}},
			{"fenced_exit_1", 1, "fenced", map[string]any{"reason": "context_replaced"}},
			{"refused_exit_1", 1, "refused", map[string]any{"reason": "rejected_before_turn"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := map[string]any{"requestId": "req-x", "status": tc.status}
				for k, v := range tc.extra {
					body[k] = v
				}
				payload := mustEnvelope(t, body)
				c := &orcaClient{
					runner: &mockRunner{
						handler: func(args []string, _ []byte) ([]byte, error) {
							return nil, &execExitError{
								exitCode: tc.exitCode,
								stdout:   payload,
								err:      fmt.Errorf("exit status %d", tc.exitCode),
							}
						},
					},
				}
				res, err := c.waitAgentRequest(context.Background(), "req-x", 10)
				if err != nil {
					t.Fatalf("waitAgentRequest(%s) returned error: %v", tc.name, err)
				}
				if res.Status != tc.status {
					t.Fatalf("status = %q, want %q", res.Status, tc.status)
				}
			})
		}
	})
}
