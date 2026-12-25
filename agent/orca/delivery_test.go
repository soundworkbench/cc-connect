package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var errRefused = errors.New("dial unix orca.sock: connect: connection refused")

// flakyOrca is fakeOrca behind a connection that can fail.
type flakyOrca struct {
	*fakeOrca
	t      *testing.T
	connMu sync.Mutex
	down   bool
	// onSend may replace the next send. deliver performs the real one.
	onSend func(deliver func()) error
	answer func(prompt string) string
}

func newFlakyOrca(t *testing.T) *flakyOrca { return &flakyOrca{fakeOrca: newFakeOrca(), t: t} }

func (f *flakyOrca) setDown(down bool) {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	f.down = down
}

func (f *flakyOrca) hookSend(hook func(deliver func()) error) {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	f.onSend = hook
}

func (f *flakyOrca) handle(args []string, stdin []byte) ([]byte, error) {
	f.connMu.Lock()
	down, hook, answer := f.down, f.onSend, f.answer
	send := len(args) > 1 && args[0] == "agent" && args[1] == "send"
	if send && !down {
		f.onSend = nil
	}
	f.connMu.Unlock()
	if down {
		return nil, errRefused
	}
	run := func() ([]byte, error) {
		out, err := f.run(f.t)(args, stdin)
		if send && answer != nil {
			f.set(func() {
				entries := f.entries[strings.TrimPrefix(args[3], "orca_session_id:")]
				entries[len(entries)-1]["text"] = answer(strings.TrimPrefix(args[4], "--text="))
			})
		}
		return out, err
	}
	if send && hook != nil {
		if err := hook(func() { _, _ = run() }); err != nil {
			return nil, err
		}
	}
	return run()
}

// shownReplies records what the bridge would show for replayed messages.
type shownReplies struct {
	mu   sync.Mutex
	list []string
}

func (r *shownReplies) deliver(key, quote, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, key+"|"+quote+"|"+text)
	return nil
}

func (r *shownReplies) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.list...)
}

func outboxAgent(t *testing.T, f *flakyOrca, dir string, extra map[string]any) (*Agent, *shownReplies) {
	t.Helper()
	opts := map[string]any{"cc_data_dir": dir, "cc_project": "demo", "offline_retry_ms": 20, "sync_needs_you": false}
	for k, v := range extra {
		opts[k] = v
	}
	a := newTestAgent(t, &mockRunner{handler: f.handle}, opts)
	shown := &shownReplies{}
	a.StartDeferredReplies(shown.deliver)
	return a, shown
}

func adminSession(t *testing.T, a *Agent, ctx context.Context) *Session {
	t.Helper()
	s, err := a.StartSession(core.WithSessionOrigin(ctx, core.SessionOrigin{UserID: isoAdmin, Admin: true, SessionKey: "k"}), "")
	if err != nil {
		t.Fatal(err)
	}
	return s.(*Session)
}

// sendFor returns the final reply the engine receives for a message.
func sendFor(t *testing.T, s *Session, text, id string) string {
	t.Helper()
	if err := s.Send(text, id, nil, nil); err != nil {
		t.Fatalf("Send(%s): %v", id, err)
	}
	events := collectTurnEvents(t, s.Events(), 3*time.Second)
	last := events[len(events)-1]
	if last.Type != core.EventResult {
		t.Fatalf("Send(%s) ended with %+v", id, last)
	}
	return last.Content
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); !ok(); time.Sleep(3 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestOfflineMessagesSurviveRestartInOrderWithoutDuplicates(t *testing.T) {
	f, dir := newFlakyOrca(t), t.TempDir()
	f.setDown(true)
	a, _ := outboxAgent(t, f, dir, nil)
	s := adminSession(t, a, context.Background())
	for _, m := range [][3]string{{"one", "m1", offlineNotice}, {"two\nlines", "m2", queuedNotice}, {"one", "m1", "NO_REPLY"}, {"three", "m3", queuedNotice}} {
		if got := sendFor(t, s, m[0], m[1]); got != m[2] {
			t.Fatalf("%s: got %q, want %q", m[1], got, m[2])
		}
	}
	info, err := os.Stat(a.outbox.path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger: %v %v", info, err)
	}
	_ = a.Stop()

	a, shown := outboxAgent(t, f, dir, nil)
	time.Sleep(60 * time.Millisecond)
	if f.total() != 0 || len(shown.all()) != 0 {
		t.Fatal("delivered while offline")
	}
	f.setDown(false)
	waitUntil(t, "three replies", func() bool { return len(shown.all()) == 3 })
	want := []string{"one", "two\nlines", "three"}
	if got := f.sentTo("home"); !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	if got := shown.all(); !slices.Equal(got, []string{"k|one|reply from home #1", "k|two lines|reply from home #2", "k|three|reply from home #3"}) {
		t.Fatalf("replies %q", got)
	}
	_ = a.Stop()

	a, shown = outboxAgent(t, f, dir, nil)
	s = adminSession(t, a, context.Background())
	if got := sendFor(t, s, "one", "m1"); got != "NO_REPLY" {
		t.Fatalf("redelivered message answered %q", got)
	}
	time.Sleep(60 * time.Millisecond)
	if f.total() != 3 || len(shown.all()) != 0 {
		t.Fatalf("repeated after a second restart: %q", f.sentTo("home"))
	}
}

func TestOnlineMessagesPassThroughTheOutbox(t *testing.T) {
	f := newFlakyOrca(t)
	a, shown := outboxAgent(t, f, t.TempDir(), nil)
	s := adminSession(t, a, context.Background())
	if got := sendFor(t, s, "hello", "m1"); got != "reply from home #1" {
		t.Fatalf("reply %q", got)
	}
	if got := sendFor(t, s, "hello", "m1"); got != "NO_REPLY" || f.total() != 1 {
		t.Fatalf("duplicate answered %q, sent %d", got, f.total())
	}
	if got := sendFor(t, s, "hello", "m2"); got != "reply from home #2" {
		t.Fatalf("same text under a new ID: %q", got)
	}
	// Another chat has its own message IDs.
	g, err := a.StartSession(context.Background(), "chat-g")
	if err != nil {
		t.Fatal(err)
	}
	if got := sendFor(t, g.(*Session), "hello", "m1"); got != "reply from chat-g #1" {
		t.Fatalf("other chat: %q", got)
	}
	a.replayer.mu.Lock()
	defer a.replayer.mu.Unlock()
	if a.replayer.running || len(shown.all()) != 0 {
		t.Fatal("replayer worked without kept messages")
	}
}

func TestRefusedMessageIsReportedAndMayBeRetried(t *testing.T) {
	f := newFlakyOrca(t)
	a, _ := outboxAgent(t, f, t.TempDir(), nil)
	s := adminSession(t, a, context.Background())
	f.hookSend(func(func()) error { return &orcaCLIError{Code: "refused", Message: "no"} })
	if err := s.Send("hello", "m1", nil, nil); err == nil || errors.Is(err, errOrcaOffline) {
		t.Fatalf("Send() error = %v", err)
	}
	if got := sendFor(t, s, "hello", "m1"); got != "reply from home #1" {
		t.Fatalf("retry answered %q", got)
	}
}

func TestInterruptedSendIsCheckedBeforeRetrying(t *testing.T) {
	t.Run("arrived, Orca still up", func(t *testing.T) {
		f := newFlakyOrca(t)
		a, _ := outboxAgent(t, f, t.TempDir(), nil)
		s := adminSession(t, a, context.Background())
		f.hookSend(func(deliver func()) error { deliver(); return errors.New("signal: killed") })
		if got := sendFor(t, s, "hello", "m1"); got != "reply from home #1" || f.total() != 1 {
			t.Fatalf("got %q after %d sends", got, f.total())
		}
	})
	t.Run("not arrived, connection lost", func(t *testing.T) {
		f := newFlakyOrca(t)
		a, shown := outboxAgent(t, f, t.TempDir(), nil)
		s := adminSession(t, a, context.Background())
		f.hookSend(func(func()) error { return errRefused })
		if got := sendFor(t, s, "hello", "m1"); got != offlineNotice {
			t.Fatalf("got %q", got)
		}
		waitUntil(t, "replay", func() bool { return len(shown.all()) == 1 })
		if f.total() != 1 {
			t.Fatalf("%d sends", f.total())
		}
	})
	for name, tc := range map[string]struct {
		arrived, rewritten bool
		reply              string
		sends              int
	}{
		"arrived before restart":     {arrived: true, reply: "reply from home #2", sends: 2},
		"not arrived before restart": {reply: "reply from home #2", sends: 2},
		"history gone after restart": {arrived: true, rewritten: true, reply: uncertainNotice, sends: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir := newFlakyOrca(t), t.TempDir()
			a, _ := outboxAgent(t, f, dir, nil)
			s := adminSession(t, a, context.Background())
			sendFor(t, s, "hello", "m0") // the same text already exists
			f.hookSend(func(deliver func()) error {
				if tc.arrived {
					deliver()
				}
				f.setDown(true)
				return errors.New("signal: killed")
			})
			if got := sendFor(t, s, "hello", "m1"); got != offlineNotice {
				t.Fatalf("got %q", got)
			}
			_ = a.Stop()
			if tc.rewritten {
				f.set(func() {
					f.entries["home"] = []map[string]any{{"kind": "message", "role": "assistant", "text": "summary"}}
				})
			}
			f.setDown(false)
			_, shown := outboxAgent(t, f, dir, nil)
			waitUntil(t, "outcome", func() bool { return len(shown.all()) == 1 })
			if got := shown.all()[0]; got != "k|hello|"+tc.reply || f.total() != tc.sends {
				t.Fatalf("shown %q after %d sends", got, f.total())
			}
		})
	}
}

func TestStopDropsAnInterruptedSendButShutdownKeepsIt(t *testing.T) {
	for _, shutdown := range []bool{true, false} {
		f := newFlakyOrca(t)
		a, _ := outboxAgent(t, f, t.TempDir(), nil)
		ctx, cancel := context.WithCancel(context.Background())
		s := adminSession(t, a, ctx)
		f.hookSend(func(func()) error {
			if shutdown {
				cancel()
			} else {
				_ = s.Close()
			}
			return errors.New("signal: killed")
		})
		if s.Send("hello", "m1", nil, nil) == nil {
			t.Fatal("interrupted send succeeded")
		}
		want := outboxDone
		if shutdown {
			want = outboxSending
		}
		if got := a.outbox.records[0].State; got != want {
			t.Fatalf("shutdown=%v: state %q, want %q", shutdown, got, want)
		}
		cancel()
	}
}

func TestArrivedNeedsProof(t *testing.T) {
	user := func(s string) orcaEntry { return orcaEntry{Kind: "message", Role: "user", Text: s} }
	bot := func(s string) orcaEntry { return orcaEntry{Kind: "message", Role: "assistant", Text: s} }
	hi := []orcaEntry{user("hi"), bot("yes")}
	for name, tc := range map[string]struct {
		before  []orcaEntry
		limited bool
		cur     []orcaEntry
		want    arrival
	}{
		"empty chat":          {nil, false, nil, arrivalAbsent},
		"first message":       {nil, false, hi, arrivalFound},
		"only the old one":    {hi, false, hi, arrivalAbsent},
		"repeated text":       {hi, false, append(slices.Clone(hi), hi...), arrivalFound},
		"growing answer":      {[]orcaEntry{user("x"), bot("ye")}, false, []orcaEntry{user("x"), bot("yes"), user("hi")}, arrivalFound},
		"disjoint history":    {hi, false, []orcaEntry{bot("other")}, arrivalUnknown},
		"weak overlap":        {append(slices.Clone(hi), bot("a"), bot("b")), true, []orcaEntry{bot("b"), user("hi")}, arrivalUnknown},
		"ambiguous alignment": {append(slices.Clone(hi), append(slices.Clone(hi), hi...)...), true, slices.Repeat(hi, 4), arrivalUnknown},
	} {
		b := &outbox{path: filepath.Join(t.TempDir(), "x")}
		r := &outboxRecord{ID: "m", Home: true, Req: &sendMessageReq{}}
		if err := b.begin(r, "home", &turnWindow{prompt: "hi", baselined: true, limited: tc.limited, prev: tc.before}, 50); err != nil {
			t.Fatal(err)
		}
		if got := r.arrived(&orcaReadResult{Entries: tc.cur, Limited: tc.limited}, 100); got != tc.want {
			t.Errorf("%s: got %d, want %d", name, got, tc.want)
		}
	}
}

func isoOutage(t *testing.T) (*isoRig, *flakyOrca) {
	t.Helper()
	r := newIsoRig(t)
	f := &flakyOrca{fakeOrca: r.orca, t: t}
	m := r.ag.runnerOverride.(*mockRunner)
	m.mu.Lock()
	m.handler = f.handle
	m.mu.Unlock()
	r.ag.replayer.every = 20 * time.Millisecond
	f.setDown(true)
	return r, f
}

func TestMemberMessagesReplayOnlyIntoTheirOwnSession(t *testing.T) {
	r, f := isoOutage(t)
	r.dm(isoA, "alpha")
	r.dm(isoB, "bravo")
	r.dm("ou_unbound", "charlie")
	r.waitText(dmKey(isoA), offlineNotice)
	r.waitText(dmKey(isoB), offlineNotice)
	r.waitText(dmKey("ou_unbound"), isoNotice)
	f.setDown(false)
	r.waitText(dmKey(isoA), "> alpha\n\nreply from chat-a #1")
	r.waitText(dmKey(isoB), "> bravo\n\nreply from chat-b #1")
	a, b := f.sentTo("chat-a"), f.sentTo("chat-b")
	if len(a) != 1 || !strings.Contains(a[0], "alpha") || len(b) != 1 || !strings.Contains(b[0], "bravo") || f.total() != 2 {
		t.Fatalf("chat-a=%q chat-b=%q total=%d", a, b, f.total())
	}
	if strings.Contains(r.p.texts(dmKey(isoA)), "chat-b") || strings.Contains(r.p.texts(dmKey(isoB)), "chat-a") {
		t.Fatal("a member saw another member's session")
	}
}

func TestReplayFailsClosedWhenTheBoundChatChanged(t *testing.T) {
	r, f := isoOutage(t)
	r.dm(isoA, "alpha")
	r.waitText(dmKey(isoA), offlineNotice)
	f.set(func() { f.chats[1]["home"] = true })
	f.setDown(false)
	time.Sleep(100 * time.Millisecond)
	if f.total() != 0 {
		t.Fatalf("%d messages sent to a chat that became Home", f.total())
	}
	rec := outboxRecord{Chat: "chat-a", Origin: &core.SessionOrigin{UserID: isoB, ChatType: core.ChatTypePrivate}}
	if r.ag.mayReplay(rec) {
		t.Fatal("chat-a accepted a message of member B")
	}
	rec.Origin = nil
	if r.ag.mayReplay(rec) {
		t.Fatal("a private chat accepted a message of an unknown sender")
	}
}

func TestReplayReopensAClosedMemberSession(t *testing.T) {
	r, f := isoOutage(t)
	r.dm(isoA, "alpha")
	r.waitText(dmKey(isoA), offlineNotice)
	// Orca answers again, but reopening the chat still fails for a while.
	f.set(func() { f.chats[1]["closed"], f.openErr = true, errRefused })
	f.setDown(false)
	r.eventually("attempts to reopen", func() bool { return len(f.openedChats()) >= 2 })
	if text := r.p.texts(dmKey(isoA)); f.total() != 0 || strings.Contains(text, isoNotice) {
		t.Fatalf("%d messages sent, shown %q", f.total(), text)
	}
	f.set(func() { f.openErr = nil })
	r.waitText(dmKey(isoA), "> alpha\n\nreply from chat-a #1")
	if got := f.sentTo("chat-a"); len(got) != 1 || f.total() != 1 {
		t.Fatalf("chat-a=%q total=%d", got, f.total())
	}
	if slices.ContainsFunc(f.openedChats(), func(id string) bool { return id != "chat-a" }) {
		t.Fatalf("opened %q", f.openedChats())
	}
}

func TestMessageIsKeptWhenReopeningIsInterrupted(t *testing.T) {
	r, f := isoOutage(t)
	f.set(func() { f.chats[1]["closed"], f.openErr = true, errRefused })
	f.setDown(false)
	r.dm(isoA, "alpha")
	r.waitText(dmKey(isoA), offlineNotice)
	f.set(func() { f.openErr = nil })
	r.waitText(dmKey(isoA), "> alpha\n\nreply from chat-a #1")
	if text := r.p.texts(dmKey(isoA)); f.total() != 1 || strings.Contains(text, isoNotice) {
		t.Fatalf("%d messages sent, shown %q", f.total(), text)
	}
}

func TestReplayCleansVisualsAndKeepsTurnsApart(t *testing.T) {
	r, f := isoOutage(t)
	f.answer = func(prompt string) string {
		if strings.Contains(prompt, "first") {
			return "NO_REPLY"
		}
		return "result\n\n::orca-visual{title=\"trend\" file=\"x.html\"}"
	}
	key := dmKey(isoAdmin)
	r.dm(isoAdmin, "first")
	r.waitText(key, offlineNotice)
	r.dm(isoAdmin, "second")
	r.waitText(key, queuedNotice)
	f.setDown(false)
	r.waitText(key, "> second\n\nresult\n\n（图表「trend」请在 Orca 端查看）")
	if text := r.p.texts(key); strings.Contains(text, "NO_REPLY") || strings.Contains(text, "::orca-visual") || strings.Contains(text, "> first") {
		t.Fatalf("shown %q", text)
	}
}

func TestReplayedHomeReplyIsNotPushedAgain(t *testing.T) {
	f := newFlakyOrca(t)
	a, shown := outboxAgent(t, f, t.TempDir(), map[string]any{"sync_async_replies": true, "item_poll_interval_ms": 10})
	var mu sync.Mutex
	var pushed []string
	a.StartAsyncReplies(func(s string) error {
		mu.Lock()
		defer mu.Unlock()
		pushed = append(pushed, s)
		return nil
	})
	s := adminSession(t, a, context.Background())
	sendFor(t, s, "before", "m0")
	f.setDown(true)
	if got := sendFor(t, s, "hello", "m1"); got != offlineNotice {
		t.Fatalf("got %q", got)
	}
	f.setDown(false)
	waitUntil(t, "replay", func() bool { return len(shown.all()) == 1 })
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(pushed) != 0 {
		t.Fatalf("also pushed %q", pushed)
	}
}

func TestDamagedOutboxKeepsReadableMessages(t *testing.T) {
	f, dir := newFlakyOrca(t), t.TempDir()
	path := openOutbox(dir, "demo", "bot-test-0001").path
	good, err := json.Marshal(outboxRecord{ID: "m2", Chat: "home", Home: true, State: outboxQueued,
		Origin: &core.SessionOrigin{Admin: true, SessionKey: "k"}, Req: &sendMessageReq{Body: "kept"}})
	if err != nil {
		t.Fatal(err)
	}
	damaged := fmt.Sprintf("{\"id\":\"m1\",\"sta\n%s\n{\"id\":\"m3\",\"state\":\"odd\"}\n\x00\x00", good)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	_, shown := outboxAgent(t, f, dir, nil)
	waitUntil(t, "replay", func() bool { return len(shown.all()) == 1 })
	if got := f.sentTo("home"); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("sent %q", got)
	}
	backups, _ := filepath.Glob(path + ".corrupt-*")
	if len(backups) != 1 {
		t.Fatalf("backups %q", backups)
	}
	if saved, _ := os.ReadFile(backups[0]); !bytes.Equal(saved, []byte(damaged)) {
		t.Fatal("backup differs from the damaged file")
	}
}

func TestUnreadableOutboxFallsBackToDirectSends(t *testing.T) {
	f, dir := newFlakyOrca(t), t.TempDir()
	if err := os.MkdirAll(openOutbox(dir, "demo", "bot-test-0001").path, 0o700); err != nil {
		t.Fatal(err)
	}
	a, _ := outboxAgent(t, f, dir, nil)
	if a.outbox != nil {
		t.Fatal("unreadable ledger in use")
	}
	if got := sendFor(t, adminSession(t, a, context.Background()), "hello", "m1"); got != "reply from home #1" {
		t.Fatalf("got %q", got)
	}
}

func TestOutboxDisabled(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"switched off": {"offline_queue": false},
		"no data dir":  {"cc_data_dir": ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			f, dir := newFlakyOrca(t), t.TempDir()
			a, _ := outboxAgent(t, f, dir, extra)
			s := adminSession(t, a, context.Background())
			for i := 1; i <= 2; i++ { // no ledger, so no deduplication
				if got := sendFor(t, s, "hello", "m1"); got != fmt.Sprintf("reply from home #%d", i) {
					t.Fatalf("got %q", got)
				}
			}
			f.setDown(true)
			if s.Send("hello", "m2", nil, nil) == nil {
				t.Fatal("offline send reported success")
			}
			for _, root := range []string{dir, "."} {
				if found, _ := filepath.Glob(filepath.Join(root, "*", "orca-outbox")); len(found) != 0 {
					t.Fatalf("ledger written to %q", found)
				}
				if found, _ := filepath.Glob(filepath.Join(root, "orca-outbox")); len(found) != 0 {
					t.Fatalf("ledger written to %q", found)
				}
			}
		})
	}
}

func TestScheduledInputIsNotKept(t *testing.T) {
	f := newFlakyOrca(t)
	a, _ := outboxAgent(t, f, t.TempDir(), nil)
	s := adminSession(t, a, context.Background())
	f.setDown(true)
	s.SetTurnHuman(false)
	if s.Send("heartbeat", "t1", nil, nil) == nil {
		t.Fatal("scheduled input was accepted while offline")
	}
	s.SetTurnHuman(true)
	if got := sendFor(t, s, "hello", "m1"); got != offlineNotice || len(a.outbox.records) != 1 {
		t.Fatalf("got %q, %d records", got, len(a.outbox.records))
	}
}
