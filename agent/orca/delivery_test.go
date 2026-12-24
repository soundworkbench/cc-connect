package orca

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// deliveryMockOrca simulates Orca CLI state faithfully for PR #8/#10 baseline
// semantics: `agent read` returns ONLY the entries already present from
// previous turns; `agent send` appends the new user + assistant entries ONLY
// when the send actually executes while online.
type deliveryMockOrca struct {
	mu           sync.Mutex
	online       bool
	offlineErr   error
	sendErrOnce  error
	chats        []map[string]any
	entries      map[string][]orcaEntry
	sent         map[string][]string
	turnCounter  int
	entryCounter int
	replyBuilder func(chatID, text string, turn int) []orcaEntry
}

func newDeliveryMockOrca() *deliveryMockOrca {
	return &deliveryMockOrca{
		online:     true,
		offlineErr: errors.New("dial unix /run/orca.sock: connect: connection refused"),
		chats: []map[string]any{
			{"id": "home-chat", "home": true, "closed": false},
			{"id": "chat-a", "home": false, "closed": false},
			{"id": "chat-b", "home": false, "closed": false},
		},
		entries: make(map[string][]orcaEntry),
		sent:    make(map[string][]string),
	}
}

func (m *deliveryMockOrca) setOnline(v bool) {
	m.mu.Lock()
	m.online = v
	m.mu.Unlock()
}

func (m *deliveryMockOrca) sentTo(chatID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.sent[chatID]...)
}

func (m *deliveryMockOrca) nextID(prefix string) json.RawMessage {
	m.entryCounter++
	b, _ := json.Marshal(fmt.Sprintf("%s-%d", prefix, m.entryCounter))
	return b
}

func (m *deliveryMockOrca) handler(t *testing.T) func(args []string, stdin []byte) ([]byte, error) {
	return func(args []string, stdin []byte) ([]byte, error) {
		m.mu.Lock()
		defer m.mu.Unlock()

		cmd := strings.Join(args[:min(3, len(args))], " ")
		switch {
		case strings.HasPrefix(cmd, "bot chats"):
			if !m.online {
				return nil, m.offlineErr
			}
			return mustEnvelope(t, map[string]any{"chats": m.chats}), nil

		case strings.HasPrefix(cmd, "bot work"):
			if !m.online {
				return nil, m.offlineErr
			}
			return mustEnvelope(t, map[string]any{"items": []any{}}), nil

		case cmd == "bot item list":
			if !m.online {
				return nil, m.offlineErr
			}
			return mustEnvelope(t, map[string]any{"items": []any{}}), nil

		case strings.HasPrefix(cmd, "agent read"):
			if !m.online {
				return nil, m.offlineErr
			}
			chatID := strings.TrimPrefix(args[2], "orca_session_id:")
			cur := append([]orcaEntry(nil), m.entries[chatID]...)
			return mustEnvelope(t, orcaReadResult{
				OrcaSessionID: chatID,
				State:         "done",
				Entries:       cur,
			}), nil

		case strings.HasPrefix(cmd, "agent send"):
			if m.sendErrOnce != nil {
				err := m.sendErrOnce
				m.sendErrOnce = nil
				if isTransientOfflineError(err) {
					m.online = false
				}
				return nil, err
			}
			if !m.online {
				return nil, m.offlineErr
			}
			chatID := strings.TrimPrefix(args[3], "orca_session_id:")
			text := strings.TrimPrefix(args[4], "--text=")
			m.turnCounter++
			turn := m.turnCounter
			turnID, _ := json.Marshal(fmt.Sprintf("turn-%d", turn))
			m.sent[chatID] = append(m.sent[chatID], text)
			if m.replyBuilder != nil {
				m.entries[chatID] = append(m.entries[chatID], m.replyBuilder(chatID, text, turn)...)
			} else {
				m.entries[chatID] = append(m.entries[chatID],
					orcaEntry{
						ID:     m.nextID("u"),
						TurnID: turnID,
						Kind:   "message",
						Role:   "user",
						Text:   text,
					},
					orcaEntry{
						ID:     m.nextID("a"),
						TurnID: turnID,
						Kind:   "message",
						Role:   "assistant",
						Text:   fmt.Sprintf("reply(%s)#%d: %s", chatID, turn, text),
						State:  "done",
					},
				)
			}
			return mustEnvelope(t, map[string]any{"status": "ok"}), nil

		case strings.HasPrefix(cmd, "orchestration send"):
			if !m.online {
				return nil, m.offlineErr
			}
			m.sent["orchestration"] = append(m.sent["orchestration"], string(stdin))
			return mustEnvelope(t, map[string]any{"status": "sent"}), nil
		}
		return mustEnvelope(t, map[string]any{}), nil
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDeliveryQueue_AtomicPersistenceAndCorruptRecovery(t *testing.T) {
	dir := t.TempDir()
	q := newDeliveryQueue(dir, "proj-a", "bot-1", 10, nil)

	ok, dup, err := q.enqueue("home-chat", "msg:om_1", sendMessageReq{BotID: "bot-1", ChatID: "home-chat", Body: "first"}, true, false, "om_1", "offline")
	if err != nil || !ok || dup {
		t.Fatalf("enqueue 1 = (%v,%v,%v), want (true,false,nil)", ok, dup, err)
	}
	ok, dup, err = q.enqueue("home-chat", "msg:om_2", sendMessageReq{BotID: "bot-1", ChatID: "home-chat", Body: "second"}, true, false, "om_2", "offline")
	if err != nil || !ok || dup {
		t.Fatalf("enqueue 2 = (%v,%v,%v), want (true,false,nil)", ok, dup, err)
	}

	// Verify no temp files remain and queue.json is valid JSON.
	entries, err := os.ReadDir(filepath.Dir(q.path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".queue-") {
			t.Fatalf("leftover temp file found: %s", e.Name())
		}
	}

	reloaded := newDeliveryQueue(dir, "proj-a", "bot-1", 10, nil)
	snap := reloaded.pendingSnapshot("")
	if len(snap) != 2 || snap[0].Req.Body != "first" || snap[1].Req.Body != "second" || snap[0].Seq >= snap[1].Seq {
		t.Fatalf("unexpected reloaded pending queue: %+v", snap)
	}

	// Corrupt queue.json and ensure reload backs it up and starts clean.
	if err := os.WriteFile(q.path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := newDeliveryQueue(dir, "proj-a", "bot-1", 10, nil)
	if recovered.pendingCount() != 0 {
		t.Fatalf("expected 0 pending after corrupt recovery, got %d", recovered.pendingCount())
	}
	matches, _ := filepath.Glob(q.path + ".corrupt.*")
	if len(matches) != 1 {
		t.Fatalf("expected corrupt backup file, got %v", matches)
	}
}

func TestDelivery_OnlinePassThroughAndPreSendBaseline(t *testing.T) {
	mock := newDeliveryMockOrca()
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":       "proj-online",
		"offline_retry_ms": 20,
	})

	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if err := sess.Send("第一轮在线问题", "om_on_1", nil, nil); err != nil {
		t.Fatalf("Send 1 failed: %v", err)
	}
	ev1 := collectTurnEvents(t, sess.Events(), 2*time.Second)
	last1 := ev1[len(ev1)-1]
	if last1.Type != core.EventResult || !last1.Done || !strings.Contains(last1.Content, "reply(home-chat)#1: 第一轮在线问题") {
		t.Fatalf("unexpected turn 1 result: %+v", last1)
	}

	if err := sess.Send("第二轮在线问题", "om_on_2", nil, nil); err != nil {
		t.Fatalf("Send 2 failed: %v", err)
	}
	ev2 := collectTurnEvents(t, sess.Events(), 2*time.Second)
	last2 := ev2[len(ev2)-1]
	if last2.Type != core.EventResult || !last2.Done || !strings.Contains(last2.Content, "reply(home-chat)#2: 第二轮在线问题") {
		t.Fatalf("unexpected turn 2 result: %+v", last2)
	}
	if strings.Contains(last2.Content, "第一轮在线问题") {
		t.Fatalf("turn 2 leaked turn 1 reply: %q", last2.Content)
	}
	if ag.delivery.pendingCount() != 0 {
		t.Fatalf("expected 0 pending in online pass-through, got %d", ag.delivery.pendingCount())
	}
	if !ag.delivery.isDuplicate("home-chat", "msg:om_on_1") || !ag.delivery.isDuplicate("home-chat", "msg:om_on_2") {
		t.Fatal("expected delivered message IDs to be recorded")
	}
}

func TestDelivery_OfflinePersistAndOrderedBackgroundReplay(t *testing.T) {
	mock := newDeliveryMockOrca()
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":           "proj-offline",
		"offline_retry_ms":     25,
		"offline_max_retry_ms": 60,
	})

	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Orca goes offline.
	mock.setOnline(false)

	msgs := []struct {
		id   string
		body string
	}{
		{"om_off_1", "离线消息一"},
		{"om_off_2", "离线消息二"},
		{"om_off_3", "离线消息三"},
	}
	for _, m := range msgs {
		if err := sess.Send(m.body, m.id, nil, nil); err != nil {
			t.Fatalf("Send(%s) while offline returned error: %v", m.id, err)
		}
		evs := collectTurnEvents(t, sess.Events(), time.Second)
		last := evs[len(evs)-1]
		if last.Type != core.EventResult || !last.Done || last.Content != offlineQueuedNotice {
			t.Fatalf("Send(%s) offline event = %+v, want queued notice", m.id, last)
		}
	}

	if got := ag.delivery.pendingCount(); got != 3 {
		t.Fatalf("pendingCount = %d, want 3", got)
	}
	if got := mock.sentTo("home-chat"); len(got) != 0 {
		t.Fatalf("expected 0 messages sent while offline, got %v", got)
	}

	// Orca reconnects: background replayer must deliver all 3 in strict FIFO order.
	mock.setOnline(true)
	waitUntil(t, 3*time.Second, "all 3 offline messages replayed", func() bool {
		return ag.delivery.pendingCount() == 0 && len(mock.sentTo("home-chat")) == 3
	})

	wantOrder := []string{"离线消息一", "离线消息二", "离线消息三"}
	if got := mock.sentTo("home-chat"); !slices.Equal(got, wantOrder) {
		t.Fatalf("replayed order = %v, want %v", got, wantOrder)
	}
}

func TestDelivery_ProcessRestartRecoveryNoLossNoDuplicate(t *testing.T) {
	dataDir := t.TempDir()
	mock := newDeliveryMockOrca()

	// --- Process 1 ---
	runner1 := &mockRunner{handler: mock.handler(t)}
	ag1 := newTestAgent(t, runner1, map[string]any{
		"cc_data_dir":          dataDir,
		"cc_project":           "proj-restart",
		"offline_retry_ms":     30,
		"offline_max_retry_ms": 60,
	})
	sess1, err := ag1.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Send one confirmed message while online.
	if err := sess1.Send("已确认消息", "om_confirmed", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev := collectTurnEvents(t, sess1.Events(), 2*time.Second)
	if last := ev[len(ev)-1]; last.Type != core.EventResult || !strings.Contains(last.Content, "已确认消息") {
		t.Fatalf("unexpected confirmed result: %+v", last)
	}

	// 2. Orca goes offline; send two messages that get persisted to disk.
	mock.setOnline(false)
	for _, m := range []struct{ id, body string }{
		{"om_p1", "重启前排队1"},
		{"om_p2", "重启前排队2"},
	} {
		if err := sess1.Send(m.body, m.id, nil, nil); err != nil {
			t.Fatal(err)
		}
		_ = collectTurnEvents(t, sess1.Events(), time.Second)
	}

	// 3. Simulate process shutdown / restart while Orca is still offline.
	_ = sess1.Close()
	_ = ag1.Stop()

	// --- Process 2 ---
	mock.setOnline(true)
	runner2 := &mockRunner{handler: mock.handler(t)}
	ag2 := newTestAgent(t, runner2, map[string]any{
		"cc_data_dir":          dataDir,
		"cc_project":           "proj-restart",
		"offline_retry_ms":     20,
		"offline_max_retry_ms": 50,
	})
	if err := ag2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Pending messages must automatically replay on startup without any new Send.
	waitUntil(t, 3*time.Second, "post-restart replay", func() bool {
		return ag2.delivery.pendingCount() == 0 && len(mock.sentTo("home-chat")) == 3
	})
	want := []string{"已确认消息", "重启前排队1", "重启前排队2"}
	if got := mock.sentTo("home-chat"); !slices.Equal(got, want) {
		t.Fatalf("sent after restart = %v, want %v", got, want)
	}

	// Re-sending already-confirmed or already-replayed message IDs after restart must be deduplicated.
	sess2, err := ag2.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess2.Close()

	for _, dupID := range []string{"om_confirmed", "om_p1", "om_p2"} {
		if err := sess2.Send("重复投递", dupID, nil, nil); err != nil {
			t.Fatalf("duplicate Send(%s) returned error: %v", dupID, err)
		}
		evs := collectTurnEvents(t, sess2.Events(), time.Second)
		if last := evs[len(evs)-1]; last.Type != core.EventResult || !last.Done || last.Content != "" {
			t.Fatalf("duplicate Send(%s) event = %+v, want empty done result", dupID, last)
		}
	}
	if got := mock.sentTo("home-chat"); !slices.Equal(got, want) {
		t.Fatalf("duplicate sends reached Orca: %v", got)
	}
}

func TestDelivery_PerSessionStrictDedupAndCrossSessionIsolation(t *testing.T) {
	mock := newDeliveryMockOrca()
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":       "proj-dedup",
		"offline_retry_ms": 500,
		"chat_session_map": map[string]any{
			"oc_g1": "chat-a",
			"oc_g2": "chat-b",
		},
	})

	sessA, err := ag.StartSession(context.Background(), "chat-a")
	if err != nil {
		t.Fatal(err)
	}
	defer sessA.Close()
	sessB, err := ag.StartSession(context.Background(), "chat-b")
	if err != nil {
		t.Fatal(err)
	}
	defer sessB.Close()

	// Offline duplicate on session A should only enqueue once.
	mock.setOnline(false)
	if err := sessA.Send("msg A", "om_dup_offline", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = collectTurnEvents(t, sessA.Events(), time.Second)
	if err := sessA.Send("msg A retry", "om_dup_offline", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = collectTurnEvents(t, sessA.Events(), time.Second)
	if ag.delivery.pendingCount() != 1 {
		t.Fatalf("expected 1 pending after offline duplicate, got %d", ag.delivery.pendingCount())
	}

	// Same message ID in a different session (chat-b) is NOT blocked by chat-a.
	if err := sessB.Send("msg B", "om_dup_offline", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = collectTurnEvents(t, sessB.Events(), time.Second)
	if ag.delivery.pendingCount() != 2 {
		t.Fatalf("expected 2 pending across distinct sessions, got %d", ag.delivery.pendingCount())
	}

	mock.setOnline(true)
	ag.flushDeliverySession(context.Background(), "")
	waitUntil(t, 2*time.Second, "both sessions replayed", func() bool {
		return ag.delivery.pendingCount() == 0 && len(mock.sentTo("chat-a")) == 1 && len(mock.sentTo("chat-b")) == 1
	})
	if gotA := mock.sentTo("chat-a"); !slices.Equal(gotA, []string{"msg A"}) {
		t.Fatalf("chat-a sent = %v", gotA)
	}
	if gotB := mock.sentTo("chat-b"); !slices.Equal(gotB, []string{"msg B"}) {
		t.Fatalf("chat-b sent = %v", gotB)
	}
}

func TestDelivery_PreSendFlushMaintainsOrderBeforeLiveTurn(t *testing.T) {
	mock := newDeliveryMockOrca()
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":           "proj-order",
		"offline_retry_ms":     60000, // keep background timer idle so Send's pre-send flush does the work
		"offline_max_retry_ms": 60000,
	})

	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	mock.setOnline(false)
	for _, m := range []struct{ id, body string }{
		{"om_o1", "队列1"},
		{"om_o2", "队列2"},
	} {
		if err := sess.Send(m.body, m.id, nil, nil); err != nil {
			t.Fatal(err)
		}
		_ = collectTurnEvents(t, sess.Events(), time.Second)
	}

	// Orca is back online; send live message #3.
	mock.setOnline(true)
	if err := sess.Send("实时3", "om_o3", nil, nil); err != nil {
		t.Fatal(err)
	}
	evs := collectTurnEvents(t, sess.Events(), 2*time.Second)
	last := evs[len(evs)-1]
	if last.Type != core.EventResult || !strings.Contains(last.Content, "reply(home-chat)#3: 实时3") {
		t.Fatalf("unexpected live turn result: %+v", last)
	}

	want := []string{"队列1", "队列2", "实时3"}
	if got := mock.sentTo("home-chat"); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestDelivery_NonTransientRefusedNotQueuedAndToggleOff(t *testing.T) {
	mock := newDeliveryMockOrca()
	mock.sendErrOnce = &orcaCLIError{Code: "refused", Message: "policy refused"}
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project": "proj-refused",
	})
	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if err := sess.Send("blocked", "om_refused", nil, nil); err == nil {
		t.Fatal("expected refused error, got nil")
	}
	if ag.delivery.pendingCount() != 0 {
		t.Fatalf("permanent refused error must not be queued, pending=%d", ag.delivery.pendingCount())
	}

	// When offline_replay=false, transient offline errors must return directly without queueing.
	mock2 := newDeliveryMockOrca()
	runner2 := &mockRunner{handler: mock2.handler(t)}
	agOff := newTestAgent(t, runner2, map[string]any{
		"cc_project":     "proj-disabled",
		"offline_replay": false,
	})
	sessOff, err := agOff.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sessOff.Close()
	mock2.setOnline(false)
	if err := sessOff.Send("should fail", "om_fail", nil, nil); err == nil {
		t.Fatal("expected offline error when offline_replay=false")
	}
}

func TestDelivery_CompatPrivateIsolationFailClosed(t *testing.T) {
	mock := newDeliveryMockOrca()
	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":       "proj-iso",
		"offline_retry_ms": 60000,
		"user_session_map": map[string]any{
			"ou_member_a": "chat-a",
		},
	})

	ctxMember := core.WithSessionOrigin(context.Background(), core.SessionOrigin{
		ChatType: core.ChatTypePrivate,
		UserID:   "ou_member_a",
		ChatID:   "oc_dm_a",
		Admin:    false,
	})
	sess, err := ag.StartSession(ctxMember, "chat-a")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// 1. If Orca is offline BEFORE verifyPrivate runs, Send must still fail-closed (PR #9).
	mock.setOnline(false)
	if err := sess.Send("cannot verify", "om_iso_fail", nil, nil); !errors.Is(err, core.ErrSessionNotProvisioned) {
		t.Fatalf("private Send while offline = %v, want ErrSessionNotProvisioned", err)
	}
	if ag.delivery.pendingCount() != 0 {
		t.Fatalf("fail-closed private Send must not enqueue, pending=%d", ag.delivery.pendingCount())
	}

	// 2. If verifyPrivate passes and THEN agent send hits a transient offline error,
	// it is queued with Private=true. If the bound chat is closed before replay,
	// the replayer must drop it and NEVER fall back to Home Chat.
	mock.setOnline(true)
	mock.sendErrOnce = errors.New("dial unix /run/orca.sock: connect: connection refused")
	if err := sess.Send("queued private msg", "om_iso_q1", nil, nil); err != nil {
		t.Fatalf("Send with transient send error failed: %v", err)
	}
	_ = collectTurnEvents(t, sess.Events(), time.Second)
	if ag.delivery.pendingCount() != 1 {
		t.Fatalf("expected 1 queued private message, got %d", ag.delivery.pendingCount())
	}

	// Mark chat-a closed and bring Orca back online before replay.
	mock.mu.Lock()
	for _, ch := range mock.chats {
		if ch["id"] == "chat-a" {
			ch["closed"] = true
		}
	}
	mock.online = true
	mock.mu.Unlock()

	ag.flushDeliverySession(context.Background(), "")
	waitUntil(t, 2*time.Second, "closed private message dropped", func() bool {
		return ag.delivery.pendingCount() == 0
	})
	if len(mock.sentTo("home-chat")) != 0 || len(mock.sentTo("chat-a")) != 0 {
		t.Fatalf("dropped private message leaked: home=%v chat-a=%v", mock.sentTo("home-chat"), mock.sentTo("chat-a"))
	}

	// 3. Reopen chat-a and verify valid private queued message replays to chat-a only.
	mock.mu.Lock()
	for _, ch := range mock.chats {
		if ch["id"] == "chat-a" {
			ch["closed"] = false
		}
	}
	mock.sendErrOnce = errors.New("connection reset by peer")
	mock.mu.Unlock()
	if err := sess.Send("valid private msg", "om_iso_q2", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = collectTurnEvents(t, sess.Events(), time.Second)
	mock.setOnline(true)
	ag.flushDeliverySession(context.Background(), "")
	waitUntil(t, 2*time.Second, "valid private message replayed", func() bool {
		return ag.delivery.pendingCount() == 0 && len(mock.sentTo("chat-a")) == 1
	})
	if got := mock.sentTo("chat-a"); !slices.Equal(got, []string{"valid private msg"}) {
		t.Fatalf("chat-a sent = %v", got)
	}
	if len(mock.sentTo("home-chat")) != 0 {
		t.Fatalf("private replay leaked to home-chat: %v", mock.sentTo("home-chat"))
	}
}

func TestDelivery_CompatVisualCleaningAndCrossTurnNoReplyAndNewlines(t *testing.T) {
	mock := newDeliveryMockOrca()
	mock.replyBuilder = func(chatID, text string, turn int) []orcaEntry {
		turnID, _ := json.Marshal(fmt.Sprintf("turn-%d", turn))
		uID := mock.nextID("u")
		if turn == 1 {
			return []orcaEntry{
				{ID: uID, TurnID: turnID, Kind: "message", Role: "user", Text: text},
				{
					ID:     mock.nextID("a"),
					TurnID: turnID,
					Kind:   "message",
					Role:   "assistant",
					Text:   "汇总如下：\n\n::orca-visual{file=\"rev.png\" title=\"营收趋势\"}\n\n- 指标 A\n- 指标 B",
					State:  "done",
				},
			}
		}
		// Turn 2: intermediate NO_REPLY followed by actual final answer.
		return []orcaEntry{
			{ID: uID, TurnID: turnID, Kind: "message", Role: "user", Text: text},
			{ID: mock.nextID("a"), TurnID: turnID, Kind: "message", Role: "assistant", Text: "NO_REPLY", State: "done"},
			{ID: mock.nextID("a"), TurnID: turnID, Kind: "message", Role: "assistant", Text: "第二轮正文\n保留换行", State: "done"},
		}
	}

	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project": "proj-visual-turn",
	})
	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Turn 1: visual directive cleaned + newlines preserved.
	if err := sess.Send("看下营收", "om_v1", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev1 := collectTurnEvents(t, sess.Events(), 2*time.Second)
	got1 := ev1[len(ev1)-1].Content
	want1 := "汇总如下：\n\n（图表「营收趋势」请在 Orca 端查看）\n\n- 指标 A\n- 指标 B"
	if got1 != want1 {
		t.Fatalf("turn 1 content =\n%q\nwant:\n%q", got1, want1)
	}

	// Turn 2: intermediate NO_REPLY must not glue onto final answer or leak turn 1.
	if err := sess.Send("继续分析", "om_v2", nil, nil); err != nil {
		t.Fatal(err)
	}
	ev2 := collectTurnEvents(t, sess.Events(), 2*time.Second)
	got2 := ev2[len(ev2)-1].Content
	if got2 != "第二轮正文\n保留换行" {
		t.Fatalf("turn 2 content = %q, want %q", got2, "第二轮正文\n保留换行")
	}
	if strings.Contains(got2, "NO_REPLY") || strings.Contains(got2, "汇总如下") {
		t.Fatalf("turn 2 leaked NO_REPLY or turn 1: %q", got2)
	}
}

func TestDelivery_CompatSyncAsyncRepliesAfterOfflineReplay(t *testing.T) {
	mock := newDeliveryMockOrca()
	mock.replyBuilder = func(chatID, text string, turn int) []orcaEntry {
		turnID, _ := json.Marshal(fmt.Sprintf("turn-%d", turn))
		return []orcaEntry{
			{ID: mock.nextID("u"), TurnID: turnID, Kind: "message", Role: "user", Text: text},
			{
				ID:     mock.nextID("a"),
				TurnID: turnID,
				Kind:   "message",
				Role:   "assistant",
				Text:   "异步补投回复：::orca-visual{file=\"g.png\" title=\"趋势图\"}",
				State:  "done",
			},
		}
	}

	runner := &mockRunner{handler: mock.handler(t)}
	ag := newTestAgent(t, runner, map[string]any{
		"cc_project":            "proj-async",
		"sync_async_replies":    true,
		"sync_needs_you":        false,
		"item_poll_interval_ms": 25,
		"offline_retry_ms":      25,
		"offline_max_retry_ms":  50,
	})

	var pushedMu sync.Mutex
	var pushed []string
	var baselineDone atomic.Bool
	ag.StartAsyncReplies(func(text string) error {
		pushedMu.Lock()
		pushed = append(pushed, text)
		pushedMu.Unlock()
		return nil
	})

	// Wait until replySync establishes its initial baseline on home-chat.
	waitUntil(t, 2*time.Second, "async reply baseline", func() bool {
		ag.replies.mu.Lock()
		ok := ag.replies.homeID == "home-chat" && ag.replies.cursor != ""
		ag.replies.mu.Unlock()
		if ok {
			baselineDone.Store(true)
		}
		return ok
	})

	sess, err := ag.StartSession(context.Background(), "home-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Orca goes offline; queue one message.
	mock.setOnline(false)
	if err := sess.Send("离线后的异步问题", "om_async_off_1", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = collectTurnEvents(t, sess.Events(), time.Second)

	// Orca returns online: replayer sends message and wakes poller,
	// sync_async_replies pushes the cleaned reply to owner DM.
	mock.setOnline(true)
	waitUntil(t, 3*time.Second, "async reply pushed after offline replay", func() bool {
		pushedMu.Lock()
		defer pushedMu.Unlock()
		return len(pushed) == 1
	})

	pushedMu.Lock()
	got := pushed[0]
	pushedMu.Unlock()
	want := "异步补投回复：（图表「趋势图」请在 Orca 端查看）"
	if got != want {
		t.Fatalf("async reply = %q, want %q", got, want)
	}
}
