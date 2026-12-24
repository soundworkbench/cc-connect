package orca

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	offlineNotice   = "Orca 暂时离线，消息已保存，恢复后会按顺序自动补发，无需重发。"
	queuedNotice    = "前面还有消息等待补发，本条已保存，会按顺序发送，无需重发。"
	uncertainNotice = "这条消息发送时连接中断，无法确认 Orca 是否收到。为避免重复，没有自动重发，请核对后按需重发。"

	maxReplayTries  = 3
	maxReplyRetries = 5
)

// SetTurnHuman implements core.TurnOriginSetter. Scheduled and relayed input
// is never kept: its caller handles the failure, and it may be stale later.
func (s *Session) SetTurnHuman(human bool) { s.automated.Store(!human) }

// sendKept is Send for a person's message that is journaled in the outbox.
func (s *Session) sendKept(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	b := s.agent.outbox
	denied := s.verifyPrivate()
	if denied != nil && !errors.Is(denied, errOrcaOffline) {
		return denied
	}
	if known, _ := b.lookup(messageID, s.CurrentSessionID(), s.isHomeChat); known {
		return s.endWithoutTurn("NO_REPLY")
	}
	req, target := s.buildSendRequest(prompt, messageID, images, files, s.CurrentSessionID())
	if target == "" && !s.isHomeChat {
		return errors.New("orca: non-home session has no bound chat ID")
	}
	rec := &outboxRecord{ID: messageID, Chat: target, Home: s.isHomeChat, Origin: s.origin, Req: &req}
	known, err := b.admit(rec, denied != nil)
	switch {
	case known:
		return s.endWithoutTurn("NO_REPLY")
	case err != nil:
		slog.Error("orca: message not journaled", "bot", s.agent.botID, "error", err)
		if denied != nil {
			return denied
		}
		return s.deliver(req, target, nil)
	case denied != nil:
		s.agent.replayer.kick()
		return s.endWithoutTurn(offlineNotice)
	case !b.copyOf(rec).live:
		s.agent.replayer.kick()
		return s.endWithoutTurn(queuedNotice)
	}

	err = s.deliver(req, target, rec)
	switch {
	case err == nil:
		return nil
	case s.ctx.Err() != nil:
		if s.parent.Err() == nil {
			b.finish(rec) // stopped by the user, not by a shutdown
		}
		return err
	case errors.Is(err, errOrcaOffline):
		slog.Warn("orca: message kept until Orca is back", "bot", s.agent.botID, "error", err)
		b.release(rec)
		s.agent.replayer.kick()
		return s.endWithoutTurn(offlineNotice)
	}
	if b.copyOf(rec).State != outboxDone {
		b.forget(rec)
	}
	return err
}

// endWithoutTurn completes the engine's turn when no Orca turn was started.
func (s *Session) endWithoutTurn(text string) error {
	s.retireTurn()
	s.emit(core.Event{Type: core.EventResult, Content: text, SessionID: s.CurrentSessionID(), Done: true})
	return nil
}

// confirmSend handles a failed send command, whose message may nevertheless
// have arrived. nil means that it did.
func (s *Session) confirmSend(rec *outboxRecord, chat string, cause error) error {
	if s.ctx.Err() != nil || !unreachable(cause) {
		return cause
	}
	lost := connectionLost(cause)
	offline := fmt.Errorf("%w: %w", errOrcaOffline, cause)
	if chat == "" {
		if lost {
			return offline
		}
		return cause
	}
	snap, err := s.client.readSession(s.ctx, chat, maxReadLimit)
	if err != nil {
		if s.ctx.Err() == nil && (lost || unreachable(err)) {
			return offline
		}
		return cause
	}
	r := s.agent.outbox.copyOf(rec)
	switch r.arrived(snap, maxReadLimit) {
	case arrivalFound:
		slog.Info("orca: failed send had arrived", "chat", chat)
		return nil
	case arrivalAbsent:
		if !settled(snap) {
			return offline // it may still be queued behind the running turn
		}
		if lost {
			s.agent.outbox.requeue(rec, false)
			return offline
		}
	default:
		if lost {
			return offline
		}
	}
	return cause
}

func settled(snap *orcaReadResult) bool {
	return isDoneState(strings.ToLower(strings.TrimSpace(snap.State)))
}

// replayer delivers kept messages once Orca answers again. It runs only while
// messages are waiting. Each chat is replayed in order, one turn at a time.
type replayer struct {
	agent *Agent
	every time.Duration
	wake  chan struct{}
	wg    sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	running bool
	ctx     context.Context
	cancel  context.CancelFunc
	busy    map[string]bool // chats being replayed
	deliver func(sessionKey, quote, text string) error
}

func newReplayer(a *Agent, every time.Duration) *replayer {
	p := &replayer{agent: a, every: every, wake: make(chan struct{}, 1), busy: make(map[string]bool)}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p
}

// StartDeferredReplies implements core.DeferredReplySource and resumes the
// messages kept by an earlier process.
func (a *Agent) StartDeferredReplies(deliver func(sessionKey, quote, text string) error) {
	p := a.replayer
	if p == nil {
		return
	}
	p.mu.Lock()
	p.deliver = deliver
	if p.stopped {
		p.stopped = false
		p.ctx, p.cancel = context.WithCancel(context.Background())
	}
	p.mu.Unlock()
	p.kick()
}

func (p *replayer) kick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	if !p.running && len(p.agent.outbox.chats()) > 0 {
		p.running = true
		p.wg.Add(1)
		go p.run(p.ctx)
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *replayer) stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.stopped = true
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *replayer) run(ctx context.Context) {
	defer p.wg.Done()
	timer := time.NewTimer(p.every)
	defer timer.Stop()
	for {
		p.mu.Lock()
		if ctx.Err() != nil || (len(p.busy) == 0 && len(p.agent.outbox.chats()) == 0) {
			p.running = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		p.pass(ctx)
		timer.Reset(p.every)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-p.wake:
		}
	}
}

func (p *replayer) idleChats() []string {
	chats := p.agent.outbox.chats()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, chat := range chats {
		if !p.busy[chat] {
			out = append(out, chat)
		}
	}
	return out
}

// pass probes Orca once and starts replaying every idle chat.
func (p *replayer) pass(ctx context.Context) {
	a := p.agent
	if len(p.idleChats()) == 0 {
		return
	}
	home, err := a.client().findHomeChat(ctx, a.botID)
	if err != nil {
		slog.Debug("orca: kept messages still waiting", "bot", a.botID, "error", err)
		return
	}
	if home != "" {
		a.outbox.bindHome(home)
	}
	for _, chat := range p.idleChats() {
		if chat == "" {
			continue
		}
		p.mu.Lock()
		p.busy[chat] = true
		p.mu.Unlock()
		p.wg.Add(1)
		go p.drain(ctx, chat, bareSessionID(home) == chat)
	}
}

// drain replays one chat until it is empty or a message has to wait for the
// next pass.
func (p *replayer) drain(ctx context.Context, chat string, home bool) {
	defer p.wg.Done()
	empty := false
	for ctx.Err() == nil {
		rec, r := p.agent.outbox.next(chat)
		if rec == nil {
			empty = true
			break
		}
		if !p.replay(ctx, rec, r, home) {
			break
		}
	}
	p.mu.Lock()
	delete(p.busy, chat)
	p.mu.Unlock()
	if empty {
		p.kick()
	}
}

// replay handles one message and reports whether the next one may follow.
func (p *replayer) replay(ctx context.Context, rec *outboxRecord, r outboxRecord, home bool) bool {
	a := p.agent
	if !a.mayReplay(r) {
		slog.Warn("orca: kept message held back, its sender is no longer bound to the chat", "bot", a.botID)
		return false
	}
	s := newSession(ctx, a, r.Chat)
	s.isHomeChat = home && !a.isMappedSessionID(r.Chat)
	s.private = a.isUserSessionID(r.Chat)
	go s.deliverBackground()
	defer func() {
		_ = s.Close()
		for range s.events { // closed once the turn poller has exited
		}
	}()
	if s.verifyPrivate() != nil {
		return false
	}

	if r.State == outboxSending {
		snap, err := s.client.readSession(ctx, r.Chat, maxReadLimit)
		if err != nil {
			return false
		}
		got := r.arrived(snap, maxReadLimit)
		if got != arrivalFound && !settled(snap) {
			return false
		}
		switch got {
		case arrivalFound:
			a.outbox.finish(rec)
			a.noteReplayed(r.Chat)
			if s.isHomeChat && a.replies != nil {
				return true // the async reply watcher owns this answer
			}
			// Without a baseline the window opens at the latest such message.
			if err := s.startTurn(r.Chat, &turnWindow{prompt: r.Sent}, nil); err == nil {
				p.answer(ctx, s, r)
			}
			return true
		case arrivalUnknown:
			a.outbox.finish(rec)
			p.reply(ctx, r, uncertainNotice)
			return true
		}
		a.outbox.requeue(rec, false)
	}

	err := s.deliver(*r.Req, r.Chat, rec)
	switch {
	case err == nil:
		a.noteReplayed(r.Chat)
		p.answer(ctx, s, r)
		return true
	case ctx.Err() != nil || errors.Is(err, errOrcaOffline):
		return false
	case a.outbox.copyOf(rec).State == outboxDone:
		return true
	}
	slog.Warn("orca: kept message refused", "bot", a.botID, "attempt", r.Tries+1, "error", err)
	if r.Tries+1 < maxReplayTries {
		a.outbox.requeue(rec, true)
		return false
	}
	a.outbox.finish(rec)
	p.reply(ctx, r, fmt.Sprintf("这条消息补发失败，请重新发送：%v", err))
	return true
}

// mayReplay re-checks the binding of a member, which may have been changed
// while the message was waiting. It never picks another chat.
func (a *Agent) mayReplay(r outboxRecord) bool {
	if r.Origin == nil {
		return !a.isUserSessionID(r.Chat)
	}
	if r.Origin.Admin {
		return true
	}
	bound, err := a.ResolveSessionBinding(*r.Origin)
	return err == nil && bound != "" && bareSessionID(bound) == bareSessionID(r.Chat)
}

// noteReplayed lets open Home sessions receive the decisions and worker
// progress caused by a replayed message, as if they had sent it.
func (a *Agent) noteReplayed(chat string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for s := range a.sessions {
		if s.isHomeChat && s.poller != nil && bareSessionID(s.CurrentSessionID()) == bareSessionID(chat) {
			s.hasSent.Store(true)
			s.poller.notify()
		}
	}
}

// answer waits for the turn of a replayed message and forwards its result.
func (p *replayer) answer(ctx context.Context, s *Session, r outboxRecord) {
	for ev := range s.events {
		switch {
		case ev.Type == core.EventResult && ev.Done:
			p.reply(ctx, r, ev.Content)
			return
		case ev.Type == core.EventError:
			p.reply(ctx, r, fmt.Sprintf("这条消息已补发，但未能取得回复：%v", ev.Error))
			return
		}
	}
}

func (p *replayer) reply(ctx context.Context, r outboxRecord, text string) {
	p.mu.Lock()
	deliver := p.deliver
	p.mu.Unlock()
	if strings.TrimSpace(text) == "" {
		return
	}
	if deliver == nil || r.Origin == nil || r.Origin.SessionKey == "" {
		slog.Warn("orca: no conversation for the reply to a kept message", "bot", p.agent.botID)
		return
	}
	for try := 1; ; try++ {
		err := deliver(r.Origin.SessionKey, replayQuote(r.Req.Body), text)
		if err == nil {
			return
		}
		slog.Warn("orca: reply to a kept message not shown", "bot", p.agent.botID, "attempt", try, "error", err)
		if try == maxReplyRetries {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(p.every):
		}
	}
}

// replayQuote identifies the message without the sender header of the bridge.
func replayQuote(body string) string {
	if strings.HasPrefix(body, "[cc-connect ") {
		if _, rest, ok := strings.Cut(body, "\n"); ok {
			body = rest
		}
	}
	return oneLineClip(strings.TrimSpace(body), 40)
}
