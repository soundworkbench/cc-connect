package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func replaySession(t *testing.T, a *Agent, chat string) *Session {
	t.Helper()
	s, err := a.StartSession(context.Background(), chat)
	if err != nil {
		t.Fatal(err)
	}
	return s.(*Session)
}

func submitMessage(t *testing.T, s *Session, body, id string) {
	t.Helper()
	if err := s.Send(body, id, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func sends(r *mockRunner) []recordedCall {
	var calls []recordedCall
	for _, c := range r.snapshotCalls() {
		if c.args[0] == "orchestration" {
			calls = append(calls, c)
		}
	}
	return calls
}

func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func readJournal(t *testing.T, q *deliveryQueue) (journal, string) {
	t.Helper()
	info, err := os.Stat(q.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("journal permissions %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(q.path)
	if err != nil {
		t.Fatal(err)
	}
	var j journal
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	return j, string(raw)
}

func awaitDrained(t *testing.T, q *deliveryQueue, receipts int) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, raw := readJournal(t, q)
		if len(j.Pending) == 0 && len(j.Seen) == receipts {
			return raw
		}
		if time.Now().After(deadline) {
			t.Fatalf("still pending=%d receipts=%d", len(j.Pending), len(j.Seen))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func retryNow(q *deliveryQueue) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, d := range q.Pending {
		d.Next = time.Now()
	}
	q.notify()
}

func TestOfflineFIFOAndRestartWithoutNewSession(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			var online atomic.Bool
			r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
				if args[0] == "orchestration" && !online.Load() {
					return nil, errors.New("dial: connection refused")
				}
				return []byte(`{"ok":true,"result":{}}`), nil
			}}
			opts := map[string]any{"cc_data_dir": t.TempDir()}
			a := newTestAgent(t, r, opts)
			s := replaySession(t, a, "alpha")
			submitMessage(t, s, "first-private", "m-1")
			ev := collectTurnEvents(t, s.Events(), time.Second)
			if len(ev) != 1 || ev[0].Content != "NO_REPLY" || !ev[0].Done {
				t.Fatal("queued turn did not release engine")
			}
			submitMessage(t, s, "changed duplicate", "m-1")
			submitMessage(t, s, "second-private", "m-2")
			state, raw := readJournal(t, a.queue)
			if len(state.Pending) != 2 || state.Pending[0].Body != "first-private" || state.Pending[1].Body != "second-private" || strings.Contains(raw, "changed duplicate") {
				t.Fatal("incorrect pending FIFO")
			}
			if len(sends(r)) != 1 {
				t.Fatal("duplicate or follower bypassed queue")
			}
			if restart {
				if err := a.Stop(); err != nil {
					t.Fatal(err)
				}
				online.Store(true)
				a = newTestAgent(t, r, opts)
			} else {
				online.Store(true)
				retryNow(a.queue)
			}
			if strings.Contains(awaitDrained(t, a.queue, 2), "private") {
				t.Fatal("delivered body retained")
			}
			calls := sends(r)
			if len(calls) != 3 || calls[1].stdin != "first-private" || calls[2].stdin != "second-private" {
				t.Fatal("replay out of order")
			}
			if flagValue(calls[0].args, "--subject") != flagValue(calls[1].args, "--subject") || flagValue(calls[1].args, "--chat") != "alpha" {
				t.Fatal("lost delivery identity")
			}
			if err := a.Stop(); err != nil {
				t.Fatal(err)
			}
			a = newTestAgent(t, r, opts)
			submitMessage(t, replaySession(t, a, "alpha"), "older event", "m-1")
			if len(sends(r)) != 3 {
				t.Fatal("duplicate after restart")
			}
		})
	}
}

func TestUncertainSendVerifiesReceiptWithoutResending(t *testing.T) {
	for _, immediate := range []bool{true, false} {
		t.Run(fmt.Sprintf("immediate=%t", immediate), func(t *testing.T) {
			var visible atomic.Bool
			visible.Store(immediate)
			var subject atomic.Value
			var checks atomic.Int32
			r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
				if args[0] == "orchestration" {
					subject.Store(flagValue(args, "--subject"))
					return nil, context.DeadlineExceeded
				}
				if args[0] == "agent" && args[2] == "orca_session_id:room" && flagValue(args, "--limit") == "100" {
					checks.Add(1)
					m, _ := subject.Load().(string)
					if !visible.Load() {
						return []byte(fmt.Sprintf(`{"result":{"limited":true,"entries":[{"kind":"message","role":"assistant","text":%q}]}}`, m)), nil
					}
					return []byte(fmt.Sprintf(`{"result":{"orcaSessionId":"room","entries":[{"kind":"message","role":"user","text":%q}]}}`, m)), nil
				}
				return []byte(`{"result":{}}`), nil
			}}
			opts := map[string]any{"cc_data_dir": t.TempDir()}
			a := newTestAgent(t, r, opts)
			s := replaySession(t, a, "room")
			submitMessage(t, s, "private text", "id")
			if checks.Load() != 1 || subject.Load() == "" {
				t.Fatal("missing immediate read-only check")
			}
			if !immediate {
				j, raw := readJournal(t, a.queue)
				if len(j.Pending) != 1 || !j.Pending[0].Check || strings.Contains(raw, "private text") {
					t.Fatal("ambiguous delivery not check-only")
				}
				if err := a.Stop(); err != nil {
					t.Fatal(err)
				}
				visible.Store(true)
				a = newTestAgent(t, r, opts)
				retryNow(a.queue)
			}
			if strings.Contains(awaitDrained(t, a.queue, 1), "private text") {
				t.Fatal("retained checked body")
			}
			if !immediate && checks.Load() != 2 {
				t.Fatal("no restart verification")
			}
			submitMessage(t, replaySession(t, a, "room"), "same event", "id")
			if len(sends(r)) != 1 {
				t.Fatal("ambiguous command executed twice")
			}
		})
	}
}

func TestOfflineExpiryAndRetryLimit(t *testing.T) {
	for _, expire := range []bool{true, false} {
		t.Run(fmt.Sprintf("expiry=%t", expire), func(t *testing.T) {
			r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
				if args[0] == "orchestration" {
					return []byte(`{"ok":false,"error":"service unavailable"}`), nil
				}
				return []byte(`{}`), nil
			}}
			opts := map[string]any{"cc_data_dir": t.TempDir(), "replay_max_retries": 2, "replay_ttl_sec": 60}
			a := newTestAgent(t, r, opts)
			start := time.Now()
			submitMessage(t, replaySession(t, a, "chat"), "expire-private", "m-exp")
			state, _ := readJournal(t, a.queue)
			if len(state.Pending) != 1 || state.Pending[0].Expires.Before(start.Add(time.Minute)) || state.Pending[0].Expires.After(time.Now().Add(time.Minute)) {
				t.Fatal("TTL not applied")
			}
			want := 1
			if expire {
				if err := a.Stop(); err != nil {
					t.Fatal(err)
				}
				a.queue.Pending[0].Expires = time.Now().Add(-time.Second)
				if err := a.queue.save(); err != nil {
					t.Fatal(err)
				}
				a = newTestAgent(t, r, opts)
			} else {
				want = 3
				retryNow(a.queue)
				deadline := time.Now().Add(time.Second)
				for {
					j, _ := readJournal(t, a.queue)
					if len(j.Pending) == 1 && j.Pending[0].Retries == 1 && !j.Pending[0].Check {
						if j.Pending[0].Next.Before(start.Add(2 * time.Second)) {
							t.Fatal("backoff did not increase")
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("first retry missing")
					}
					time.Sleep(time.Millisecond)
				}
				retryNow(a.queue)
			}
			if strings.Contains(awaitDrained(t, a.queue, 1), "expire-private") {
				t.Fatal("failed body retained")
			}
			submitMessage(t, replaySession(t, a, "chat"), "duplicate expired event", "m-exp")
			if len(sends(r)) != want {
				t.Fatalf("got %d sends, want %d", len(sends(r)), want)
			}
		})
	}
}

func TestReplayBotSessionAndCardIsolation(t *testing.T) {
	dir := t.TempDir()
	var online atomic.Bool
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if args[0] == "orchestration" && !online.Load() {
			return nil, errors.New("offline")
		}
		if strings.HasPrefix(strings.Join(args, " "), "bot item show") {
			return []byte(`{"result":{"item":{"number":9,"chat":{"id":"card-room"},"status":"needs_you","version":4}}}`), nil
		}
		return []byte(`{"result":{}}`), nil
	}}
	makeBot := func(bot string) *Agent { return newTestAgent(t, r, map[string]any{"cc_data_dir": dir, "bot_id": bot}) }
	a, b := makeBot("bot-A"), makeBot("bot-B")
	first := replaySession(t, a, "room-A")
	submitMessage(t, first, "alpha", "shared")
	submitMessage(t, replaySession(t, a, "room-B"), "beta", "shared")
	submitMessage(t, replaySession(t, b, "room-A"), "gamma", "shared")
	first.items.mu.Lock()
	first.items.itemRoutes[9] = itemRoute{Number: 9, ChatID: "card-room"}
	first.items.pendingReq["req-9"] = first.items.itemRoutes[9]
	first.items.mu.Unlock()
	submitMessage(t, first, "【决定】[#9] confirm", "shared")
	if err := first.RespondPermission("req-9", core.PermissionResult{Behavior: "allow", Message: "proceed"}); err != nil {
		t.Fatal(err)
	}
	if a.queue.path == b.queue.path {
		t.Fatal("bots share journal")
	}
	if err := a.Stop(); err != nil {
		t.Fatal(err)
	}
	online.Store(true)
	a = makeBot("bot-A")
	retryNow(a.queue)
	retryNow(b.queue)
	awaitDrained(t, a.queue, 4)
	awaitDrained(t, b.queue, 1)
	calls := sends(r)
	if len(calls) != 9 {
		t.Fatalf("got %d calls", len(calls))
	}
	got := map[string]string{}
	for _, c := range calls[4:] {
		bot, chat, item := flagValue(c.args, "--to"), flagValue(c.args, "--chat"), flagValue(c.args, "--item")
		if item != "" {
			if bot != "bot:bot-A" || chat != "" || item != "9" || flagValue(c.args, "--type") != "handoff" {
				t.Fatal("card misrouted")
			}
			if strings.Contains(c.stdin, "confirm") {
				got["confirm"] = item
			}
			if strings.Contains(c.stdin, "proceed") {
				got["proceed"] = item
			}
		} else {
			got[c.stdin] = bot + "/" + chat
		}
	}
	if got["alpha"] != "bot:bot-A/room-A" || got["beta"] != "bot:bot-A/room-B" || got["gamma"] != "bot:bot-B/room-A" || got["confirm"] != "9" || got["proceed"] != "9" {
		t.Fatal("lost or crossed routes")
	}
}

func TestOnlineConcurrentDuplicateAndCleanReceipt(t *testing.T) {
	r := &mockRunner{}
	a := newTestAgent(t, r, nil)
	s := replaySession(t, a, "room")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := s.Send("sensitive-body", "original-ID", nil, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	calls := sends(r)
	if len(calls) != 1 || calls[0].stdin != "sensitive-body" || strings.Contains(strings.Join(calls[0].args, " "), "sensitive-body") {
		t.Fatal("online path duplicated or leaked body")
	}
	raw := awaitDrained(t, a.queue, 1)
	for _, s := range []string{"sensitive-body", "original-ID", "room"} {
		if strings.Contains(raw, s) {
			t.Fatal("non-minimal receipt")
		}
	}
}

func TestDeliveryLogsAndJournalPrivacy(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	var online atomic.Bool
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if online.Load() {
			return []byte(`{}`), nil
		}
		if args[0] == "orchestration" {
			return nil, errors.New("connection refused")
		}
		return nil, errors.New("private-body simulated-credential")
	}}
	a := newTestAgent(t, r, nil)
	s := replaySession(t, a, "room")
	submitMessage(t, s, "private-body", "msg")
	_, raw := readJournal(t, a.queue)
	if strings.Contains(raw, "simulated-credential") || !strings.Contains(raw, "private-body") {
		t.Fatal("unexpected pending data")
	}
	online.Store(true)
	retryNow(a.queue)
	raw = awaitDrained(t, a.queue, 1)
	if err := a.Stop(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "delivery pending") {
		t.Fatal("log capture inactive")
	}
	for _, s := range []string{"private-body", "simulated-credential"} {
		if strings.Contains(logs.String(), s) || strings.Contains(raw, s) {
			t.Fatal("private data leaked")
		}
	}
	files, err := os.ReadDir(filepath.Dir(a.queue.path))
	if err != nil || len(files) != 1 || files[0].Name() != "queue.json" {
		t.Fatal("unexpected leftover temporary files")
	}
}

func TestReplayRejectsMovedCard(t *testing.T) {
	var moved atomic.Bool
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if args[0] == "orchestration" {
			return nil, errors.New("offline")
		}
		if strings.HasPrefix(strings.Join(args, " "), "bot item show") {
			chat := "original"
			if moved.Load() {
				chat = "somewhere-else"
			}
			return []byte(fmt.Sprintf(`{"result":{"item":{"number":3,"chat":{"id":%q},"status":"needs_you"}}}`, chat)), nil
		}
		return []byte(`{}`), nil
	}}
	a := newTestAgent(t, r, nil)
	submitMessage(t, replaySession(t, a, "main"), "【决定】[#3] accept", "card")
	moved.Store(true)
	retryNow(a.queue)
	raw := awaitDrained(t, a.queue, 1)
	if len(sends(r)) != 1 || strings.Contains(raw, "accept") {
		t.Fatal("moved card was sent or retained")
	}
}

func TestUnresolvedHomeDedupAfterRecovery(t *testing.T) {
	var online atomic.Bool
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if !online.Load() {
			return nil, errors.New("offline")
		}
		if args[1] == "chats" {
			return []byte(`{"result":{"chats":[{"id":"home-id","home":true}]}}`), nil
		}
		return []byte(`{}`), nil
	}}
	a := newTestAgent(t, r, nil)
	s := replaySession(t, a, "")
	submitMessage(t, s, "offline command", "om-home")
	online.Store(true)
	submitMessage(t, s, "duplicate", "om-home")
	submitMessage(t, s, "next", "om-next")
	if len(sends(r)) != 1 {
		t.Fatal("resolving Home bypassed queue")
	}
	retryNow(a.queue)
	awaitDrained(t, a.queue, 2)
	calls := sends(r)
	if len(calls) != 3 || calls[1].stdin != "offline command" || calls[2].stdin != "next" {
		t.Fatal("wrong Home order")
	}
}

func TestDisconnectedSendStaysReadOnlyAndDoesNotBlockOtherChat(t *testing.T) {
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if args[0] == "orchestration" && flagValue(args, "--chat") == "one" {
			return nil, errors.New("connection reset by peer")
		}
		if args[0] == "agent" {
			return nil, errors.New("temporarily unavailable")
		}
		return []byte(`{}`), nil
	}}
	a := newTestAgent(t, r, map[string]any{"replay_max_retries": 1})
	submitMessage(t, replaySession(t, a, "one"), "unknown", "id")
	submitMessage(t, replaySession(t, a, "two"), "independent", "id")
	retryNow(a.queue)
	awaitDrained(t, a.queue, 2)
	calls := sends(r)
	if len(calls) != 2 || flagValue(calls[1].args, "--chat") != "two" {
		t.Fatal("resent unknown outcome or stalled independent chat")
	}
}

func TestRejectedCommandRedactsDiagnosticsAndIsNotReplayed(t *testing.T) {
	r := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
		if args[0] == "orchestration" {
			return nil, errors.New("permission denied: simulated-credential private-body")
		}
		return []byte(`{}`), nil
	}}
	a := newTestAgent(t, r, nil)
	err := replaySession(t, a, "room").Send("private-body", "id", nil, nil)
	if err != errRejected {
		t.Fatal("unredacted or missing rejection")
	}
	if raw := awaitDrained(t, a.queue, 1); strings.Contains(raw, "private-body") || strings.Contains(raw, "simulated-credential") {
		t.Fatal("persisted rejected command or diagnostic")
	}
}
