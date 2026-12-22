package orca

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Counters and replies are inspected/changed only when synctest.Wait has
// parked the poller. No wall-clock sleeps or real CLI processes.
type pollFixture struct {
	work, list, show int
	status           string
	question         bool
}

func (f *pollFixture) run(args []string, _ []byte) ([]byte, error) {
	switch strings.Join(args[:min(3, len(args))], " ") {
	case "bot work list":
		f.work++
		if f.status != "" {
			return []byte(`{"ok":true,"result":{"items":[{"id":"worker","status":"` + f.status + `","summary":"result"}]}}`), nil
		}
	case "bot item list":
		f.list++
		if f.question {
			return []byte(`{"ok":true,"result":{"items":[{"number":7,"lastEventId":"e7"}]}}`), nil
		}
	case "bot item show":
		f.show++
		return []byte(`{"ok":true,"result":{"item":{"number":7,"status":"needs_you","lastEventId":"e7","question":{"decisions":[{"question":"Go?","replies":[{"label":"Yes"}]}]}}}}`), nil
	}
	return []byte(`{"ok":true,"result":{}}`), nil
}

func (f *pollFixture) agent(t *testing.T) *Agent {
	t.Helper()
	raw, err := New(map[string]any{"bot_id": "test", "orca_bin": "mock"})
	if err != nil {
		t.Fatal(err)
	}
	a := raw.(*Agent)
	a.runnerOverride = &mockRunner{handler: f.run}
	t.Cleanup(func() { _ = a.Stop() })
	return a
}

func startPolling(t *testing.T, a *Agent, ctx context.Context) *Session {
	t.Helper()
	raw, err := a.StartSession(ctx, "chat")
	if err != nil {
		t.Fatal(err)
	}
	s := raw.(*Session)
	if err := s.Send("hello", "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	_ = s.CancelTurn()
	synctest.Wait()
	if ev := <-s.Events(); ev.Type != core.EventResult {
		t.Fatalf("unexpected event: %+v", ev)
	}
	return s
}

func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestBotPollerSharedAndStopsWithLastSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pollFixture{}
		a := f.agent(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s1 := startPolling(t, a, ctx)
		s2 := startPolling(t, a, context.Background())
		if s1.poller != s2.poller || f.work != 3 || f.list != 3 {
			t.Fatalf("want one startup baseline and two send refreshes, got %+v", f)
		}
		f.question = true
		advance(6 * time.Second)
		if f.work != 6 || f.list != 5 || f.show != 1 {
			t.Fatalf("want 3 work, 2 list, 1 detail in six seconds across both sessions, got %+v", f)
		}
		for _, s := range []*Session{s1, s2} {
			select {
			case ev := <-s.Events():
				if ev.RequestID != "orca-item:7:e7" {
					t.Fatalf("unexpected event %+v", ev)
				}
			default:
				t.Fatal("missing decision")
			}
		}
		cancel()
		synctest.Wait()
		if _, ok := <-s1.Events(); ok {
			t.Fatal("cancelled session still open")
		}
		advance(6 * time.Second)
		if f.work != 9 || f.list != 7 || f.show != 1 {
			t.Fatalf("remaining subscriber: %+v", f)
		}
		_ = s2.Close()
		synctest.Wait()
		select {
		case <-s2.poller.done:
		default:
			t.Fatal("poller did not exit")
		}
		advance(time.Hour)
		if a.poller != nil || len(a.sessions) != 0 || f.work != 9 || f.list != 7 {
			t.Fatalf("poll after shutdown: %+v", f)
		}
	})
}

func TestBotPollerIdleSendWakeAndWorkerCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pollFixture{}
		a := f.agent(t)
		s := startPolling(t, a, context.Background())
		advance(2 * time.Minute)
		if f.work != 2+59 || f.list != 2+39 {
			t.Fatalf("active counts: %+v", f)
		}
		work, list := f.work, f.list
		advance(8 * time.Minute)
		if f.work != work || f.list-list != 32 {
			t.Fatalf("light idle counts: %+v", f)
		}
		list = f.list
		advance(2 * time.Minute)
		if f.work != work || f.list-list != 2 {
			t.Fatalf("deep idle counts: %+v", f)
		}

		f.status, f.question = "running", true
		if err := s.Send("wake", "m2", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if f.work != work+1 || f.list != list+3 || f.show != 1 || s.RunningTasks() != 1 {
			t.Fatalf("Send did not immediately refresh both lists: %+v", f)
		}
		for _, kind := range []core.EventType{core.EventTask, core.EventPermissionRequest} {
			select {
			case ev := <-s.Events():
				if ev.Type != kind || kind == core.EventTask && ev.Task.Kind != core.TaskStarted || kind == core.EventPermissionRequest && ev.RequestID != "orca-item:7:e7" {
					t.Fatalf("unexpected wake event: %+v", ev)
				}
			default:
				t.Fatalf("missing wake event %v", kind)
			}
		}
		_ = s.CancelTurn()
		synctest.Wait()
		if ev := <-s.Events(); ev.Type != core.EventResult {
			t.Fatalf("expected cancelled result, got %+v", ev)
		}
		advance(11 * time.Minute)
		if f.work != work+1+330 {
			t.Fatalf("in-flight worker lost active cadence: %+v", f)
		}
		f.status = "completed"
		advance(2 * time.Second)
		select {
		case ev := <-s.Events():
			if ev.Task == nil || ev.Task.Kind != core.TaskEnded || ev.Task.Summary != "result" || s.RunningTasks() != 0 {
				t.Fatalf("bad completion: %+v", ev)
			}
		default:
			t.Fatal("worker completion missing")
		}
		advance(11 * time.Minute)
		work = f.work
		if err := s.RespondPermission("orca-item:7:e7", core.PermissionResult{Behavior: "allow", Message: "Yes"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if f.work != work+1 {
			t.Fatal("decision did not wake worker poll")
		}
	})
}

func TestBotPollerDeepIdleAutomation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pollFixture{}
		s := startPolling(t, f.agent(t), context.Background())
		advance(11 * time.Minute)
		f.question = true
		advance(time.Minute)
		select {
		case ev := <-s.Events():
			if ev.RequestID != "orca-item:7:e7" || f.show != 1 {
				t.Fatalf("unexpected automated decision: %+v", ev)
			}
		default:
			t.Fatal("background decision not delivered in 60s")
		}
	})
}

func TestBotPollerConfigAndActivityGates(t *testing.T) {
	raw, err := New(map[string]any{"bot_id": "test", "orca_bin": "mock", "work_poll_ms": 4000, "item_poll_ms": 5000, "deep_idle_item_poll_ms": 90000})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p := &botPoller{agent: raw.(*Agent), activity: now.Add(-time.Hour), empty: 1}
	if w, i := p.intervals(now, false); w != 4*time.Second || i != time.Minute {
		t.Fatalf("single empty sample: %v %v", w, i)
	}
	p.empty = 2
	if w, i := p.intervals(now, true); w != 4*time.Second || i != 5*time.Second {
		t.Fatalf("busy: %v %v", w, i)
	}
	p.agent.syncNeedsYou = false
	if w, i := p.intervals(now, false); w != 0 || i != 0 {
		t.Fatalf("disabled: %v %v", w, i)
	}
}

func TestBotPollerIsolatedChatNeverSubscribes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pollFixture{}
		a := f.agent(t)
		a.chatSessionMap = map[string]string{"group": "isolated"}
		group, err := a.StartSession(context.Background(), "isolated")
		if err != nil {
			t.Fatal(err)
		}
		if err := group.Send("【决定】[#7] test", "group", nil, nil); err != nil {
			t.Fatal(err)
		}
		_ = group.(*Session).CancelTurn()
		synctest.Wait()
		if ev := <-group.Events(); ev.Type != core.EventResult || ev.SessionID != "isolated" || f.work != 0 || f.list != 0 || f.show != 0 {
			t.Fatalf("unexpected routing: %+v %+v", ev, f)
		}
		home := startPolling(t, a, context.Background())
		f.status, f.question = "running", true
		advance(6 * time.Second)
		if home.RunningTasks() != 1 || f.show != 1 {
			t.Fatal("missing home updates")
		}
		select {
		case ev := <-group.Events():
			t.Fatalf("home event in group: %+v", ev)
		default:
		}
		_ = home.Close()
		synctest.Wait()
		if a.poller != nil || !group.Alive() {
			t.Fatal("isolated chat kept poller running or was shut down")
		}
	})
}
