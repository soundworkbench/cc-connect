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
	f.snap.State = "done"
	f.snap.Entries = append(f.snap.Entries,
		orcaEntry{Kind: "message", Role: "user", Text: "private prompt"},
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
		f.add("foreground", "foreground reply")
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
		f.add("direct", "direct reply")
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
		f.add("direct", "direct reply")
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
