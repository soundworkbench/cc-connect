package core

import (
	"strconv"
	"testing"
	"time"
)

// slowIdleDrainSession deliberately does not implement HasBackgroundWork.
// Its second Send runs longer than the idle timeout and completes by emitting
// a normal result, which exercises the debounce -> orphan drain path.
type slowIdleDrainSession struct {
	*controllableAgentSession
	sendStarted chan int
	sendCount   int
}

func newSlowIdleDrainSession(id string) *slowIdleDrainSession {
	return &slowIdleDrainSession{
		controllableAgentSession: newControllableSession(id),
		sendStarted:              make(chan int, 4),
	}
}

func (s *slowIdleDrainSession) Send(_ string, _ string, _ []ImageAttachment, _ []FileAttachment) error {
	s.sendCount++
	turn := s.sendCount
	s.sendStarted <- turn
	if turn == 2 {
		time.Sleep(360 * time.Millisecond)
	}
	if !s.Alive() {
		return nil
	}
	s.events <- Event{Type: EventResult, Content: "turn-" + strconv.Itoa(turn), Done: true}
	return nil
}

func waitIdleDrainCondition(t *testing.T, timeout time.Duration, condition func() bool, message string) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal(message)
		}
	}
}

func TestIdleClose_DebouncedOrphanDrainRearmsAfterSlowTurn(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	as := newSlowIdleDrainSession("debounced-idle")
	agent := &controllableAgent{nextSession: as}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { e.cancel(); _ = e.Stop() })
	e.SetDisplayConfig(DisplayCfg{Mode: "quiet", HideAgentFooter: true})
	idleTimeout := 120 * time.Millisecond
	e.SetAgentSessionIdleTimeout(idleTimeout)
	cfg := DefaultQueueBatchConfig()
	cfg.Debounce = 30 * time.Millisecond
	e.SetQueueBatchConfig(cfg)
	key := "test:debounced-idle"

	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "u", Content: "turn one", ReplyCtx: "one"})
	select {
	case turn := <-as.sendStarted:
		if turn != 1 {
			t.Fatalf("first send number = %d, want 1", turn)
		}
	case <-time.After(time.Second):
		t.Fatal("turn 1 was not sent")
	}
	waitIdleDrainCondition(t, time.Second, func() bool {
		for _, text := range p.getSent() {
			if text == "turn-1" {
				return true
			}
		}
		return false
	}, "turn 1 did not complete")
	// Turn 2 must arrive after Turn 1 has released the session lock and armed
	// the idle timer. Otherwise it takes the ordinary busy queue path instead
	// of holdIdleMessage -> drainOrphanedQueue -> drainPendingMessages.
	session := e.sessions.GetOrCreateActive(key)
	waitIdleDrainCondition(t, time.Second, func() bool {
		stateMu := false
		e.interactiveMu.Lock()
		state := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if state == nil {
			return false
		}
		state.mu.Lock()
		stateMu = state.agentSessionIdleToken != 0
		state.mu.Unlock()
		if !stateMu {
			return false
		}
		gen, ok := session.TryLock()
		if !ok {
			return false
		}
		session.Unlock(gen)
		return true
	}, "turn 1 did not release the session lock and arm idle timer")

	// The idle session accepts this message through holdIdleMessage. Once the
	// debounce window expires, drainOrphanedQueue calls drainPendingMessages
	// directly, without another processInteractiveMessageWith invocation.
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "u", Content: "turn two", ReplyCtx: "two"})
	select {
	case turn := <-as.sendStarted:
		if turn != 2 {
			t.Fatalf("second send number = %d, want 2", turn)
		}
	case <-time.After(time.Second):
		t.Fatal("turn 2 was not sent through the debounce drain")
	}

	// Turn 2 lasts well beyond the idle timeout. Check throughout the slow
	// Send, then wait for its normal result.
	deadline := time.Now().Add(time.Second)
	for {
		select {
		case <-as.closed:
			t.Fatal("idle timer closed the debounced turn")
		default:
		}
		for _, text := range p.getSent() {
			if text == "turn-2" {
				goto turnTwoDone
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("turn 2 did not return a reply")
		}
		time.Sleep(10 * time.Millisecond)
	}

turnTwoDone:

	// The timer is measured from turn 2's completion, so half its timeout is
	// still safe and the subsequent timeout closes the session normally.
	time.Sleep(idleTimeout / 2)
	select {
	case <-as.closed:
		t.Fatal("session closed before the post-turn idle timeout")
	default:
	}
	select {
	case <-as.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("session did not close after the rearmed idle timeout")
	}
}

func TestIdleClose_ForegroundTurnProtectsLiveSession(t *testing.T) {
	e := newTestEngine()
	e.SetAgentSessionIdleTimeout(15 * time.Millisecond)
	key := "test:foreground"
	as := newControllableSession("foreground")
	state := &interactiveState{
		agentSession:           as,
		eventsNeedResync:       false,
		foregroundTurnDepth:    1,
		agentSessionIdleToken:  1,
		agentSessionIdleCancel: func() {},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	e.cleanupInteractiveStateForIdleToken(key, state, 1, 15*time.Millisecond)

	select {
	case <-as.closed:
		t.Fatal("idle cleanup closed a live foreground turn")
	default:
	}
	e.interactiveMu.Lock()
	_, ok := e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if !ok {
		t.Fatal("foreground session state was removed by idle cleanup")
	}

	state.mu.Lock()
	state.foregroundTurnDepth = 0
	state.mu.Unlock()
	e.cleanupInteractiveStateForIdleToken(key, state, 1, 15*time.Millisecond)
	select {
	case <-as.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idle cleanup did not close the session after foreground turn ended")
	}
	e.interactiveMu.Lock()
	_, ok = e.interactiveStates[key]
	e.interactiveMu.Unlock()
	if ok {
		t.Fatal("idle cleanup left the state after foreground turn ended")
	}
}

func TestProcessInteractiveMessageWith_EarlyReturnReleasesForegroundGuard(t *testing.T) {
	t.Run("triage early return rearms idle timer", func(t *testing.T) {
		p := &taskCardPlatform{failurePlatform: failurePlatform{cujSegmentedPlatform: cujSegmentedPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}}
		as := newControllableSession("triage-early")
		agent := &controllableAgent{nextSession: as}
		e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { e.cancel(); _ = e.Stop() })
		e.SetAgentSessionIdleTimeout(100 * time.Millisecond)
		e.streamPreview.QuickLine.Enabled = true
		key := "test:triage-early"
		state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx", eventsNeedResync: false}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()
		e.handleTaskEvent(state, key, &TaskEvent{Kind: TaskStarted, TaskID: "task-1", Description: "work", Background: idleBoolPtr(true)})

		session := e.sessions.GetOrCreateActive(key)
		gen, ok := session.TryLock()
		if !ok {
			t.Fatal("failed to lock session")
		}
		e.processInteractiveMessageWith(p, &Message{Platform: "test", SessionKey: key, Content: "进度", ReplyCtx: "ctx"}, session, agent, e.sessions, key, "", key, gen)
		waitIdleDrainCondition(t, time.Second, func() bool {
			state.mu.Lock()
			defer state.mu.Unlock()
			return state.foregroundTurnDepth == 0 && state.agentSessionIdleToken != 0
		}, "triage early return leaked foreground guard or failed to rearm idle timer")
		if e.ctx.Err() != nil {
			t.Fatal("test context unexpectedly cancelled")
		}
	})

	t.Run("cancelled context early return releases guard", func(t *testing.T) {
		p := &stubPlatformEngine{n: "test"}
		e := newTestEngine()
		t.Cleanup(func() { _ = e.Stop() })
		e.SetAgentSessionIdleTimeout(100 * time.Millisecond)
		as := newControllableSession("cancelled-early")
		key := "test:cancelled-early"
		state := &interactiveState{agentSession: as, platform: p, eventsNeedResync: false}
		e.interactiveMu.Lock()
		e.interactiveStates[key] = state
		e.interactiveMu.Unlock()
		session := e.sessions.GetOrCreateActive(key)
		gen, ok := session.TryLock()
		if !ok {
			t.Fatal("failed to lock session")
		}
		e.cancel()
		e.processInteractiveMessageWith(p, &Message{Platform: "test", SessionKey: key, Content: "hello", ReplyCtx: "ctx"}, session, e.agent, e.sessions, key, "", key, gen)
		state.mu.Lock()
		depth := state.foregroundTurnDepth
		state.mu.Unlock()
		if depth != 0 {
			t.Fatalf("foregroundTurnDepth = %d after cancelled-context early return, want 0", depth)
		}
	})
}

func idleBoolPtr(v bool) *bool { return &v }

func TestDrainPendingMessages_RearmsIdleTimerAroundSlowTurn(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	as := newQueuingSession("queued")
	agent := &controllableAgent{nextSession: as}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { e.cancel(); _ = e.Stop() })
	idleTimeout := 120 * time.Millisecond
	e.SetAgentSessionIdleTimeout(idleTimeout)
	key := "test:queued"
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "u", Content: "turn one", ReplyCtx: "one"})
	waitIdleDrainCondition(t, time.Second, func() bool {
		as.sendMu.Lock()
		defer as.sendMu.Unlock()
		return len(as.sendCalls) >= 1
	}, "turn 1 was not sent")

	// Turn 2 is admitted while Turn 1 owns the session lock. After Turn 1's
	// result, processInteractiveMessageWith ends the foreground turn, arms the
	// idle timer, and drains this queued message in the same locked path.
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: key, UserID: "u", Content: "turn two", ReplyCtx: "two"})
	waitIdleDrainCondition(t, time.Second, func() bool {
		e.interactiveMu.Lock()
		state := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if state == nil {
			return false
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		return len(state.pendingMessages) == 1
	}, "turn 2 was not queued while turn 1 was running")
	as.events <- Event{Type: EventResult, Content: "turn one done", Done: true}
	waitIdleDrainCondition(t, time.Second, func() bool {
		as.sendMu.Lock()
		defer as.sendMu.Unlock()
		return len(as.sendCalls) >= 2
	}, "turn 2 was not sent by drainPendingMessages")

	// Keep Turn 2 in flight well beyond the idle timeout, then complete it.
	releaseTurn := time.NewTimer(180 * time.Millisecond)
	defer releaseTurn.Stop()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	sentResult := false
	for {
		select {
		case <-as.closed:
			t.Fatal("stale idle timer closed the queued foreground turn")
		default:
		}
		if !sentResult {
			select {
			case <-releaseTurn.C:
				as.events <- Event{Type: EventResult, Content: "turn two done", Done: true}
				sentResult = true
			default:
			}
		}
		for _, text := range p.getSent() {
			if text == "turn two done" {
				goto queuedTurnDone
			}
		}
		select {
		case <-deadline.C:
			t.Fatal("turn 2 did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}

queuedTurnDone:
	time.Sleep(idleTimeout / 2)
	select {
	case <-as.closed:
		t.Fatal("session closed before the post-turn idle timeout")
	default:
	}
	select {
	case <-as.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idle timer was not rearmed after queued turn")
	}
}

func TestRunCompress_ForegroundTurnProtectsIdleSession(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	agent := &stubCompressorAgent{cmd: "/compact"}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetAgentSessionIdleTimeout(30 * time.Millisecond)
	key := "test:compress"
	as := newQueuingSession("compress")
	state := &interactiveState{agentSession: as, platform: p, replyCtx: "ctx", eventsNeedResync: false}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	e.scheduleAgentSessionIdleClose(key, state)

	session := e.sessions.GetOrCreateActive(key)
	gen, ok := session.TryLock()
	if !ok {
		t.Fatal("failed to lock session for compression")
	}
	done := make(chan struct{})
	go func() {
		e.runCompress(state, session, e.sessions, key, p, "ctx", false, gen)
		close(done)
	}()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		as.sendMu.Lock()
		sent := len(as.sendCalls)
		as.sendMu.Unlock()
		if sent > 0 {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("compression Send was not called")
		case <-time.After(time.Millisecond):
		}
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case <-as.closed:
		t.Fatal("idle timer closed a live compression turn")
	default:
	}
	as.events <- Event{Type: EventResult, Done: true}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("compression did not finish")
	}
	select {
	case <-as.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idle timer was not rearmed after compression")
	}
}
