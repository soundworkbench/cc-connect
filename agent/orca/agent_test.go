package orca

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type recordedCall struct {
	args  []string
	stdin string
}

type mockRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(args []string, stdin []byte) ([]byte, error)
}

func (m *mockRunner) Run(_ context.Context, args []string, stdin []byte) ([]byte, error) {
	m.mu.Lock()
	cp := append([]string(nil), args...)
	m.calls = append(m.calls, recordedCall{args: cp, stdin: string(stdin)})
	h := m.handler
	m.mu.Unlock()
	if h == nil {
		return []byte(`{"ok":true,"result":{}}`), nil
	}
	return h(cp, stdin)
}

func (m *mockRunner) snapshotCalls() []recordedCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedCall, len(m.calls))
	copy(out, m.calls)
	return out
}

func mustEnvelope(t *testing.T, result any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"ok": true, "result": result})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func collectTurnEvents(t *testing.T, ch <-chan core.Event, timeout time.Duration) []core.Event {
	t.Helper()
	deadline := time.After(timeout)
	var out []core.Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
			if (ev.Type == core.EventResult && ev.Done) || ev.Type == core.EventError {
				return out
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn completion; collected %d events: %+v", len(out), out)
		}
	}
}

func newTestAgent(t *testing.T, runner cliRunner, extra map[string]any) *Agent {
	t.Helper()
	opts := map[string]any{
		"bot_id":                "e8b4c37a-28db-4a19-b089-db04d3364f18",
		"sender_id":             "feishu-bridge-partner",
		"poll_interval_ms":      15,
		"work_poll_interval_ms": 20,
		"item_poll_interval_ms": 25,
		"turn_timeout_sec":      5,
		"cc_data_dir":           t.TempDir(),
	}
	for k, v := range extra {
		opts[k] = v
	}
	raw, err := New(opts)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	a := raw.(*Agent)
	a.runnerOverride = runner
	t.Cleanup(func() { _ = a.Stop() })
	return a
}

func TestNewValidationAndRegistration(t *testing.T) {
	if _, err := core.CreateAgent("orca", map[string]any{}); err == nil {
		t.Fatal("expected error when bot_id is missing")
	}
	ag, err := core.CreateAgent("orca", map[string]any{"bot_id": "bot-123"})
	if err != nil {
		t.Fatalf("CreateAgent(orca) failed: %v", err)
	}
	if ag.Name() != "orca" {
		t.Fatalf("Name() = %q, want orca", ag.Name())
	}
	oa := ag.(*Agent)
	if oa.orcaBin != defaultOrcaBin || oa.orcaHome != defaultOrcaHome || oa.senderID != defaultSenderID {
		t.Fatalf("unexpected defaults: bin=%q home=%q sender=%q", oa.orcaBin, oa.orcaHome, oa.senderID)
	}
	if oa.pollInterval != defaultPollIntervalMs*time.Millisecond || oa.turnTimeout != defaultTurnTimeoutSec*time.Second {
		t.Fatalf("unexpected timing defaults: poll=%v timeout=%v", oa.pollInterval, oa.turnTimeout)
	}
	if oa.CLIDisplayName() != "Orca Bot" {
		t.Fatalf("CLIDisplayName = %q", oa.CLIDisplayName())
	}
}

func TestMultiStepToolProgressAndFinalReply(t *testing.T) {
	var readStep int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, stdin []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(2, len(args))], " ")
			switch cmd {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"bot": "伙伴助理",
					"chats": []map[string]any{
						{"id": "home-chat-1", "title": "Home", "home": true, "closed": false},
					},
				}), nil
			case "bot work":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				return []byte(`{"ok":true,"result":{"requestId":"req-1"}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				switch step {
				case 1: // baseline before Send
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "历史旧回复"},
						},
					}), nil
				case 2: // working: first progress sentence + read_file
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "历史旧回复"},
							{"kind": "message", "role": "user", "text": "帮我查构建状态"},
							{"kind": "message", "role": "assistant", "text": "我先读取构建配置。"},
							{"kind": "tool", "name": "read_file", "state": "running"},
						},
					}), nil
				case 3: // read_file completed + execute + search_web + invoke_subagent
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "历史旧回复"},
							{"kind": "message", "role": "user", "text": "帮我查构建状态"},
							{"kind": "message", "role": "assistant", "text": "我先读取构建配置。"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "接下来跑一次构建检查。"},
							{"kind": "tool", "name": "execute", "state": "completed"},
							{"kind": "tool", "name": "search_web", "state": "completed"},
							{"kind": "tool", "name": "invoke_subagent", "state": "completed"},
						},
					}), nil
				default: // done with final long markdown reply
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "历史旧回复"},
							{"kind": "message", "role": "user", "text": "帮我查构建状态"},
							{"kind": "message", "role": "assistant", "text": "我先读取构建配置。"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "接下来跑一次构建检查。"},
							{"kind": "tool", "name": "execute", "state": "completed"},
							{"kind": "tool", "name": "search_web", "state": "completed"},
							{"kind": "tool", "name": "invoke_subagent", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "构建检查全部通过：\n1. 编译无报错\n2. 单测全部绿灯"},
						},
					}), nil
				}
			default:
				return nil, fmt.Errorf("unexpected cmd: %v", args)
			}
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}
	if sess.CurrentSessionID() != "home-chat-1" {
		t.Fatalf("CurrentSessionID = %q, want home-chat-1", sess.CurrentSessionID())
	}

	if err := sess.Send("帮我查构建状态", "om_001", nil, nil); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	events := collectTurnEvents(t, sess.Events(), 3*time.Second)

	// Verify exact sequence:
	// mid-turn text -> EventProgress (never EventText!) -> read_file ->
	// mid-turn text -> EventProgress -> execute -> search_web -> invoke_subagent ->
	// final EventText -> EventResult
	wantTypes := []core.EventType{
		core.EventProgress,
		core.EventToolUse,
		core.EventProgress,
		core.EventToolUse,
		core.EventToolUse,
		core.EventToolUse,
		core.EventText,
		core.EventResult,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("got %d events, want %d:\n%+v", len(events), len(wantTypes), events)
	}
	for i, wt := range wantTypes {
		if events[i].Type != wt {
			t.Fatalf("event[%d].Type = %q, want %q (%+v)", i, events[i].Type, wt, events[i])
		}
	}
	if events[0].Content != "我先读取构建配置。" || events[0].ProgressID == "" {
		t.Fatalf("event[0] progress mismatch: %+v", events[0])
	}
	if events[2].Content != "接下来跑一次构建检查。" || events[2].ProgressID == "" {
		t.Fatalf("event[2] progress mismatch: %+v", events[2])
	}
	if events[6].Content != "构建检查全部通过：\n1. 编译无报错\n2. 单测全部绿灯" {
		t.Fatalf("final EventText mismatch: %+v", events[6])
	}

	// Verify tool Chinese labels and metadata
	wantLabels := map[int]string{
		1: "读取文件",
		3: "执行命令",
		4: "联网搜索",
		5: "启动子代理",
	}
	for idx, want := range wantLabels {
		ev := events[idx]
		if ev.Metadata["public_tool_progress"] != want || ev.Metadata["step_label"] != want {
			t.Fatalf("event[%d] metadata = %+v, want %q", idx, ev.Metadata, want)
		}
		if ev.ProgressID == "" {
			t.Fatalf("event[%d] missing ProgressID", idx)
		}
	}

	// Final EventResult must carry only the final reply (not old history or intermediate sentences).
	final := events[len(events)-1]
	if !final.Done || final.Content != "构建检查全部通过：\n1. 编译无报错\n2. 单测全部绿灯" {
		t.Fatalf("final EventResult = %+v", final)
	}

	// Ensure normal chat sends use `orca agent send` (never `orchestration send`
	// with inter-agent mail / broken `[Reply: orca orchestration reply]` hints)
	// and never inject legacy feishu-reply instructions.
	var foundAgentSend bool
	for _, c := range runner.snapshotCalls() {
		if len(c.args) >= 2 && c.args[0] == "orchestration" && c.args[1] == "send" {
			t.Fatalf("unexpected orchestration send for known chat: %v", c.args)
		}
		if len(c.args) >= 2 && c.args[0] == "agent" && c.args[1] == "send" {
			foundAgentSend = true
			text, ok := extractAgentSendText(c.args)
			if !ok {
				t.Fatalf("agent send missing --text= arg: %v", c.args)
			}
			if strings.Contains(text, "feishu-reply") || strings.Contains(text, "placeholder_card_id") {
				t.Fatalf("unexpected legacy feishu-reply hint in agent send text: %q", text)
			}
			if text != "帮我查构建状态" {
				t.Fatalf("agent send text = %q, want clean user prompt", text)
			}
		}
	}
	if !foundAgentSend {
		t.Fatal("agent send was not called")
	}
}

func TestNoReplySuppression(t *testing.T) {
	var readStep int
	var mu sync.Mutex
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-1", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				if step == 1 {
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"state": "done",
					"entries": []map[string]any{
						{"kind": "message", "role": "user", "text": "内部心跳"},
						{"kind": "message", "role": "assistant", "text": "NO_REPLY"},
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
	if err := sess.Send("内部心跳", "om_noreply", nil, nil); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, sess.Events(), 3*time.Second)
	if len(events) != 2 || events[0].Type != core.EventText || events[0].Content != "NO_REPLY" ||
		events[1].Type != core.EventResult || !events[1].Done || events[1].Content != "NO_REPLY" {
		t.Fatalf("unexpected NO_REPLY events: %+v", events)
	}
}

func TestAttachmentsSavedInBodyForNormalAndFileFlagForItem(t *testing.T) {
	dataDir := t.TempDir()
	var sendCalls []recordedCall
	var readStep int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, stdin []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-att", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send", "orchestration send":
				mu.Lock()
				sendCalls = append(sendCalls, recordedCall{
					args:  append([]string(nil), args...),
					stdin: string(stdin),
				})
				mu.Unlock()
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				if step == 1 {
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"state": "done",
					"entries": []map[string]any{
						{"kind": "message", "role": "assistant", "text": "已查看图片和 PDF。"},
					},
				}), nil
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"cc_data_dir": dataDir, "sync_needs_you": false})
	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00}
	pdfData := []byte("%PDF-1.4 sample content")
	images := []core.ImageAttachment{
		{FileName: "../../escape/shot.png", MimeType: "image/png", Data: pngHeader},
		{FileName: "", MimeType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff, 0xe0}},
	}
	files := []core.FileAttachment{
		{FileName: "../spec.pdf", MimeType: "application/pdf", Data: pdfData},
	}

	// 1. Ordinary message (no --item): MUST NOT pass --file, MUST embed local paths in body.
	if err := sess.Send("看看这两张图和文档", "om_att_1", images, files); err != nil {
		t.Fatalf("Send with attachments failed: %v", err)
	}
	events := collectTurnEvents(t, sess.Events(), 3*time.Second)
	if len(events) == 0 || events[len(events)-1].Type != core.EventResult {
		t.Fatalf("unexpected events: %+v", events)
	}

	mu.Lock()
	normalCall := sendCalls[0]
	mu.Unlock()

	if len(normalCall.args) < 2 || normalCall.args[0] != "agent" || normalCall.args[1] != "send" {
		t.Fatalf("ordinary message with known chat should use agent send, got args=%v", normalCall.args)
	}
	for _, a := range normalCall.args {
		if a == "--file" {
			t.Fatalf("ordinary message must not pass --file flag: %v", normalCall.args)
		}
	}
	normalBody, ok := extractAgentSendText(normalCall.args)
	if !ok {
		t.Fatalf("ordinary message agent send missing --text=: %v", normalCall.args)
	}

	expectedDir := filepath.Join(dataDir, "orca-attachments", "om_att_1")
	img1 := filepath.Join(expectedDir, "shot.png")
	img2 := filepath.Join(expectedDir, "image-2.jpg")
	file1 := filepath.Join(expectedDir, "spec.pdf")
	for _, p := range []string{img1, img2, file1} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("saved attachment %q missing: %v", p, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("attachment %q perm = %o, want 0600", p, info.Mode().Perm())
		}
	}
	if !strings.Contains(normalBody, "看看这两张图和文档") ||
		!strings.Contains(normalBody, "[飞书附件，已保存至本机，请直接读取查看]") ||
		!strings.Contains(normalBody, "- 图片："+img1) ||
		!strings.Contains(normalBody, "- 图片："+img2) ||
		!strings.Contains(normalBody, "- 文件："+file1) {
		t.Fatalf("normal message body missing attachment paths:\n%s", normalBody)
	}

	// 2. Decision reply with --item <N> and file attachment: MUST pass --item and --file.
	itemFiles := []core.FileAttachment{
		{FileName: "decision-note.txt", MimeType: "text/plain", Data: []byte("approved")},
	}
	if err := sess.Send("【决定】[#12] 采用哪个方案？：方案 A", "om_att_item", nil, itemFiles); err != nil {
		t.Fatalf("Send item decision with attachment failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	_ = sess.(*Session).CancelTurn()
	_ = collectTurnEvents(t, sess.Events(), 3*time.Second)

	mu.Lock()
	if len(sendCalls) < 2 {
		mu.Unlock()
		t.Fatalf("expected 2 orchestration send calls, got %d", len(sendCalls))
	}
	itemCall := sendCalls[1]
	mu.Unlock()

	var itemFlag, fileFlag string
	for i := 0; i < len(itemCall.args)-1; i++ {
		if itemCall.args[i] == "--item" {
			itemFlag = itemCall.args[i+1]
		}
		if itemCall.args[i] == "--file" {
			fileFlag = itemCall.args[i+1]
		}
	}
	expectedItemFile := filepath.Join(dataDir, "orca-attachments", "om_att_item", "decision-note.txt")
	if itemFlag != "12" || fileFlag != expectedItemFile {
		t.Fatalf("expected --item 12 --file %q, got args=%v", expectedItemFile, itemCall.args)
	}
	if strings.Contains(itemCall.stdin, "[飞书附件，已保存至本机，请直接读取查看]") {
		t.Fatalf("item send with --file should not duplicate body attachment block: %s", itemCall.stdin)
	}
}

func TestBaselinePreventsHistoryReplayAndHandlesSlidingWindow(t *testing.T) {
	// Simulate read_limit=3 sliding window and in-place streaming growth,
	// plus initial missing Home Chat resolved after Send.
	var chatsCalls, readCalls int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				mu.Lock()
				chatsCalls++
				n := chatsCalls
				mu.Unlock()
				if n <= 2 { // StartSession + pre-Send: no Home Chat yet
					return mustEnvelope(t, map[string]any{"chats": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-new", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send", "orchestration send":
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readCalls++
				n := readCalls
				mu.Unlock()
				switch n {
				case 1: // Turn 1 poll 1: partial assistant text
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "hello"},
							{"kind": "message", "role": "assistant", "text": "正在"},
						},
					}), nil
				case 2: // Turn 1 poll 2: grown assistant text in place
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "hello"},
							{"kind": "message", "role": "assistant", "text": "正在处理，已完成。"},
						},
					}), nil
				case 3: // Turn 1 confirm done
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "hello"},
							{"kind": "message", "role": "assistant", "text": "正在处理，已完成。"},
						},
					}), nil
				case 4: // Turn 2 baseline (at limit=3)
					return mustEnvelope(t, map[string]any{
						"state":   "done",
						"limited": true,
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "hello"},
							{"kind": "tool", "name": "execute", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "正在处理，已完成。"},
						},
					}), nil
				default: // Turn 2 sliding window shifted by 2 entries (still len=3!)
					return mustEnvelope(t, map[string]any{
						"state":   "done",
						"limited": true,
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "正在处理，已完成。"},
							{"kind": "message", "role": "user", "text": "第二轮"},
							{"kind": "message", "role": "assistant", "text": "第二轮答复"},
						},
					}), nil
				}
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"read_limit": 3, "sync_needs_you": false})
	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.CurrentSessionID() != "" {
		t.Fatalf("expected empty initial chatID, got %q", sess.CurrentSessionID())
	}

	// Turn 1: discovers Home Chat after Send and emits only the settled final reply (no partial mid-turn EventText).
	if err := sess.Send("hello", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev1 := collectTurnEvents(t, sess.Events(), 3*time.Second)
	if sess.CurrentSessionID() != "home-new" {
		t.Fatalf("CurrentSessionID after send = %q, want home-new", sess.CurrentSessionID())
	}
	if len(ev1) != 2 || ev1[0].Type != core.EventText || ev1[0].Content != "正在处理，已完成。" ||
		ev1[1].Type != core.EventResult || !ev1[1].Done || ev1[1].Content != "正在处理，已完成。" {
		t.Fatalf("turn 1 settled reply mismatch: %+v", ev1)
	}

	// Turn 2: sliding window stays len=3; old assistant reply must NOT replay.
	if err := sess.Send("第二轮", "m2", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev2 := collectTurnEvents(t, sess.Events(), 3*time.Second)
	if len(ev2) != 2 || ev2[0].Type != core.EventText || ev2[0].Content != "第二轮答复" || ev2[1].Content != "第二轮答复" {
		t.Fatalf("turn 2 sliding window mismatch: %+v", ev2)
	}
}

func TestBackgroundWorkerTaskCardEvents(t *testing.T) {
	var workPoll int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-w", "home": true}},
				}), nil
			case "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				return mustEnvelope(t, map[string]any{
					"state":   "done",
					"entries": []map[string]any{{"kind": "message", "role": "assistant", "text": "已派 worker 处理。"}},
				}), nil
			case "bot work":
				mu.Lock()
				workPoll++
				n := workPoll
				mu.Unlock()
				switch n {
				case 1: // baseline on StartSession: old completed worker must be ignored
					return mustEnvelope(t, map[string]any{
						"items": []map[string]any{
							{"dispatchId": "old-done-1", "title": "历史旧任务", "status": "completed"},
						},
					}), nil
				case 2: // worker starts
					return mustEnvelope(t, map[string]any{
						"items": []map[string]any{
							{"dispatchId": "old-done-1", "title": "历史旧任务", "status": "completed"},
							{"dispatchId": "wk-101", "title": "编译并跑单测", "status": "running", "phase": "正在拉取依赖", "ageMs": 5000},
						},
					}), nil
				case 3: // worker progresses
					return mustEnvelope(t, map[string]any{
						"items": []map[string]any{
							{"dispatchId": "wk-101", "title": "编译并跑单测", "status": "running", "phase": "运行 go test", "summary": "已通过 8/10", "ageMs": 15000},
						},
					}), nil
				default: // worker completes
					return mustEnvelope(t, map[string]any{
						"items": []map[string]any{
							{"dispatchId": "wk-101", "title": "编译并跑单测", "status": "completed", "summary": "全部通过", "prUrl": "https://github.com/org/repo/pull/42", "ageMs": 28000},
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
	if err := sess.Send("跑一下构建", "m-w1", nil, nil); err != nil {
		t.Fatal(err)
	}

	var taskEvents []*core.TaskEvent
	deadline := time.After(3 * time.Second)
	for len(taskEvents) < 3 {
		select {
		case ev := <-sess.Events():
			if ev.Type == core.EventTask && ev.Task != nil {
				taskEvents = append(taskEvents, ev.Task)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 3 task events; got %d: %+v", len(taskEvents), taskEvents)
		}
	}

	if taskEvents[0].Kind != core.TaskStarted || taskEvents[0].TaskID != "wk-101" ||
		taskEvents[0].Background == nil || !*taskEvents[0].Background || taskEvents[0].Description != "编译并跑单测" {
		t.Fatalf("unexpected TaskStarted: %+v", taskEvents[0])
	}
	if taskEvents[1].Kind != core.TaskProgress || taskEvents[1].Step != "运行 go test" || taskEvents[1].Summary != "已通过 8/10" {
		t.Fatalf("unexpected TaskProgress: %+v", taskEvents[1])
	}
	if taskEvents[2].Kind != core.TaskEnded || taskEvents[2].Status != "completed" ||
		!strings.Contains(taskEvents[2].Summary, "全部通过") || !strings.Contains(taskEvents[2].Summary, "pull/42") {
		t.Fatalf("unexpected TaskEnded: %+v", taskEvents[2])
	}
	if got := sess.(*Session).RunningTasks(); got != 0 {
		t.Fatalf("RunningTasks() = %d, want 0", got)
	}
}

func TestNeedsYouItemBridgedToDecisionCardAndFallback(t *testing.T) {
	var itemListCall int
	var readCall int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, stdin []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(3, len(args))], " ")
			switch {
			case strings.HasPrefix(cmd, "bot chats"):
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-ny", "home": true}},
				}), nil
			case strings.HasPrefix(cmd, "bot work"):
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case strings.HasPrefix(cmd, "agent send"), strings.HasPrefix(cmd, "orchestration send"):
				return []byte(`{"ok":true,"result":{}}`), nil
			case strings.HasPrefix(cmd, "agent read"):
				mu.Lock()
				readCall++
				n := readCall
				mu.Unlock()
				if n == 1 {
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"state": "done",
					"entries": []map[string]any{
						{"kind": "message", "role": "assistant", "text": "已整理两个方案，请确认。"},
					},
				}), nil
			case strings.HasPrefix(cmd, "bot item list"):
				mu.Lock()
				itemListCall++
				n := itemListCall
				mu.Unlock()
				if n == 1 { // baseline on StartSession: #5 already existed
					return mustEnvelope(t, map[string]any{
						"items": []map[string]any{
							{"number": 5, "title": "旧待确认", "status": "needs_you", "lastEventId": "e10"},
						},
					}), nil
				}
				return mustEnvelope(t, map[string]any{
					"items": []map[string]any{
						{"number": 5, "title": "旧待确认", "status": "needs_you", "lastEventId": "e10"},
						{"number": 12, "title": "是否上线网页版", "status": "needs_you", "lastEventId": "e42"},
					},
				}), nil
			case strings.HasPrefix(cmd, "bot item show"):
				return mustEnvelope(t, map[string]any{
					"item": map[string]any{
						"number":      12,
						"title":       "是否上线网页版",
						"status":      "needs_you",
						"version":     3,
						"lastEventId": "e42",
						"chat":        map[string]any{"id": "home-ny", "kind": "home"},
						"question": map[string]any{
							"eventId": "e42",
							"gist":    "需要确定部署方案",
							"decisions": []map[string]any{
								{
									"question": "采用哪个方案？",
									"replies": []map[string]any{
										{"label": "方案 A", "recommended": true},
										{"label": "方案 B", "recommended": false},
									},
								},
							},
						},
					},
				}), nil
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": true})
	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Send("评估网页版方案", "m-ny1", nil, nil); err != nil {
		t.Fatal(err)
	}

	var permEv *core.Event
	deadline := time.After(3 * time.Second)
	for permEv == nil {
		select {
		case ev := <-sess.Events():
			if ev.Type == core.EventPermissionRequest {
				c := ev
				permEv = &c
			}
		case <-deadline:
			t.Fatal("timed out waiting for needs-you EventPermissionRequest")
		}
	}

	if permEv.ToolName != "AskUserQuestion" || len(permEv.Questions) != 1 || len(permEv.Questions[0].Options) != 2 {
		t.Fatalf("unexpected permission event: %+v", permEv)
	}
	if !strings.HasPrefix(permEv.Questions[0].Question, "[#12] 采用哪个方案？") {
		t.Fatalf("unexpected question text: %q", permEv.Questions[0].Question)
	}

	// Path A: cc-connect converted it to a non-blocking decision card and calls
	// RespondPermission(deny). That must NOT send anything to Orca.
	callsBefore := len(runner.snapshotCalls())
	if err := sess.RespondPermission(permEv.RequestID, core.PermissionResult{Behavior: "deny", Message: "已发选择卡片"}); err != nil {
		t.Fatalf("RespondPermission(deny) failed: %v", err)
	}
	if len(runner.snapshotCalls()) != callsBefore {
		t.Fatal("RespondPermission(deny) should not invoke Orca CLI")
	}

	// When the user later clicks the Feishu decision card, cc-connect calls Send("【决定】[#12] ...").
	// Update readCall behavior cleanly by accepting another turn.
	if err := sess.Send("【决定】"+permEv.Questions[0].Question+"：方案 A", "dec-1", nil, nil); err != nil {
		t.Fatalf("Send decision answer failed: %v", err)
	}
	// Cancel turn after verifying send args (since mock agent read stays static).
	time.Sleep(40 * time.Millisecond)
	_ = sess.(*Session).CancelTurn()
	_ = collectTurnEvents(t, sess.Events(), 3*time.Second)

	var foundItemRoute bool
	for _, c := range runner.snapshotCalls() {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "orchestration send") && strings.Contains(joined, "--item 12") && strings.Contains(joined, "--type handoff") {
			foundItemRoute = true
			break
		}
	}
	if !foundItemRoute {
		t.Fatalf("expected decision prompt to route with --item 12 --type handoff; calls=%+v", runner.snapshotCalls())
	}

	// Path B: Blocking AskUserQuestion fallback when RespondPermission(allow) is called.
	s := sess.(*Session)
	s.items.mu.Lock()
	s.items.pendingReq["orca-item:15:e99"] = itemRoute{Number: 15, ChatID: "home-ny"}
	s.items.mu.Unlock()
	if err := sess.RespondPermission("orca-item:15:e99", core.PermissionResult{
		Behavior: "allow",
		UpdatedInput: map[string]any{
			"answers": map[string]any{"[#15] 继续吗？": "继续"},
		},
	}); err != nil {
		t.Fatalf("RespondPermission(allow) failed: %v", err)
	}
	var foundFallback bool
	for _, c := range runner.snapshotCalls() {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "orchestration send") && strings.Contains(joined, "--item 15") && strings.Contains(c.stdin, "继续") {
			foundFallback = true
			break
		}
	}
	if !foundFallback {
		t.Fatal("expected blocking RespondPermission(allow) to send --item 15 handoff")
	}
}

func TestErrorHandlingCancelAndCloseCleanup(t *testing.T) {
	// Subtest 1: sustained CLI read errors emit EventError.
	t.Run("consecutive_read_errors", func(t *testing.T) {
		var reads int
		var mu sync.Mutex
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-err", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					return []byte(`{"ok":true,"result":{}}`), nil
				case "agent read":
					mu.Lock()
					reads++
					n := reads
					mu.Unlock()
					if n == 1 {
						return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
					}
					return nil, errors.New("orca daemon unreachable")
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Send("测试报错", "m-err", nil, nil); err != nil {
			t.Fatal(err)
		}
		events := collectTurnEvents(t, sess.Events(), 3*time.Second)
		if len(events) == 0 || events[len(events)-1].Type != core.EventError {
			t.Fatalf("expected EventError, got %+v", events)
		}
	})

	// Subtest 2: CancelTurn cancels cleanly without closing the session; Close closes Events().
	t.Run("cancel_and_close", func(t *testing.T) {
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-cancel", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					return []byte(`{"ok":true,"result":{}}`), nil
				case "agent read":
					return mustEnvelope(t, map[string]any{"state": "working", "entries": []any{}}), nil
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Send("长任务", "m-cancel", nil, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(40 * time.Millisecond)
		if err := sess.(*Session).CancelTurn(); err != nil {
			t.Fatalf("CancelTurn failed: %v", err)
		}
		events := collectTurnEvents(t, sess.Events(), 3*time.Second)
		if len(events) == 0 || events[len(events)-1].Type != core.EventResult || !events[len(events)-1].Done {
			t.Fatalf("expected clean EventResult on CancelTurn, got %+v", events)
		}
		if !sess.Alive() {
			t.Fatal("session should remain alive after CancelTurn")
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		select {
		case _, ok := <-sess.Events():
			if ok {
				// drain until closed
				for range sess.Events() {
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Events() channel was not closed after Close()")
		}
		if sess.Alive() {
			t.Fatal("session still reports Alive() after Close()")
		}
	})

	// Subtest 3: turn timeout emits EventError.
	t.Run("turn_timeout", func(t *testing.T) {
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-to", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					return []byte(`{"ok":true,"result":{}}`), nil
				case "agent read":
					return mustEnvelope(t, map[string]any{"state": "working", "entries": []any{}}), nil
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		ag.turnTimeout = 80 * time.Millisecond
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Send("会超时", "m-to", nil, nil); err != nil {
			t.Fatal(err)
		}
		events := collectTurnEvents(t, sess.Events(), 3*time.Second)
		if len(events) == 0 || events[len(events)-1].Type != core.EventError || !strings.Contains(events[len(events)-1].Error.Error(), "timed out") {
			t.Fatalf("expected timeout EventError, got %+v", events)
		}
	})
}

// engineStubPlatform exercises cc-connect core.Engine's StepList + DecisionCard
// integration end-to-end with agent/orca.
type engineStubPlatform struct {
	mu       sync.Mutex
	progress []string
	tools    []string
	finished []string
	sent     []string
	cards    []*core.Card
}

func (p *engineStubPlatform) Name() string                         { return "feishu" }
func (p *engineStubPlatform) Start(core.MessageHandler) error      { return nil }
func (p *engineStubPlatform) Stop() error                          { return nil }
func (p *engineStubPlatform) Reply(_ context.Context, _ any, s string) error {
	p.mu.Lock()
	p.sent = append(p.sent, s)
	p.mu.Unlock()
	return nil
}
func (p *engineStubPlatform) Send(_ context.Context, _ any, s string) error {
	p.mu.Lock()
	p.sent = append(p.sent, s)
	p.mu.Unlock()
	return nil
}
func (p *engineStubPlatform) UpdateMessage(context.Context, any, string) error { return nil }
func (p *engineStubPlatform) KeepPreviewOnFinish() bool                        { return true }
func (p *engineStubPlatform) UseThinkingProcessPreview() bool                  { return true }
func (p *engineStubPlatform) StartSegmentedPreview(context.Context, any, core.StreamPreviewCfg, *core.I18n) (any, error) {
	return "preview-1", nil
}
func (p *engineStubPlatform) SetPreviewBody(context.Context, any, string) error { return nil }
func (p *engineStubPlatform) AddPreviewProgress(_ context.Context, _ any, s string) error {
	p.mu.Lock()
	p.progress = append(p.progress, s)
	p.mu.Unlock()
	return nil
}
func (p *engineStubPlatform) AddPreviewTool(_ context.Context, _ any, s string) error {
	p.mu.Lock()
	p.tools = append(p.tools, s)
	p.mu.Unlock()
	return nil
}
func (p *engineStubPlatform) FinishSegmentedPreview(_ context.Context, _ any, s string) error {
	p.mu.Lock()
	p.finished = append(p.finished, s)
	p.mu.Unlock()
	return nil
}
func (p *engineStubPlatform) SendCardID(_ context.Context, _ any, c *core.Card) (string, error) {
	p.mu.Lock()
	p.cards = append(p.cards, c)
	id := fmt.Sprintf("card-%d", len(p.cards))
	p.mu.Unlock()
	return id, nil
}
func (p *engineStubPlatform) ReconstructReplyCtx(string) (any, error) { return "ctx", nil }

func TestEngineStepListAndDecisionCardEndToEnd(t *testing.T) {
	var readStep, itemPolls int
	var mu sync.Mutex
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(3, len(args))], " ")
			switch {
			case strings.HasPrefix(cmd, "bot chats"):
				return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-e2e", "home": true}}}), nil
			case strings.HasPrefix(cmd, "bot work"):
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case strings.HasPrefix(cmd, "agent send"), strings.HasPrefix(cmd, "orchestration send"):
				return []byte(`{"ok":true,"result":{}}`), nil
			case strings.HasPrefix(cmd, "bot item list"):
				mu.Lock()
				itemPolls++
				n := itemPolls
				mu.Unlock()
				if n == 1 {
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"items": []map[string]any{
						{"number": 21, "title": "发布确认", "status": "needs_you", "lastEventId": "e77"},
					},
				}), nil
			case strings.HasPrefix(cmd, "bot item show"):
				return mustEnvelope(t, map[string]any{
					"item": map[string]any{
						"number":      21,
						"title":       "发布确认",
						"status":      "needs_you",
						"lastEventId": "e77",
						"chat":        map[string]any{"id": "home-e2e", "kind": "home"},
						"question": map[string]any{
							"eventId": "e77",
							"decisions": []map[string]any{
								{
									"question": "是否立即发布？",
									"replies": []map[string]any{
										{"label": "立即发布", "recommended": true},
										{"label": "稍后再发", "recommended": false},
									},
								},
							},
						},
					},
				}), nil
			case strings.HasPrefix(cmd, "agent read"):
				mu.Lock()
				readStep++
				n := readStep
				mu.Unlock()
				switch n {
				case 1:
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				case 2:
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "正在核对发布清单。"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
						},
					}), nil
				default:
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "正在核对发布清单。"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "清单核对完毕，已发确认卡请你拍板。"},
						},
					}), nil
				}
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": true})
	p := &engineStubPlatform{}
	dataDir := t.TempDir()
	eng := core.NewEngine("partner-orca", ag, []core.Platform{p}, filepath.Join(dataDir, "sessions.json"), core.LangChinese)
	eng.SetDisplayConfig(core.DisplayCfg{Mode: "quiet", ProgressHistory: "append", HideAgentFooter: true})
	spCfg := core.ProductStreamPreviewCfg()
	eng.SetStreamPreviewCfg(spCfg)
	decStore, err := core.NewDecisionStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	eng.SetDecisionStore(decStore, 12)
	t.Cleanup(func() { _ = eng.Stop() })

	eng.ReceiveMessage(p, &core.Message{
		SessionKey: "feishu:oc_1:ou_1",
		Platform:   "feishu",
		MessageID:  "om_e2e_1",
		UserID:     "ou_1",
		Content:    "准备发布",
		ReplyCtx:   "ctx",
	})

	deadline := time.Now().Add(4 * time.Second)
	for {
		p.mu.Lock()
		done := len(p.finished) > 0 && len(p.cards) > 0
		p.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			p.mu.Lock()
			t.Fatalf("timed out waiting for e2e finish+card; progress=%v tools=%v finished=%v cards=%d", p.progress, p.tools, p.finished, len(p.cards))
		}
		time.Sleep(15 * time.Millisecond)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.progress) == 0 || p.progress[0] != "正在核对发布清单。" {
		t.Fatalf("StepList progress = %v, want [正在核对发布清单。]", p.progress)
	}
	if len(p.tools) == 0 || p.tools[0] != "读取文件" {
		t.Fatalf("StepList tools = %v, want [读取文件]", p.tools)
	}
	if p.finished[0] != "清单核对完毕，已发确认卡请你拍板。" {
		t.Fatalf("finished = %q", p.finished[0])
	}
	if len(p.cards) != 1 {
		t.Fatalf("expected 1 native decision card for Needs-You #21, got %d", len(p.cards))
	}
}

func TestExecRunnerWithMockOrcaScript(t *testing.T) {
	dir := t.TempDir()
	fakeHome := filepath.Join(dir, "orca-home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "mock-orca")
	script := `#!/bin/sh
set -eu
if [ "${ORCA_AGENT_SESSION_ID:-}" != "" ]; then
  echo '{"ok":false,"error":"leaked ORCA_AGENT_SESSION_ID"}'
  exit 1
fi
if [ "${HOME:-}" != "` + fakeHome + `" ]; then
  echo '{"ok":false,"error":"wrong HOME"}'
  exit 1
fi
if [ "$1" = "bot" ] && [ "$2" = "chats" ]; then
  echo '{"ok":true,"result":{"bot":"demo","chats":[{"id":"chat-script-1","title":"Home","home":true,"closed":false}]}}'
  exit 0
fi
if [ "$1" = "orchestration" ] && [ "$2" = "send" ]; then
  body=$(cat)
  printf '{"ok":true,"result":{"echo":%s}}\n' "$(printf '%s' "$body" | sed 's/"/\\"/g; s/^/"/; s/$/"/')"
  exit 0
fi
echo '{"ok":true,"result":{"items":[]}}'
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ORCA_AGENT_SESSION_ID", "should-be-stripped")

	raw, err := New(map[string]any{
		"bot_id":    "demo-bot",
		"orca_bin":  scriptPath,
		"orca_home": fakeHome,
		"sender_id": "feishu-bridge-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ag := raw.(*Agent)
	chats, err := ag.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions via script failed: %v", err)
	}
	if len(chats) != 1 || chats[0].ID != "chat-script-1" {
		t.Fatalf("unexpected ListSessions result: %+v", chats)
	}
	if err := ag.client().sendMessage(context.Background(), sendMessageReq{
		BotID:   "demo-bot",
		From:    "feishu-bridge-test",
		Type:    "question",
		Subject: "测试",
		Body:    "你好 Orca",
	}); err != nil {
		t.Fatalf("sendMessage via script failed: %v", err)
	}
}

func TestAttachmentsPathMapParsingAndRewriting(t *testing.T) {
	t.Run("parse_all_formats", func(t *testing.T) {
		cases := []struct {
			name string
			raw  any
			want int
		}{
			{"nil", nil, 0},
			{"empty_string", "   ", 0},
			{"single_string", "/host/a=/bot/a", 1},
			{"comma_and_semicolon", "/host/a=/bot/a, /host/b/=/bot/b/ ; /host/a/sub=/bot/sub", 3},
			{"string_slice", []string{"/host/a=/bot/a", "/host/b=/bot/b"}, 2},
			{"any_slice", []any{"/host/a=/bot/a", "  ", "/host/b=/bot/b"}, 2},
			{"string_map", map[string]string{"/host/a/": "/bot/a/"}, 1},
			{"any_map", map[string]any{"/host/a": "/bot/a", "/host/a/deep": "/bot/deep"}, 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := parseAttachmentsPathMap(tc.raw)
				if err != nil {
					t.Fatalf("parseAttachmentsPathMap(%v) unexpected error: %v", tc.raw, err)
				}
				if len(got) != tc.want {
					t.Fatalf("len(mappings) = %d, want %d (%+v)", len(got), tc.want, got)
				}
			})
		}
	})

	t.Run("parse_invalid_formats", func(t *testing.T) {
		badCases := []any{
			"/host/only-no-equals",
			"=/bot/only",
			"/host/only=",
			[]any{123},
			map[string]any{"/host/a": 42},
			12345,
		}
		for _, raw := range badCases {
			if _, err := parseAttachmentsPathMap(raw); err == nil {
				t.Fatalf("expected error for invalid attachments_path_map %#v", raw)
			}
			if _, err := New(map[string]any{"bot_id": "bot-x", "attachments_path_map": raw}); err == nil {
				t.Fatalf("expected New() error for invalid attachments_path_map %#v", raw)
			}
		}
	})

	t.Run("rewrite_rules_and_boundary_safety", func(t *testing.T) {
		mappings, err := parseAttachmentsPathMap([]string{
			"/a/b/=/bot/b/",
			"/a/b/deep/=/bot/deep",
			"/mnt/shared=/",
		})
		if err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name string
			in   string
			want string
		}{
			{"exact_match", "/a/b", "/bot/b"},
			{"exact_match_trailing_slash", "/a/b/", "/bot/b"},
			{"nested_path", "/a/b/om_1/shot.png", "/bot/b/om_1/shot.png"},
			{"longest_prefix_wins", "/a/b/deep/om_1/file.pdf", "/bot/deep/om_1/file.pdf"},
			{"boundary_safety_sibling", "/a/bc/file.png", "/a/bc/file.png"},
			{"boundary_safety_suffix", "/a/b2/shot.png", "/a/b2/shot.png"},
			{"map_to_root", "/mnt/shared/om_1/doc.txt", "/om_1/doc.txt"},
			{"map_to_root_exact", "/mnt/shared", "/"},
			{"no_match", "/var/other/file.txt", "/var/other/file.txt"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := mapAttachmentPath(tc.in, mappings); got != tc.want {
					t.Fatalf("mapAttachmentPath(%q) = %q, want %q", tc.in, got, tc.want)
				}
			})
		}
	})
}

func TestCustomAttachmentsDirAndPathMapEndToEnd(t *testing.T) {
	dataDir := t.TempDir()
	customHostDir := filepath.Join(t.TempDir(), "shared-attachments")
	var sendCalls []recordedCall
	var readStep int
	var mu sync.Mutex

	runner := &mockRunner{
		handler: func(args []string, stdin []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-map", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				mu.Lock()
				sendCalls = append(sendCalls, recordedCall{
					args:  append([]string(nil), args...),
					stdin: string(stdin),
				})
				mu.Unlock()
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				if step == 1 {
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				}
				return mustEnvelope(t, map[string]any{
					"state": "done",
					"entries": []map[string]any{
						{"kind": "message", "role": "assistant", "text": "已读取容器内附件。"},
					},
				}), nil
			}
			return nil, fmt.Errorf("unexpected: %v", args)
		},
	}

	ag := newTestAgent(t, runner, map[string]any{
		"cc_data_dir":          dataDir,
		"attachments_dir":      customHostDir,
		"attachments_path_map": customHostDir + "/=/workspace/attachments/",
		"sync_needs_you":       false,
	})
	if ag.attachmentsDir != customHostDir {
		t.Fatalf("attachmentsDir = %q, want %q", ag.attachmentsDir, customHostDir)
	}

	sess, err := ag.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	images := []core.ImageAttachment{
		{FileName: "screen.png", MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}},
	}
	files := []core.FileAttachment{
		{FileName: "report.pdf", MimeType: "application/pdf", Data: []byte("%PDF-1.7")},
	}

	if err := sess.Send("帮我看看附件", "om_map_1", images, files); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	_ = collectTurnEvents(t, sess.Events(), 3*time.Second)

	// Host files must be saved under customHostDir, NOT under dataDir/orca-attachments.
	hostImg := filepath.Join(customHostDir, "om_map_1", "screen.png")
	hostFile := filepath.Join(customHostDir, "om_map_1", "report.pdf")
	for _, p := range []string{hostImg, hostFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected attachment on host at %q: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "orca-attachments")); !os.IsNotExist(err) {
		t.Fatalf("default dataDir/orca-attachments should not be created when attachments_dir is set")
	}

	// Message body must contain rewritten bot-visible container paths, not host paths.
	mu.Lock()
	normalCall := sendCalls[0]
	mu.Unlock()
	normalBody, ok := extractAgentSendText(normalCall.args)
	if !ok {
		t.Fatalf("expected agent send --text=, got args=%v", normalCall.args)
	}
	wantImg := "/workspace/attachments/om_map_1/screen.png"
	wantFile := "/workspace/attachments/om_map_1/report.pdf"
	if !strings.Contains(normalBody, "- 图片："+wantImg) ||
		!strings.Contains(normalBody, "- 文件："+wantFile) {
		t.Fatalf("expected mapped container paths in body, got:\n%s", normalBody)
	}
	if strings.Contains(normalBody, customHostDir) {
		t.Fatalf("raw host path leaked into message body:\n%s", normalBody)
	}
}

func TestAttachmentVisibilityStartupCheck(t *testing.T) {
	dir := t.TempDir()

	// Native binary (non-script ELF/binary placeholder)
	nativeBin := filepath.Join(dir, "orca")
	if err := os.WriteFile(nativeBin, []byte("\x7fELF\x02\x01\x01\x00"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Docker wrapper script
	dockerWrapper := filepath.Join(dir, "orca-cli")
	if err := os.WriteFile(dockerWrapper, []byte("#!/bin/sh\nexec docker exec -i orca-box /usr/local/bin/orca \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Generic shell wrapper script
	genericWrapper := filepath.Join(dir, "orca-shim")
	if err := os.WriteFile(genericWrapper, []byte("#!/bin/sh\nexec /opt/custom/orca \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	attDir := filepath.Join(dir, "attachments")
	coveredMap, err := parseAttachmentsPathMap(attDir + "=/container/attachments")
	if err != nil {
		t.Fatal(err)
	}
	uncoveredMap, err := parseAttachmentsPathMap("/some/other/dir=/container/attachments")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		orcaBin   string
		attRoot   string
		customDir bool
		pathMap   []pathMapping
		wantCode  string
		wantLevel slog.Level
	}{
		{
			name:      "native_default_ok",
			orcaBin:   nativeBin,
			attRoot:   attDir,
			customDir: false,
			pathMap:   nil,
			wantCode:  "ok",
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "docker_wrapper_unmapped_warns",
			orcaBin:   dockerWrapper,
			attRoot:   attDir,
			customDir: false,
			pathMap:   nil,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "generic_local_wrapper_ok",
			orcaBin:   genericWrapper,
			attRoot:   attDir,
			customDir: false,
			pathMap:   nil,
			wantCode:  "ok",
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "binary_name_docker_hint_warns",
			orcaBin:   filepath.Join(dir, "orca-docker-missing"),
			attRoot:   attDir,
			customDir: false,
			pathMap:   nil,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "docker_wrapper_with_custom_dir_info",
			orcaBin:   dockerWrapper,
			attRoot:   attDir,
			customDir: true,
			pathMap:   nil,
			wantCode:  "container_custom_dir",
			wantLevel: slog.LevelInfo,
		},
		{
			name:      "docker_wrapper_with_covering_map_info",
			orcaBin:   dockerWrapper,
			attRoot:   attDir,
			customDir: true,
			pathMap:   coveredMap,
			wantCode:  "mapped",
			wantLevel: slog.LevelInfo,
		},
		{
			name:      "map_not_covering_attachments_dir_warns",
			orcaBin:   dockerWrapper,
			attRoot:   attDir,
			customDir: true,
			pathMap:   uncoveredMap,
			wantCode:  "mapped_uncovered",
			wantLevel: slog.LevelWarn,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := inspectAttachmentVisibility(tc.orcaBin, tc.attRoot, tc.customDir, tc.pathMap)
			if res.Code != tc.wantCode || res.Level != tc.wantLevel {
				t.Fatalf("inspectAttachmentVisibility() = %+v, want code=%q level=%v", res, tc.wantCode, tc.wantLevel)
			}
		})
	}
}

func TestAntigravitySilentToolsAndPureTextTurn(t *testing.T) {
	var readStep int
	var mu sync.Mutex
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-ag", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				switch step {
				case 1: // Turn 1 baseline
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				case 2: // Turn 1: silent tools + mid-turn NO_REPLY + another tool
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "审批一下"},
							{"kind": "tool", "name": "execute", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "NO_REPLY"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
						},
					}), nil
				case 3, 4: // Turn 1 done
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "审批一下"},
							{"kind": "tool", "name": "execute", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "NO_REPLY"},
							{"kind": "tool", "name": "read_file", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "已全部审批通过。"},
						},
					}), nil
				case 5: // Turn 2 baseline (pure text turn)
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "已全部审批通过。"},
						},
					}), nil
				default: // Turn 2 pure text reply (no tools)
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "已全部审批通过。"},
							{"kind": "message", "role": "user", "text": "收到"},
							{"kind": "message", "role": "assistant", "text": "好的，随时叫我。"},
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

	// Turn 1: Antigravity silent-tool turn; mid-turn NO_REPLY must NOT produce EventProgress.
	if err := sess.Send("审批一下", "om_ag1", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev1 := collectTurnEvents(t, sess.Events(), 3*time.Second)
	want1 := []core.EventType{core.EventToolUse, core.EventToolUse, core.EventText, core.EventResult}
	if len(ev1) != len(want1) {
		t.Fatalf("turn 1 events = %d, want %d: %+v", len(ev1), len(want1), ev1)
	}
	for i, wt := range want1 {
		if ev1[i].Type != wt {
			t.Fatalf("turn 1 event[%d] = %q, want %q", i, ev1[i].Type, wt)
		}
	}
	if ev1[2].Content != "已全部审批通过。" || ev1[3].Content != "已全部审批通过。" {
		t.Fatalf("turn 1 final mismatch: %+v", ev1)
	}

	// Turn 2: Pure-text turn (no tools, no EventProgress).
	if err := sess.Send("收到", "om_ag2", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev2 := collectTurnEvents(t, sess.Events(), 3*time.Second)
	if len(ev2) != 2 || ev2[0].Type != core.EventText || ev2[0].Content != "好的，随时叫我。" ||
		ev2[1].Type != core.EventResult || !ev2[1].Done || ev2[1].Content != "好的，随时叫我。" {
		t.Fatalf("turn 2 pure-text mismatch: %+v", ev2)
	}
}

func TestMidTurnMultilineProgressClippedAndIsolatedFromFinal(t *testing.T) {
	var readStep int
	var mu sync.Mutex
	longMidTurn := "Codex 和 Antigravity 都已经加进每天的自动升级，第一次真正的 Antigravity 升级正在后台跑。\n\n| 组件 | 版本 |\n|---|---|\n| Codex | 0.172.0 |\n" + strings.Repeat("详细日志", 120)

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			switch strings.Join(args[:min(2, len(args))], " ") {
			case "bot chats":
				return mustEnvelope(t, map[string]any{
					"chats": []map[string]any{{"id": "home-ml", "home": true}},
				}), nil
			case "bot work", "bot item":
				return mustEnvelope(t, map[string]any{"items": []any{}}), nil
			case "agent send":
				return []byte(`{"ok":true,"result":{}}`), nil
			case "agent read":
				mu.Lock()
				readStep++
				step := readStep
				mu.Unlock()
				switch step {
				case 1:
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				case 2:
					return mustEnvelope(t, map[string]any{
						"state": "working",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "自动升级"},
							{"kind": "message", "role": "assistant", "text": longMidTurn},
							{"kind": "tool", "name": "Bash", "state": "completed"},
						},
					}), nil
				default:
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "user", "text": "自动升级"},
							{"kind": "message", "role": "assistant", "text": longMidTurn},
							{"kind": "tool", "name": "Bash", "state": "completed"},
							{"kind": "message", "role": "assistant", "text": "升级全部完成。"},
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
	if err := sess.Send("自动升级", "om_ml1", nil, nil); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, sess.Events(), 3*time.Second)
	want := []core.EventType{core.EventProgress, core.EventToolUse, core.EventText, core.EventResult}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(want), events)
	}
	for i, wt := range want {
		if events[i].Type != wt {
			t.Fatalf("event[%d] = %q, want %q", i, events[i].Type, wt)
		}
	}
	if strings.Contains(events[0].Content, "\n") || strings.Contains(events[0].Content, "|---|") {
		t.Fatalf("EventProgress must be single-line without markdown table: %q", events[0].Content)
	}
	if len([]rune(events[0].Content)) > maxProgressSummaryRunes+1 {
		t.Fatalf("EventProgress too long (%d runes): %q", len([]rune(events[0].Content)), events[0].Content)
	}
	if events[3].Content != "升级全部完成。" {
		t.Fatalf("final EventResult = %q, want only final reply", events[3].Content)
	}
}

func extractAgentSendText(args []string) (string, bool) {
	for i, a := range args {
		if strings.HasPrefix(a, "--text=") {
			return strings.TrimPrefix(a, "--text="), true
		}
		if a == "--text" && i+1 < len(args) {
			return args[i+1], true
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
		var releaseDone bool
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
					return mustEnvelope(t, map[string]any{"status": "accepted"}), nil
				case "agent read":
					mu.Lock()
					done := releaseDone
					mu.Unlock()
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

func TestAgentSendFallbackAndErrorHandling(t *testing.T) {
	t.Run("leading_dash_and_multiline_via_agent_send", func(t *testing.T) {
		var gotArgs []string
		var readStep int
		var mu sync.Mutex
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-dash", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					mu.Lock()
					gotArgs = append([]string(nil), args...)
					mu.Unlock()
					return []byte(`{"ok":true,"result":{"requestId":"req-dash"}}`), nil
				case "agent read":
					mu.Lock()
					readStep++
					step := readStep
					mu.Unlock()
					if step == 1 {
						return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
					}
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "收到。"},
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
		wantPrompt := "- 第一条\n--verbose\n第二行"
		if err := sess.Send(wantPrompt, "om_dash", nil, nil); err != nil {
			t.Fatalf("Send failed: %v", err)
		}
		_ = collectTurnEvents(t, sess.Events(), 3*time.Second)

		mu.Lock()
		args := gotArgs
		mu.Unlock()
		gotText, ok := extractAgentSendText(args)
		if !ok || gotText != wantPrompt {
			t.Fatalf("agent send text = (%q, %v), want %q (args=%v)", gotText, ok, wantPrompt, args)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--id orca_session_id:home-dash") {
			t.Fatalf("expected --id orca_session_id:home-dash, got %v", args)
		}
	})

	t.Run("agent_unknown_falls_back_to_orchestration_send", func(t *testing.T) {
		var agentSendCalled, orchSendCalled bool
		var readStep int
		var mu sync.Mutex
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-stale", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					mu.Lock()
					agentSendCalled = true
					mu.Unlock()
					return []byte(`{"ok":false,"error":{"code":"agent_unknown","message":"No agent on this Orca","data":{"effectsApplied":false}}}`), nil
				case "orchestration send":
					mu.Lock()
					orchSendCalled = true
					mu.Unlock()
					return []byte(`{"ok":true,"result":{}}`), nil
				case "agent read":
					mu.Lock()
					readStep++
					step := readStep
					mu.Unlock()
					if step == 1 {
						return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
					}
					return mustEnvelope(t, map[string]any{
						"state": "done",
						"entries": []map[string]any{
							{"kind": "message", "role": "assistant", "text": "已兜底送达。"},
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
		if err := sess.Send("你好", "om_fb", nil, nil); err != nil {
			t.Fatalf("Send with agent_unknown fallback failed: %v", err)
		}
		ev := collectTurnEvents(t, sess.Events(), 3*time.Second)
		if len(ev) == 0 || ev[len(ev)-1].Content != "已兜底送达。" {
			t.Fatalf("unexpected events after fallback: %+v", ev)
		}
		mu.Lock()
		defer mu.Unlock()
		if !agentSendCalled || !orchSendCalled {
			t.Fatalf("expected agentSendCalled=true and orchSendCalled=true, got (%v, %v)", agentSendCalled, orchSendCalled)
		}
	})

	t.Run("uncertain_error_does_not_duplicate_via_fallback", func(t *testing.T) {
		var orchSendCalled bool
		var mu sync.Mutex
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:min(2, len(args))], " ") {
				case "bot chats":
					return mustEnvelope(t, map[string]any{"chats": []map[string]any{{"id": "home-err2", "home": true}}}), nil
				case "bot work", "bot item":
					return mustEnvelope(t, map[string]any{"items": []any{}}), nil
				case "agent send":
					return nil, errors.New("context deadline exceeded")
				case "orchestration send":
					mu.Lock()
					orchSendCalled = true
					mu.Unlock()
					return []byte(`{"ok":true,"result":{}}`), nil
				case "agent read":
					return mustEnvelope(t, map[string]any{"state": "done", "entries": []any{}}), nil
				}
				return nil, fmt.Errorf("unexpected: %v", args)
			},
		}
		ag := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
		sess, err := ag.StartSession(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Send("不要重复发", "om_nodup", nil, nil); err == nil {
			t.Fatal("expected error from agent send timeout, got nil")
		}
		mu.Lock()
		defer mu.Unlock()
		if orchSendCalled {
			t.Fatal("must NOT fall back to orchestration send on uncertain transport error")
		}
	})
}
