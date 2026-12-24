package orca

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type ownerPlatform struct {
	engineStubPlatform
	fail     bool
	attempts int
}

func (*ownerPlatform) OwnerReplyContext(string) (any, bool) { return "owner-dm", true }

func (p *ownerPlatform) Send(ctx context.Context, rc any, text string) error {
	p.attempts++
	if rc != "owner-dm" || p.fail {
		return errors.New("DM failed")
	}
	return p.engineStubPlatform.Send(ctx, rc, text)
}

// Mutate the transcript only while the shared poller is parked.
type replyFixture struct {
	ownerPlatform
	reads int
	snap  orcaReadResult
}

func (f *replyFixture) run(args []string, _ []byte) ([]byte, error) {
	switch strings.Join(args[:2], " ") {
	case "bot chats":
		return []byte(`{"chats":[{"id":"group"},{"id":"home","home":true}]}`), nil
	case "agent read":
		if args[2] != "orca_session_id:home" {
			return nil, errors.New("unexpected chat")
		}
		f.reads++
		return json.Marshal(f.snap)
	}
	return []byte("{}"), nil
}

func (f *replyFixture) start(t *testing.T, dir string, enabled bool) (*Agent, *core.Engine) {
	t.Helper()
	a := newTestAgent(t, &mockRunner{handler: f.run}, map[string]any{
		"cc_data_dir": dir, "cc_project": "demo", "sync_async_replies": enabled,
		"sync_needs_you": false, "item_poll_interval_ms": 1000,
	})
	engine := core.NewEngine("demo", a, []core.Platform{&f.ownerPlatform}, "", core.LangEnglish)
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Stop() })
	synctest.Wait()
	return a, engine
}

func (f *replyFixture) add(id, text string) {
	f.addFor("private prompt", id, text)
}

func (f *replyFixture) addFor(prompt, id, text string) {
	f.snap.State = "done"
	f.snap.Entries = append(f.snap.Entries,
		orcaEntry{Kind: "message", Role: "user", Text: prompt},
		orcaEntry{Kind: "message", Role: "assistant", ID: json.RawMessage(`"` + id + `"`), Text: text})
}

func readWatermark(t *testing.T, a *Agent) string {
	t.Helper()
	b, err := os.ReadFile(a.replies.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hex.DecodeString(string(b)); err != nil || len(b) != 64 {
		t.Fatal("expected only a cursor digest")
	}
	return string(b)
}

func TestAsyncRepliesDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		a, _ := f.start(t, t.TempDir(), false)
		advance(time.Hour)
		if a.AsyncRepliesEnabled() || len(a.runnerOverride.(*mockRunner).snapshotCalls()) != 0 || f.attempts != 0 {
			t.Fatal("disabled watcher performed work")
		}
	})
}

func TestAsyncRepliesBaselineFinalOnlyAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		f := &replyFixture{}
		f.add("old", "historical")
		a, engine := f.start(t, dir, true)
		before := readWatermark(t, a)
		f.add("new", "partial")
		f.snap.State = "streaming"
		advance(time.Second)
		if f.attempts != 0 || readWatermark(t, a) != before {
			t.Fatal("history or streaming text escaped")
		}
		f.snap.State = "completed"
		f.snap.Entries[3].Text = "answer\nNO_REPLY"
		advance(3 * time.Second)
		after := readWatermark(t, a)
		if before == after || !slices.Equal(f.sent, []string{"answer"}) {
			t.Fatalf("final deliveries %q", f.sent)
		}
		if err := engine.Stop(); err != nil {
			t.Fatal(err)
		}
		f.start(t, dir, true)
		advance(2 * time.Second)
		if f.attempts != 1 {
			t.Fatalf("replayed after restart: %q", f.sent)
		}
		f.add("another", "answer")
		advance(time.Second)
		if !slices.Equal(f.sent, []string{"answer", "answer"}) {
			t.Fatalf("distinct reply IDs with equal text: %q", f.sent)
		}
	})
}

func TestAsyncRepliesSilentAdvanceAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.snap.State = "idle"
		a, _ := f.start(t, t.TempDir(), true)
		prev := readWatermark(t, a)
		for i, text := range []string{" NO_REPLY ", "", " \n\t ", "no_reply\nNO_REPLY"} {
			f.add(string(rune('a'+i)), text)
			advance(time.Second)
			next := readWatermark(t, a)
			if f.attempts != 0 || next == prev {
				t.Fatalf("silent reply %d sent or not acknowledged", i)
			}
			prev = next
		}
		f.fail = true
		f.add("retry", "final")
		advance(time.Second)
		if f.attempts != 1 || readWatermark(t, a) != prev {
			t.Fatal("failed send consumed cursor or retried immediately")
		}
		f.fail = false
		advance(2 * time.Second)
		if f.attempts != 2 || !slices.Equal(f.sent, []string{"final"}) {
			t.Fatalf("retry deliveries: %q", f.sent)
		}
	})
}

func TestAsyncRepliesForegroundOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), true)
		before := readWatermark(t, a)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		if s.(*Session).poller != a.poller {
			t.Fatal("separate watcher")
		}
		if err := s.Send("prompt", "m1", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.addFor("prompt", "foreground", "foreground reply")
		f.snap.State = "running"
		advance(1200 * time.Millisecond)
		f.snap.State = "done"
		advance(2 * time.Second)
		events := collectTurnEvents(t, s.Events(), time.Second)
		if last := events[len(events)-1]; last.Content != "foreground reply" || !last.Done {
			t.Fatalf("foreground result %+v", last)
		}
		if f.attempts != 0 || readWatermark(t, a) == before {
			t.Fatal("foreground replayed or cursor not advanced")
		}
		_ = s.Close()
		f.add("async", "after idle close")
		advance(2 * time.Second)
		if !slices.Equal(f.sent, []string{"after idle close"}) {
			t.Fatalf("deliveries %q", f.sent)
		}
	})
}

func TestAsyncRepliesIdleAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		dir := t.TempDir()
		a, _ := f.start(t, dir, true)
		for _, other := range []*replySync{newReplySync(dir, "other", a.botID), newReplySync(dir, "demo", "other")} {
			if a.replies.dir == other.dir {
				t.Fatal("shared watermark namespace")
			}
		}
		advance(10 * time.Minute)
		reads := f.reads
		f.add("wrong", "wrong session")
		f.snap.OrcaSessionID = "group"
		advance(2 * time.Minute)
		if f.reads-reads != 2 || f.attempts != 0 {
			t.Fatalf("idle reads=%d pushes=%d", f.reads-reads, f.attempts)
		}
	})
}

func TestAsyncRepliesWakeImmediatelyBeforeSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), true)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		f.add("wake", "worker finished")
		if err := s.Send("prompt", "m", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.addFor("prompt", "direct", "direct reply")
		advance(2 * time.Second)
		if !slices.Equal(f.sent, []string{"worker finished"}) {
			t.Fatalf("pending wake lost or foreground duplicated: %q", f.sent)
		}
	})
}

func TestAsyncRepliesReadStraddlesForeground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), true)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		started, release := make(chan struct{}), make(chan struct{})
		runner := a.runnerOverride.(*mockRunner)
		runner.handler = func(args []string, stdin []byte) ([]byte, error) {
			if args[0] == "agent" && args[1] == "read" {
				runner.handler = f.run
				close(started)
				<-release
				// Stale result arrives after the turn was acknowledged.
				return []byte(`{"state":"done","entries":[{"kind":"message","role":"assistant","text":"stale"}]}`), nil
			}
			return f.run(args, stdin)
		}
		a.poller.notify()
		<-started
		if err := s.Send("prompt", "m", nil, nil); err != nil {
			t.Fatal(err)
		}
		f.addFor("prompt", "direct", "direct reply")
		advance(200 * time.Millisecond)
		events := collectTurnEvents(t, s.Events(), time.Second)
		if events[len(events)-1].Content != "direct reply" {
			t.Fatal("foreground missing")
		}
		close(release)
		advance(2 * time.Second)
		if f.attempts != 0 {
			t.Fatalf("stale read replayed: %q", f.sent)
		}
	})
}

func TestAsyncRepliesSharedHomeCronAndUserOwnOnlyTheirReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "historical\nreply")
		a, _ := f.start(t, t.TempDir(), true)
		start := func(prompt string) core.AgentSession {
			session, err := a.StartSession(context.Background(), "home")
			if err != nil {
				t.Fatal(err)
			}
			if err := session.Send(prompt, prompt, nil, nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return session
		}
		cron := start("#cron:s208")
		user := start("s93")
		f.add("wake", "**wake**\n\n- first\n- second")
		advance(200 * time.Millisecond)
		if len(cron.Events()) != 0 || len(user.Events()) != 0 || f.attempts != 0 {
			t.Fatal("unrelated wake escaped while both foreground prompts were pending")
		}
		f.addFor("#cron:s208", "cron", "scheduled\nresult")
		f.addFor("s93", "user", "approval\n\nreceived")
		long := strings.Repeat("**bold**\n\n- item\n- `code`\n", 200) + "end"
		f.add("async", long)
		advance(3 * time.Second)
		for s, want := range map[core.AgentSession]string{cron: "scheduled\nresult", user: "approval\n\nreceived"} {
			ev := collectTurnEvents(t, s.Events(), time.Second)
			if len(ev) != 2 || ev[0].Type != core.EventText || ev[0].Content != want || !ev[0].PreviewOnly ||
				ev[1].Type != core.EventResult || ev[1].Content != want {
				t.Fatalf("cross-turn events: %+v", ev)
			}
		}
		if len(f.sent) < 3 || f.sent[0] != "**wake**\n\n- first\n- second" || strings.Join(f.sent[1:], "") != long {
			t.Fatalf("lost, duplicated or flattened async messages: %d chunks", len(f.sent))
		}
	})
}

func TestAsyncRepliesRepeatedPromptAndIDLessWindowOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		const prompt = "scheduled check"
		const body = "**current**\n\n- x\n- y"
		user := orcaEntry{Kind: "message", Role: "user", Text: prompt}
		f.snap = orcaReadResult{State: "working", Entries: []orcaEntry{user}}
		a, _ := f.start(t, t.TempDir(), true)
		a.runnerOverride.(*mockRunner).handler = func(args []string, in []byte) ([]byte, error) {
			if args[0] == "agent" && args[1] == "read" && args[4] == "50" && len(f.snap.Entries) > defaultReadLimit {
				tail := f.snap
				tail.Entries = tail.Entries[len(tail.Entries)-defaultReadLimit:]
				tail.Limited = true
				return json.Marshal(tail)
			}
			return f.run(args, in)
		}
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(prompt, "m", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.snap.Entries = append(f.snap.Entries, orcaEntry{Kind: "message", Role: "assistant", Text: "previous result"})
		f.snap.State = "done"
		advance(200 * time.Millisecond)
		if len(s.Events()) != 0 {
			t.Fatal("the previous occurrence of the same prompt escaped")
		}
		f.snap.Entries = append(f.snap.Entries, user, orcaEntry{Kind: "message", Role: "assistant", Text: "draft"})
		f.snap.State = "working"
		advance(100 * time.Millisecond)
		for range 80 {
			f.snap.Entries = append(f.snap.Entries, orcaEntry{Kind: "tool", Name: "Read"})
		}
		f.snap.Entries = append(f.snap.Entries, orcaEntry{Kind: "message", Role: "assistant", Text: body})
		f.snap.State = "done"
		advance(3 * time.Second)
		events := collectTurnEvents(t, s.Events(), time.Second)
		if last := events[len(events)-1]; last.Type != core.EventResult || last.Content != body {
			t.Fatalf("wrong final: %+v", last)
		}
		if len(f.sent) != 0 {
			t.Fatalf("unexpected async replay: %q", f.sent)
		}
	})
}
