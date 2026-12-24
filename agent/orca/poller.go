package orca

import (
	"context"
	"log/slog"
	"time"
)

// One poller owns all bot-wide CLI reads, including the startup baseline.
// The latest successful snapshots seed late joiners under Agent.mu. Diffs,
// event delivery and permission routes remain local to each session.
type botPoller struct {
	agent       *Agent
	client      *orcaClient
	ctx         context.Context
	cancel      context.CancelFunc
	ready, done chan struct{}
	wake        chan struct{}
	work        []orcaWorkerSnapshot
	items       []orcaItem

	// Only run accesses the schedule.
	activity, lastWork, lastItem time.Time
	empty                        int
	running                      bool
}

func (a *Agent) register(s *Session) {
	a.mu.Lock()
	if !s.isHomeChat {
		a.sessions[s] = struct{}{}
		a.mu.Unlock()
		return
	}
	a.ensurePollerLocked()
	s.poller = a.poller
	a.sessions[s] = struct{}{}
	select {
	case <-s.poller.ready:
		s.poller.seed(s)
	default: // run will seed all sessions before closing ready
	}
	a.mu.Unlock()
}

func (a *Agent) ensurePollerLocked() {
	// A new generation must not overlap a cancelled CLI call.
	for a.poller != nil && a.poller.ctx.Err() != nil {
		old := a.poller
		a.mu.Unlock()
		<-old.done
		a.mu.Lock()
		if a.poller == old {
			a.poller = nil
		}
	}
	if a.poller == nil {
		ctx, cancel := context.WithCancel(context.Background())
		a.poller = &botPoller{agent: a, client: a.client(), ctx: ctx, cancel: cancel,
			ready: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1)}
		go a.poller.run()
	}
}

func (a *Agent) AsyncRepliesEnabled() bool { return a.replies != nil }

// Keep one subscription alive across interactive session idle closes and
// bridge restarts, including before the first foreground Send.
func (a *Agent) StartAsyncReplies(deliver func(string) error) {
	if a.replies == nil || deliver == nil {
		return
	}
	a.mu.Lock()
	a.ensurePollerLocked()
	a.pushReply = deliver
	a.poller.notify()
	a.mu.Unlock()
	a.ensureDeliveryReplayer()
}

func (a *Agent) forgetSession(s *Session) {
	a.mu.Lock()
	delete(a.sessions, s)
	p := s.poller
	last := p != nil && a.pushReply == nil
	for other := range a.sessions {
		if other.poller == p {
			last = false
			break
		}
	}
	if last {
		p.cancel()
	}
	a.mu.Unlock()
	if last {
		<-p.done
		a.mu.Lock()
		if a.poller == p {
			a.poller = nil
		}
		a.mu.Unlock()
	}
}

func (p *botPoller) notify() {
	if p == nil {
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *botPoller) seed(s *Session) {
	s.workers.baseline(p.work)
	s.items.baseline(p.items)
}

func (p *botPoller) baseline() {
	a := p.agent
	work, err := p.client.listWork(p.ctx, a.botID)
	if err != nil {
		slog.Debug("orca: worker baseline skipped", "bot", a.botID, "error", err)
	}
	var items []orcaItem
	if a.syncNeedsYou && p.ctx.Err() == nil {
		items, err = p.client.listNeedsYouItems(p.ctx, a.botID)
		if err != nil {
			slog.Debug("orca: needs-you baseline skipped", "bot", a.botID, "error", err)
		}
	}
	a.mu.Lock()
	p.work, p.items = work, items
	for s := range a.sessions {
		if s.poller == p {
			p.seed(s)
		}
	}
	close(p.ready)
	a.mu.Unlock()
}

func (p *botPoller) subscribers() (sessions []*Session, busy bool, push func(string) error) {
	p.agent.mu.Lock()
	defer p.agent.mu.Unlock()
	push = p.agent.pushReply
	for s := range p.agent.sessions {
		if s.poller != p || !s.hasSent.Load() || !s.Alive() {
			continue
		}
		sessions = append(sessions, s)
		s.turnMu.Lock()
		busy = busy || s.turnActive
		s.turnMu.Unlock()
	}
	return
}

// A zero interval disables that read entirely. A failed work list never
// counts as evidence of inactivity.
func (p *botPoller) intervals(now time.Time, busy bool) (work, item time.Duration) {
	a := p.agent
	work, item = a.workPollEvery, a.itemPollEvery
	idle := now.Sub(p.activity)
	if !busy && !p.running && idle >= a.idleAfter {
		if p.empty >= 2 {
			work = 0
		}
		item = max(item, a.idleItemEvery)
		if idle >= a.deepIdleAfter {
			item = max(item, a.deepItemEvery)
		}
	}
	if !a.syncNeedsYou && a.replies == nil {
		item = 0
	}
	return
}

func (p *botPoller) run() {
	defer close(p.done)
	p.baseline()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var next <-chan time.Time
	for {
		force := false
		select {
		case <-p.ctx.Done():
			return
		case <-p.wake:
			force = true
			p.activity = time.Now()
			p.empty = 0
		case <-next:
		}
		next = nil
		sessions, busy, push := p.subscribers()
		if len(sessions) == 0 && push == nil {
			continue
		}
		if len(sessions) == 0 {
			// No worker subscribers remain to refresh a formerly busy snapshot.
			p.running = false
		}
		now := time.Now()
		work, item := p.intervals(now, busy)
		if len(sessions) > 0 && work > 0 && (force || now.Sub(p.lastWork) >= work) {
			p.lastWork = now
			wasRunning := p.running
			p.pollWork(sessions)
			force = force || (!wasRunning && p.running)
		}
		if item > 0 && (force || time.Since(p.lastItem) >= item) && p.ctx.Err() == nil {
			p.lastItem = time.Now()
			if len(sessions) > 0 && p.agent.syncNeedsYou && p.pollItems(sessions) {
				p.activity = time.Now()
				if work == 0 {
					p.lastWork = time.Now()
					p.pollWork(sessions)
				}
			}
			if push != nil && p.ctx.Err() == nil {
				p.pollReplies(push)
				p.lastItem = time.Now()
			}
		}
		work, item = p.intervals(time.Now(), busy)
		var due time.Time
		if len(sessions) > 0 && work > 0 {
			due = p.lastWork.Add(work)
		}
		if item > 0 && (due.IsZero() || p.lastItem.Add(item).Before(due)) {
			due = p.lastItem.Add(item)
		}
		if !due.IsZero() {
			timer.Reset(time.Until(due))
			next = timer.C
		}
	}
}

func (p *botPoller) pollWork(sessions []*Session) {
	work, err := p.client.listWork(p.ctx, p.agent.botID)
	if err != nil {
		slog.Debug("orca: poll workers failed", "bot", p.agent.botID, "error", err)
		p.empty = 0
		return
	}
	p.agent.mu.Lock()
	p.work = work
	p.agent.mu.Unlock()
	p.running = false
	for _, w := range work {
		if w.Active {
			p.running = true
			break
		}
	}
	if p.running {
		p.empty = 0
		p.activity = time.Now()
	} else {
		p.empty++
	}
	for _, s := range sessions {
		s.workers.apply(work, s.enqueue)
	}
}

func (p *botPoller) pollItems(sessions []*Session) bool {
	items, err := p.client.listNeedsYouItems(p.ctx, p.agent.botID)
	if err != nil {
		slog.Debug("orca: poll needs-you failed", "bot", p.agent.botID, "error", err)
		return false
	}
	p.agent.mu.Lock()
	p.items = items
	p.agent.mu.Unlock()
	// Cache misses too, so a failed detail read retries next cycle, not
	// once per subscriber in the same cycle.
	details := make(map[int]*orcaItem)
	lookup := func(number int) *orcaItem {
		if detail, ok := details[number]; ok {
			return detail
		}
		detail, err := p.client.showItem(p.ctx, number)
		if err != nil {
			slog.Warn("orca: show needs-you item failed", "item", number, "error", err)
		}
		details[number] = detail
		return detail
	}
	changed := false
	for _, s := range sessions {
		if s.items.apply(items, lookup, s.enqueue) {
			changed = true
		}
	}
	return changed
}
