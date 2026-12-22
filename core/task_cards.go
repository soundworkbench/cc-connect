package core

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// TaskEventKind is the step of a task's life an EventTask reports.
type TaskEventKind string

const (
	TaskStarted  TaskEventKind = "started"
	TaskProgress TaskEventKind = "progress"
	TaskUpdated  TaskEventKind = "updated"
	TaskEnded    TaskEventKind = "ended"
)

// TaskEvent is one lifecycle event of a task the agent runs beside the turn
// (a background command, a subagent). Fields an event does not carry are zero.
type TaskEvent struct {
	Kind        TaskEventKind
	TaskID      string
	Description string
	Background  *bool         // set when the event says whether the task runs in the background
	Hidden      bool          // housekeeping task the agent itself keeps out of view
	Step        string        // what the task is doing now, in the user's words
	StepGeneric bool          // Step is only the tool's generic label ("运行命令"), not the agent's own description
	StepCommand bool          // Step is a shell command: a long wait on it is the command's, not the model's
	Summary     string        // progress: one-line status; ended: result summary
	Status      string        // ended: "completed", "failed" or "stopped"
	Elapsed     time.Duration // agent-reported run time; 0 = unknown
}

// TaskStopper is implemented by agent sessions that can stop one task
// without ending the turn or the session. Task cards carry no stop button:
// the person asks the agent, which stops its own tasks.
type TaskStopper interface {
	StopTask(taskID string) error
}

// TaskCardState is what a task card shows.
type TaskCardState string

const (
	TaskCardRunning     TaskCardState = "running"
	TaskCardCompleted   TaskCardState = "completed"
	TaskCardFailed      TaskCardState = "failed"
	TaskCardStopped     TaskCardState = "stopped"
	TaskCardInterrupted TaskCardState = "interrupted"
)

// Live reports whether the task is still running on the card.
func (s TaskCardState) Live() bool { return s == TaskCardRunning }

// TaskCardView is the whole content of a task card; every text is ready to show.
type TaskCardView struct {
	State        TaskCardState
	Title        string // one task: "Background task: <name>"; several: "Background tasks: <state>"
	Label        string // one task: the state in a word (running, done, failed, stopped, interrupted); several: "", the title says it
	Line         string // one task — live: "<current step> · <elapsed>"; ended: "<outcome> · took <elapsed>"
	Summary      string // one task, ended only: the outcome part of Line
	DetailsTitle string
	Details      []string // one task: latest steps, oldest first
	FullTitle    string   // one task, ended only: names Full inside the details panel
	Full         string   // one task, ended only: the agent's own text, as is, inside the details panel
	// Rows lists the tasks of a card holding two or more, in the order they
	// joined it; empty for a card of one task, which uses Line and Details.
	Rows []TaskCardRow
	More string // rows kept off the body: "N more under Details"; "" = every row is on the body
	// SessionKey names the chat session the card belongs to.
	SessionKey string
	// Interrupted is what the card should say if a restart cuts it off.
	Interrupted string
	// Moved is what the old card says once the card is posted again below.
	Moved string
}

// TaskCardRow is one task on a card of several tasks.
type TaskCardRow struct {
	State     TaskCardState
	Waiting   bool   // running, but nothing from the task yet: no step, no progress line
	Mark      string // the sign in front of the row as text: ◐ running, ⏳ waiting, ✅ ❌ ⏹️ ⚠️ ended
	Text      string // "<name> · <step or outcome> · <time>"
	Shown     bool   // on the card's body; otherwise only in the details panel
	Details   []string
	FullTitle string // failed only: names Full
	Full      string // failed only: the raw error, cut short
}

// TaskCardPlatform is implemented by platforms that can show one updatable
// card of background tasks per session.
type TaskCardPlatform interface {
	SendTaskCard(ctx context.Context, replyCtx any, view TaskCardView) (any, error)
	UpdateTaskCard(ctx context.Context, handle any, view TaskCardView) error
}

const (
	taskCardDetailRows = 10
	taskCardRowsShown  = 8   // rows on the body of a card of several tasks
	taskRowSteps       = 5   // steps per task in the details of a card of several tasks
	taskRowNameRunes   = 24  // a task's name on its row
	taskRowTextRunes   = 30  // a row's step or outcome
	taskRowFullRunes   = 300 // a failed row's raw error in the details
	// taskOpenTogether: tasks due to show within this time of a card opening
	// join it at once, so a batch started together appears together.
	taskOpenTogether = time.Second
)

// cardTask is one background task the bridge follows.
type cardTask struct {
	key, sessionKey, taskID string
	seq                     uint64 // order of first sight; rows follow it
	agent                   AgentSession
	platform                TaskCardPlatform
	replyCtx                any

	desc       string
	background bool
	hidden     bool
	start      time.Time // when the task began; see startKnown
	startKnown bool      // start is the task's real start, not only when the bridge first heard of it
	showAt     time.Time // when the task may show on a card
	step       string
	generic    bool // step is a tool's generic label, not the agent's own description
	command    bool // step is a shell command
	recent     string
	cliLine    string    // the agent's latest progress line; recent may be the quick model's
	movedAt    time.Time // when the task last showed progress of its own: a new step or progress line
	still      bool      // the card has been idle: the latest progress line stands in for the step
	cliAt      time.Time // when the agent last wrote recent; zero = never
	details    []string
	steps      int // step changes seen, including those rotated out of details
	ended      bool
	endedAt    time.Time
	state      TaskCardState
	summary    string
	brief      string // completed: the quick model's one line for a long or raw summary
	condensing bool   // the quick model is writing brief; the settled card waits for it

	scheduled bool      // the show timer is set
	card      *taskCard // the card showing the task; nil until it shows

	summarizing    bool
	lastSummaryAt  time.Time
	summarizedRows int
}

// taskCard is the one live card of a session's background tasks. Tasks join
// it while any of its tasks runs; once all have ended it settles, and the
// next task opens a new card.
type taskCard struct {
	sessionKey string
	platform   TaskCardPlatform
	replyCtx   any
	tasks      []*cardTask // in the order they joined
	handle     any         // set under both m.mu and writeMu; read under either
	wake       chan struct{}

	// Gateway failure disables the heartbeat, but real task events can
	// still update the card. A failed platform handle is retired entirely.
	progressFailures int
	eventOnly        bool
	retired          bool

	// writeMu orders the card's platform writes: an update never lands on a
	// card that a move has already folded.
	writeMu   sync.Mutex
	followCtx any       // where a move posts the card: the latest reply's context
	placedAt  time.Time // when the card was posted where it is now
	below     int       // messages counted below the card since placedAt
	moving    bool
	finalDue  bool // settled while pushed up: moves once more when no turn runs
}

func (c *taskCard) allEnded() bool {
	for _, t := range c.tasks {
		if !t.ended {
			return false
		}
	}
	return true
}

func (c *taskCard) condensing() bool {
	for _, t := range c.tasks {
		if t.condensing {
			return true
		}
	}
	return false
}

// taskCardManager follows background tasks and keeps one card per session
// for them: opened once a task has run for openDelay, updated in place at
// most every minGap, and settled when all of its tasks have ended.
type taskCardManager struct {
	mu       sync.Mutex
	tasks    map[string]*cardTask // by session and task ID
	past     map[string]*cardTask // tasks ended within taskMemory, by session and task ID; outlives m.tasks
	open     map[string]*taskCard // the live card of each session
	follow   map[string]*taskCard // the card of each session that may still move down: live, or settled and due its last move
	busy     map[string]int       // foreground turns running, by session
	seq      uint64
	inflight *inflightStore // background tasks in progress, for resume after restart

	openDelay     time.Duration // a task ending sooner shows on no card
	minGap        time.Duration // between two updates of one card
	tick          time.Duration // how often a card is checked for changes
	idleBeat      time.Duration // a card unchanged this long shows a sign that its tasks are alive
	fetchProgress func(context.Context, QuickLineCfg, string, []map[string]string) (string, error)
	summaryGap    time.Duration // between two quick-model progress lines of one task
	cliStale      time.Duration // an agent progress line older than this lets the quick model write

	followAfter int           // messages below a card before it moves down
	followGap   time.Duration // between two placements of one card
}

func newTaskCardManager() *taskCardManager {
	return &taskCardManager{
		tasks:         make(map[string]*cardTask),
		past:          make(map[string]*cardTask),
		open:          make(map[string]*taskCard),
		follow:        make(map[string]*taskCard),
		busy:          make(map[string]int),
		openDelay:     10 * time.Second,
		minGap:        3 * time.Second,
		tick:          5 * time.Second,
		idleBeat:      25 * time.Second,
		fetchProgress: fetchQuickText,
		summaryGap:    30 * time.Second,
		cliStale:      60 * time.Second,

		followAfter: taskCardFollowAfter,
		followGap:   taskCardFollowGap,
	}
}

// handleTaskEvent routes an EventTask of the session behind state.
func (e *Engine) handleTaskEvent(state *interactiveState, sessionKey string, ev *TaskEvent) {
	if ev == nil || ev.TaskID == "" {
		return
	}
	state.mu.Lock()
	p, replyCtx, agent := state.platform, state.replyCtx, state.agentSession
	state.mu.Unlock()
	e.taskCards.handle(e, p, replyCtx, agent, sessionKey, ev)
}

func (m *taskCardManager) handle(e *Engine, p Platform, replyCtx any, agent AgentSession, sessionKey string, ev *TaskEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sessionKey + "\x00" + ev.TaskID
	t := m.tasks[key]
	if t == nil {
		t = m.past[key]
	}
	if t != nil && t.ended {
		m.reportedAgainLocked(e, t, ev)
		return
	}
	if t == nil {
		if ev.Kind == TaskEnded {
			return
		}
		tp, ok := p.(TaskCardPlatform)
		if !ok {
			return
		}
		m.seq++
		now := time.Now()
		t = &cardTask{key: key, sessionKey: sessionKey, taskID: ev.TaskID, seq: m.seq, agent: agent, platform: tp, replyCtx: replyCtx,
			start: now.Add(-ev.Elapsed), startKnown: ev.Kind == TaskStarted, showAt: now.Add(-ev.Elapsed).Add(m.openDelay), state: TaskCardRunning,
			movedAt: now}
		m.tasks[key] = t
	}
	if ev.Elapsed > 0 {
		if at := time.Now().Add(-ev.Elapsed); !t.startKnown || at.Before(t.start) {
			t.start, t.startKnown = at, true
		}
	}
	if ev.Description != "" {
		t.desc = ev.Description
	}
	if ev.Background != nil {
		t.background = *ev.Background
	}
	if ev.Hidden {
		t.hidden = true
	}
	if ev.Step != "" && ev.Step != t.step {
		t.step, t.still, t.generic, t.command = ev.Step, false, ev.StepGeneric, ev.StepCommand
		t.movedAt = time.Now()
		t.steps++
		t.details = append(t.details, ev.Step)
		if len(t.details) > taskCardDetailRows {
			t.details = t.details[len(t.details)-taskCardDetailRows:]
		}
	} else if ev.StepCommand && !t.command {
		t.command = true
	}
	switch ev.Kind {
	case TaskProgress:
		if ev.Summary != "" {
			t.recent, t.cliAt = ev.Summary, time.Now()
			if ev.Summary != t.cliLine {
				t.cliLine, t.movedAt = ev.Summary, t.cliAt
			}
		}
	case TaskEnded:
		if t.ended {
			break
		}
		t.ended, t.endedAt = true, time.Now()
		t.summary, t.state = ev.Summary, taskEndState(ev.Status)
		if t.state == TaskCardCompleted && t.card != nil {
			m.condenseLocked(e, t)
		}
	}
	m.scheduleLocked(e, t)
}

func taskEndState(status string) TaskCardState {
	switch status {
	case "failed":
		return TaskCardFailed
	case "stopped", "killed":
		return TaskCardStopped
	}
	return TaskCardCompleted
}

// reportedAgainLocked handles an event for a task that has already ended. The
// agent can report such a task again (a subagent it sends more work to keeps
// its ID, 11-12): it opens no card and does not count as running. Only a new
// result on a later end report replaces the outcome on the task's row of its
// original card. Caller holds m.mu.
func (m *taskCardManager) reportedAgainLocked(e *Engine, t *cardTask, ev *TaskEvent) {
	state := taskEndState(ev.Status)
	if ev.Kind != TaskEnded || t.card == nil || (ev.Summary == "" || ev.Summary == t.summary) && state == t.state {
		return
	}
	if ev.Summary != "" {
		t.summary = ev.Summary
	}
	t.state, t.brief = state, ""
	if state == TaskCardCompleted {
		m.condenseLocked(e, t)
	}
	if !t.condensing {
		m.refreshLocked(e, t.card)
	}
}

// refreshLocked shows a change on a card: a live card's own loop picks it up;
// a settled one is written once more. Caller holds m.mu.
func (m *taskCardManager) refreshLocked(e *Engine, c *taskCard) {
	if c.retired {
		return
	}
	if m.open[c.sessionKey] == c {
		poke(c.wake)
		return
	}
	if c.handle == nil {
		return
	}
	view := m.viewLocked(e, c)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if err := c.platform.UpdateTaskCard(e.ctx, c.handle, view); err != nil {
			slog.Warn("task card: update failed", "card", taskCardID(c), "error", err)
			return
		}
		cardEvent("task_card_update", c.sessionKey, taskCardID(c), "reason", "reported_again")
	}()
}

// taskMemory is how long an ended task is remembered after its record is gone.
const taskMemory = 24 * time.Hour

// scheduleLocked moves a task along after any change. Caller holds m.mu.
func (m *taskCardManager) scheduleLocked(e *Engine, t *cardTask) {
	switch {
	case t.card != nil:
		if t.ended {
			m.inflight.taskEnd(t.sessionKey, t.taskID)
		}
		poke(t.card.wake)
		m.maybeSummarizeLocked(e, t, false)
	case t.ended:
		m.dropLocked(t)
	case t.hidden:
		// Kept until it ends, so later frames without the flag do not show it.
	case t.background && !t.scheduled:
		t.scheduled = true
		time.AfterFunc(max(0, time.Until(t.showAt)), func() { m.show(e, t) })
	}
}

func (m *taskCardManager) dropLocked(t *cardTask) {
	if m.tasks[t.key] != t {
		return
	}
	delete(m.tasks, t.key)
	m.inflight.taskEnd(t.sessionKey, t.taskID)
	if !t.ended {
		return
	}
	for k, o := range m.past {
		if time.Since(o.endedAt) > taskMemory {
			delete(m.past, k)
		}
	}
	m.past[t.key] = t
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// show puts a task that has run for openDelay on its session's live card,
// or opens a card for it with every task of the session due within
// taskOpenTogether.
func (m *taskCardManager) show(e *Engine, t *cardTask) {
	m.mu.Lock()
	if t.card != nil || t.ended || t.hidden || m.tasks[t.key] != t || e.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if c := m.open[t.sessionKey]; c != nil {
		m.joinLocked(c, t)
		poke(c.wake)
		id, n := taskCardID(c), len(c.tasks)
		m.mu.Unlock()
		cardEvent("task_card_join", t.sessionKey, id, "task", t.taskID, "tasks", n)
		return
	}
	c := &taskCard{sessionKey: t.sessionKey, platform: t.platform, replyCtx: t.replyCtx, followCtx: t.replyCtx, wake: make(chan struct{}, 1)}
	m.open[t.sessionKey] = c
	batch := []*cardTask{t}
	for _, o := range m.tasks {
		if o != t && o.sessionKey == t.sessionKey && o.card == nil && o.scheduled && !o.ended && !o.hidden && o.background &&
			time.Until(o.showAt) <= taskOpenTogether {
			batch = append(batch, o)
		}
	}
	sort.Slice(batch, func(a, b int) bool { return batch[a].seq < batch[b].seq })
	for _, o := range batch {
		m.joinLocked(c, o)
	}
	view := m.viewLocked(e, c)
	m.mu.Unlock()

	handle, err := c.platform.SendTaskCard(e.ctx, c.replyCtx, view)
	m.mu.Lock()
	if err != nil {
		if m.open[c.sessionKey] == c {
			delete(m.open, c.sessionKey)
		}
		for _, o := range c.tasks {
			m.dropLocked(o)
		}
		m.mu.Unlock()
		slog.Warn("task card: send failed", "task", t.taskID, "error", err)
		return
	}
	c.handle, c.placedAt = handle, time.Now()
	m.follow[c.sessionKey] = c
	for _, o := range c.tasks {
		m.maybeSummarizeLocked(e, o, false)
	}
	n, id := len(c.tasks), taskCardID(c)
	m.mu.Unlock()
	cardEvent("task_card_open", c.sessionKey, id, "task", t.taskID, "tasks", n, "reason", "background_over_open_delay")
	go m.run(e, c, view)
}

// joinLocked puts t on c and records it for resume after a restart. Caller holds m.mu.
func (m *taskCardManager) joinLocked(c *taskCard, t *cardTask) {
	t.card = c
	c.tasks = append(c.tasks, t)
	m.inflight.taskOpen(t.sessionKey, t.taskID, t.desc)
}

const taskCardFailureLimit = 3

// Both the quick gateway and platform adapters wrap HTTP status in errors.
var permanentTaskCardError = regexp.MustCompile(`(?i)\bHTTP(?: status)?[: ]+(401|403|404|410)\b`)

func stopTaskCardRefresh(err error, failures int) bool {
	return failures >= taskCardFailureLimit || errors.Is(err, ErrNotSupported) || permanentTaskCardError.MatchString(err.Error())
}

// retireLocked forgets an unusable handle. Remember its tasks like other
// interrupted cards so late progress cannot reopen the same broken card.
func (m *taskCardManager) retireLocked(c *taskCard) {
	c.retired = true
	if m.open[c.sessionKey] == c {
		delete(m.open, c.sessionKey)
	}
	if m.follow[c.sessionKey] == c {
		delete(m.follow, c.sessionKey)
	}
	for _, t := range c.tasks {
		if !t.ended {
			t.ended, t.endedAt, t.state = true, time.Now(), TaskCardInterrupted
		}
		m.dropLocked(t)
	}
}

// run owns a card's updates after it opened: changes are merged so the card
// is written at most every minGap, and the elapsed minutes stay current. A
// card that has not changed for idleBeat (a subagent writing, not calling
// tools) gets a sign of life: the quick model's next progress line when it
// can write one, and each running task's line flips between its step and its
// latest progress. Once all of its tasks have ended the card settles and
// leaves the session, so the next task opens a new card.
func (m *taskCardManager) run(e *Engine, c *taskCard, shown TaskCardView) {
	tick := time.NewTicker(m.tick)
	defer tick.Stop()
	changed := time.Now()
	failures := 0
	for {
		if !sleepCtx(e.ctx, m.minGap) {
			return
		}
		select {
		case <-c.wake:
		case <-tick.C:
		case <-e.ctx.Done():
			return
		}
		m.mu.Lock()
		if c.eventOnly {
			tick.Stop()
		}
		view := m.viewLocked(e, c)
		if !c.eventOnly && !c.allEnded() && sameTaskView(view, shown) && time.Since(changed) >= m.idleBeat {
			for _, t := range c.tasks {
				if !t.ended {
					t.still = !t.still
					m.maybeSummarizeLocked(e, t, true)
				}
			}
			view = m.viewLocked(e, c)
		}
		final, waiting := c.allEnded(), c.condensing()
		if final && !waiting {
			if m.open[c.sessionKey] == c {
				delete(m.open, c.sessionKey)
			}
			for _, t := range c.tasks {
				m.dropLocked(t)
			}
		}
		m.mu.Unlock()
		if waiting || !final && sameTaskView(view, shown) {
			continue
		}
		c.writeMu.Lock()
		err := c.platform.UpdateTaskCard(e.ctx, c.handle, view)
		id := taskCardID(c)
		if err != nil {
			failures++
			if final || stopTaskCardRefresh(err, failures) {
				m.mu.Lock()
				m.retireLocked(c)
				m.mu.Unlock()
				c.writeMu.Unlock()
				slog.Warn("task card: refresh stopped", "card", id, "failures", failures, "error", err)
				return
			}
			c.writeMu.Unlock()
			continue
		}
		c.writeMu.Unlock()
		failures = 0
		shown, changed = view, time.Now()
		if final {
			cardEvent("task_card_end", c.sessionKey, id, "tasks", len(view.Rows), "reason", string(view.State))
			m.mu.Lock()
			m.settledLocked(e, c)
			m.mu.Unlock()
			return
		}
		cardEvent("task_card_update", c.sessionKey, id, "reason", string(view.State))
	}
}

// taskCardID names c's card for logs. Caller holds m.mu or c.writeMu.
func taskCardID(c *taskCard) string { return cardHandleID(c.platform, c.handle) }

func cardHandleID(p TaskCardPlatform, handle any) string {
	if id, ok := p.(PreviewIdentifier); ok && handle != nil {
		return id.PreviewID(handle)
	}
	return ""
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func sameTaskView(a, b TaskCardView) bool {
	return a.State == b.State && a.Title == b.Title && a.Label == b.Label && a.Line == b.Line && a.More == b.More &&
		slices.Equal(a.Details, b.Details) && slices.EqualFunc(a.Rows, b.Rows, func(x, y TaskCardRow) bool {
		return x.State == y.State && x.Mark == y.Mark && x.Text == y.Text && x.Shown == y.Shown && x.Full == y.Full && slices.Equal(x.Details, y.Details)
	})
}

func taskMinutes(start time.Time) int { return int(time.Since(start) / time.Minute) }

// taskShown is how one task reads on a card: its name, state, and a line
// made of a step or outcome and a time.
type taskShown struct {
	name, label     string
	state           TaskCardState
	waiting         bool   // running with no step and no progress line yet
	text, time      string // the line's two parts: step or outcome, elapsed or took
	fullTitle, full string // ended: the agent's own text when the line shows something shorter
}

// taskShownLocked reads t for its card. Caller holds m.mu.
func taskShownLocked(i *I18n, t *cardTask) taskShown {
	s := taskShown{name: t.desc, state: TaskCardRunning, label: i.T(MsgTaskWorking)}
	if s.name == "" {
		s.name = i.T(MsgTaskUntitled)
	}
	if !t.ended {
		s.text = liveStep(t)
		var slow bool
		s.time, slow = liveTaskTime(i, t)
		if slow && s.text == "" {
			s.text = i.T(MsgStillWorking)
		}
		// A tool's generic label counts as a step: it says the task has begun
		// (a command was launched, a subagent called a tool).
		s.waiting = t.steps == 0 && t.recent == ""
		return s
	}
	s.state = t.state
	s.text = clipLines(t.summary, 1, 300)
	switch t.state {
	case TaskCardFailed:
		s.label = i.T(MsgTaskLabelFailed)
		s.text = failureLine(i, t.summary)
	case TaskCardStopped:
		s.label = i.T(MsgTaskLabelStopped)
		if !readableLine(t.summary) {
			s.text = ""
		}
		s.text = outcomeAfterName(s.text, t.desc)
	case TaskCardInterrupted:
		s.label = i.T(MsgTaskLabelCutOff)
	default:
		s.label = i.T(MsgTaskLabelDone)
		if cliDoneRe.MatchString(t.summary) {
			s.text = ""
		} else if !briefEnough(t.summary) {
			s.text = t.brief
			if s.text == "" {
				s.text = firstSentence(t.summary, taskBriefRunes)
			}
		}
		s.text = outcomeAfterName(s.text, t.desc)
	}
	if t.summary != "" && s.text != t.summary && !cliDoneRe.MatchString(t.summary) && outcomeAfterName(t.summary, t.desc) != "" {
		s.fullTitle, s.full = i.T(MsgTaskFullText), clipRunesKeepLines(t.summary, taskCardFullRunes)
	}
	if t.startKnown {
		s.time = i.T(MsgTaskTookShort)
		if n := int(t.endedAt.Sub(t.start) / time.Minute); n >= 1 {
			s.time = i.Tf(MsgTaskTook, n)
		}
	}
	return s
}

var (
	// cliDoneRe is the CLI's own line for a command that finished: it says
	// nothing the card's state does not.
	cliDoneRe = regexp.MustCompile(`^Background command ".*" completed`)
	// emptyOutcomeRe is an outcome that only restates the state: "（任务）已完成",
	// "done", or the quick model's "无" for a result with nothing in it.
	emptyOutcomeRe = regexp.MustCompile(`(?i)^(?:（任务）|\(任务\)|任务|the task |task )?(?:已经|已|is |has )?` +
		`(?:完成|做完|完毕|结束|执行完毕|执行完成|运行完毕|运行完成|成功|停止|终止|done|complete|completed|finished|succeeded|stopped)?了?$|^无$`)
)

// outcomeAfterName is a task's outcome as its row or card shows it, after the
// task's name: a leading copy of the name goes, and an outcome that then only
// restates the state ("统计文档目录任务已完成") is empty.
func outcomeAfterName(text, name string) string {
	const cut = " \t。.！!，,：:；;·-—"
	text = strings.TrimSpace(text)
	rest := text
	if name = strings.TrimSpace(name); name != "" && len(text) >= len(name) && strings.EqualFold(text[:len(name)], name) {
		rest = strings.TrimLeft(text[len(name):], cut)
		text = rest
	}
	if emptyOutcomeRe.MatchString(strings.Trim(rest, cut)) {
		return ""
	}
	return text
}

// viewLocked renders the card. Caller holds m.mu.
func (m *taskCardManager) viewLocked(e *Engine, c *taskCard) TaskCardView {
	var v TaskCardView
	if len(c.tasks) == 1 {
		v = oneTaskView(e.i18n, c.sessionKey, c.tasks[0])
	} else {
		v = manyTasksView(e.i18n, c.sessionKey, c.tasks)
	}
	v.Moved = e.i18n.T(MsgPreviewMoved)
	return v
}

// oneTaskView is the card of a single task: the task's name as the title, its
// state as a label, and one line under it.
func oneTaskView(i *I18n, sessionKey string, t *cardTask) TaskCardView {
	s := taskShownLocked(i, t)
	v := TaskCardView{
		State:        s.state,
		Title:        i.Tf(MsgTaskTitle, s.name),
		Label:        s.label,
		Line:         joinTaskLine(s.text, s.time),
		DetailsTitle: i.T(MsgTaskDetails),
		Details:      append([]string(nil), t.details...),
		SessionKey:   sessionKey,
		Interrupted:  i.Tf(MsgTaskInterrupted, s.name),
	}
	if v.Line == "" {
		v.Line = s.label
	}
	if t.ended {
		v.Summary, v.FullTitle, v.Full = s.text, s.fullTitle, s.full
	}
	return v
}

// taskMark is the sign in front of a task's row as text.
func taskMark(s TaskCardState, waiting bool) string {
	switch s {
	case TaskCardCompleted:
		return "✅"
	case TaskCardFailed:
		return "❌"
	case TaskCardStopped:
		return "⏹️"
	case TaskCardInterrupted:
		return "⚠️"
	}
	if waiting {
		return "⏳"
	}
	return "◐"
}

// taskRow is a task's row: "<name> · <step or outcome> · <time>".
func taskRow(s taskShown) TaskCardRow {
	return TaskCardRow{State: s.state, Waiting: s.waiting, Mark: taskMark(s.state, s.waiting),
		Text: joinTaskLine(clipRunes(s.name, taskRowNameRunes), joinTaskLine(clipRunes(s.text, taskRowTextRunes), s.time))}
}

// markedRow is a row as one line of text, its mark first.
func markedRow(r TaskCardRow) string { return r.Mark + " " + r.Text }

// manyTasksView is the card of several tasks: one row per task, each task's
// steps in the folded details, and a title that carries the state, with no
// separate label. While tasks run the title counts those ended; once all
// have ended it says how they went: done when all completed, failed when any
// failed, else interrupted or stopped.
func manyTasksView(i *I18n, sessionKey string, tasks []*cardTask) TaskCardView {
	v := TaskCardView{
		DetailsTitle: i.T(MsgTaskDetails),
		SessionKey:   sessionKey,
		Rows:         make([]TaskCardRow, len(tasks)),
	}
	shown := make([]taskShown, len(tasks))
	cut := []string{i.Tf(MsgTaskTitleMany, i.T(MsgTaskLabelCutOff))}
	for k, t := range tasks {
		s := taskShownLocked(i, t)
		shown[k] = s
		row := taskRow(s)
		steps := t.details
		if len(steps) > taskRowSteps {
			steps = steps[len(steps)-taskRowSteps:]
		}
		for _, step := range steps {
			row.Details = append(row.Details, clipRunes(step, 2*taskRowTextRunes))
		}
		if s.state == TaskCardFailed && s.full != "" {
			row.FullTitle, row.Full = s.fullTitle, clipRunesKeepLines(t.summary, taskRowFullRunes)
		}
		v.Rows[k] = row
		if s.state.Live() {
			cut = append(cut, taskMark(TaskCardInterrupted, false)+" "+clipRunes(s.name, taskRowNameRunes))
		} else {
			cut = append(cut, markedRow(row))
		}
	}
	v.Interrupted = strings.Join(cut, "\n")
	var state string
	v.State, state = manyTasksState(i, shown)
	v.Title = i.Tf(MsgTaskTitleMany, state)
	showRows(&v)
	if hidden := len(v.Rows) - taskCardRowsShown; hidden > 0 {
		v.More = i.Tf(MsgTaskMoreRows, hidden)
	}
	return v
}

// manyTasksState is the state of a card of several tasks and its words:
// "running", "running <ended>/<all>", "done", "<n> failed", "interrupted" or
// "stopped".
func manyTasksState(i *I18n, tasks []taskShown) (TaskCardState, string) {
	count := map[TaskCardState]int{}
	for _, s := range tasks {
		count[s.state]++
	}
	switch {
	case count[TaskCardRunning] > 0:
		if ended := len(tasks) - count[TaskCardRunning]; ended > 0 {
			return TaskCardRunning, i.Tf(MsgTaskWorkingCount, ended, len(tasks))
		}
		return TaskCardRunning, i.T(MsgTaskWorking)
	case count[TaskCardFailed] > 0:
		return TaskCardFailed, i.Tf(MsgTaskLabelFailedCount, count[TaskCardFailed])
	case count[TaskCardCompleted] == len(tasks):
		return TaskCardCompleted, i.T(MsgTaskLabelDone)
	case count[TaskCardInterrupted] > 0:
		return TaskCardInterrupted, i.T(MsgTaskLabelCutOff)
	}
	return TaskCardStopped, i.T(MsgTaskLabelStopped)
}

// showRows picks the rows for the card's body, at most taskCardRowsShown:
// running and failed tasks first, then the rest, each in joining order.
func showRows(v *TaskCardView) {
	left := taskCardRowsShown
	for _, first := range []bool{true, false} {
		for k := range v.Rows {
			r := &v.Rows[k]
			if left == 0 {
				return
			}
			if !r.Shown && (r.State.Live() || r.State == TaskCardFailed) == first {
				r.Shown = true
				left--
			}
		}
	}
}

// liveStep is what a running task is doing: the current step, or the latest
// progress line when there is no step, the step is only a tool's generic
// label, or the card has been idle. A generic label alone says nothing the
// card's state label does not, so then the line is the time alone.
func liveStep(t *cardTask) string {
	switch {
	case t.recent != "" && (t.step == "" || t.generic || t.still):
		return t.recent
	case t.step != "" && !t.generic:
		return t.step
	}
	return ""
}

// progressRows are the session's background tasks as their card shows them,
// for the progress answer: the card's title and one line per task, in the
// order they started. Tasks of the live card stay listed once they end, so
// the count matches the card; tasks not on a card yet are listed while they
// run. Nothing is listed when no task runs.
func (m *taskCardManager) progressRows(i *I18n, sessionKey string) (title string, rows []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var tasks []*cardTask
	running := false
	for _, t := range m.tasks {
		if t.sessionKey == sessionKey && t.background && !t.hidden && (!t.ended || t.card != nil) {
			tasks = append(tasks, t)
			running = running || !t.ended
		}
	}
	if !running {
		return "", nil
	}
	sort.Slice(tasks, func(a, b int) bool { return tasks[a].seq < tasks[b].seq })
	shown := make([]taskShown, len(tasks))
	rows = make([]string, len(tasks))
	for k, t := range tasks {
		shown[k] = taskShownLocked(i, t)
		rows[k] = markedRow(taskRow(shown[k]))
	}
	_, state := manyTasksState(i, shown)
	return i.Tf(MsgTaskTitleMany, state), rows
}

// liveTaskTime is the time part of a running task's line: how long it has
// run. When the task has shown nothing new for slowModelAfter and its step is
// not a shell command, it says instead that the model is responding slowly
// and how long the task has waited; the minutes keep the line moving when the
// quick model writes no progress line. slow reports that case.
func liveTaskTime(i *I18n, t *cardTask) (text string, slow bool) {
	n := waitedUnits(t.movedAt, time.Now())
	switch {
	case !t.command && n >= slowModelAfter:
		return waitPhrase(i, n), true
	case t.startKnown:
		return taskElapsed(i, taskMinutes(t.start)), false
	case n >= 1:
		return waitPhrase(i, n), false
	}
	return "", false
}

// taskElapsed is a running time in whole minutes: "3 min", "under a minute".
func taskElapsed(i *I18n, minutes int) string {
	if minutes < 1 {
		return i.T(MsgTaskElapsedShort)
	}
	return i.Tf(MsgTaskElapsed, minutes)
}

// joinTaskLine is "<text> · <time>", or whichever of the two is not empty.
func joinTaskLine(text, time string) string {
	if text = strings.TrimRight(strings.TrimSpace(text), "。.；;，, "); text == "" {
		return time
	}
	if time == "" {
		return text
	}
	return text + " · " + time
}

const taskCardFullRunes = 1500

var (
	exitCodeRe = regexp.MustCompile(`exit code (\d+)`)
	pathRe     = regexp.MustCompile(`(?:^|[^\p{Han}\d])/[A-Za-z0-9_.~-]`)
)

// failureLine is the card's one Chinese line for a failed task. The agent's
// own text shows only when it already reads as such a line; raw errors (the
// CLI's "Background command ... failed with exit code 1") go to the details.
func failureLine(i *I18n, summary string) string {
	if readableLine(summary) {
		return summary
	}
	if m := exitCodeRe.FindStringSubmatch(summary); m != nil {
		return i.Tf(MsgTaskFailedExit, m[1])
	}
	return i.T(MsgTaskFailedGeneric)
}

// readableLine reports whether s can sit on the card as written: one short
// Chinese line, with no paths or code in it. A line that is mostly English
// ("Background command "清理" failed with exit code 1") is not.
func readableLine(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\n`{}\\") || utf8.RuneCountInString(s) > 80 || pathRe.MatchString(s) {
		return false
	}
	han, latin := 0, 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case r < 128 && unicode.IsLetter(r):
			latin++
		}
	}
	return han > 0 && latin <= 3*han
}

const taskBriefRunes = 40

var sentenceEnd = regexp.MustCompile(`[。！？!?]|\.(\s|$)`)

// briefEnough reports whether a completed task's summary can sit on the card
// as written: one readable line of at most two sentences.
func briefEnough(s string) bool {
	return readableLine(s) && len(sentenceEnd.FindAllStringIndex(s, -1)) <= 2
}

// firstSentence is the first sentence of s's first line that is not a
// Markdown heading, without list marks, cut to limit runes. A text of
// headings only gives its first heading.
func firstSentence(s string, limit int) string {
	heading := ""
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		isHeading := strings.HasPrefix(line, "#")
		if line = strings.TrimSpace(strings.TrimLeft(line, "#*->` ")); line == "" {
			continue
		}
		if isHeading {
			if heading == "" {
				heading = line
			}
			continue
		}
		if loc := sentenceEnd.FindStringIndex(line); loc != nil {
			line = strings.TrimSpace(line[:loc[1]])
		}
		return clipRunesKeepLines(line, limit)
	}
	return clipRunesKeepLines(heading, limit)
}

const taskResultPrompt = "你在给用户看的后台任务卡片上写这个任务的结果。只写一句中文，不超过 25 个字，概括任务做成了什么。" +
	"只依据给出的结果，不要编造；不要写路径、命令、代码或文件名，不要加引号或前缀，不要复述任务名。" +
	"结果里除了“已完成”没有具体内容时，只回“无”。这句话只写一遍。"

// condenseLocked asks the quick model for one line when a completed task's
// summary is long or raw output (several lines, paths, code). The settled card
// waits for it, at most the quick line's timeout; on failure it shows the
// summary's first sentence. Caller holds m.mu.
func (m *taskCardManager) condenseLocked(e *Engine, c *cardTask) {
	cfg := e.streamPreview.QuickLine
	if !cfg.Enabled || c.card.eventOnly || c.card.retired || c.summary == "" || briefEnough(c.summary) || cliDoneRe.MatchString(c.summary) {
		return
	}
	c.condensing = true
	prompt := "任务：" + clipRunes(c.desc, 200) + "\n结果：\n" + clipRunesKeepLines(c.summary, 3000)
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, quickLineTimeout(cfg))
		defer cancel()
		line, err := fetchQuickText(ctx, cfg, taskResultPrompt, []map[string]string{{"role": "user", "content": prompt}})
		m.mu.Lock()
		defer m.mu.Unlock()
		c.condensing = false
		if err != nil {
			slog.Info("task card: result line skipped", "error", err)
		} else if readableLine(line) {
			c.brief = line
		}
		m.refreshLocked(e, c.card)
	}()
}

// clipRunesKeepLines keeps s as written, cut to at most limit runes.
func clipRunesKeepLines(s string, limit int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

// clipLines keeps the first n non-empty lines and at most limit runes.
func clipLines(s string, n, limit int) string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
		if len(lines) == n {
			break
		}
	}
	out := strings.Join(lines, "\n")
	if r := []rune(out); len(r) > limit {
		out = string(r[:limit]) + "…"
	}
	return out
}

// abandonTasks settles the cards of an agent session that is closing or gone:
// its tasks go with it. Every close path (/stop, /new, /switch, idle reclaim,
// queue reset, a turn's process exit) calls it through closeAgentSession.
func (e *Engine) abandonTasks(agent AgentSession) {
	e.settleTasks(agent, TaskCardInterrupted)
}

// stopTasksOf settles the cards of the agent session behind interactiveKey as
// stopped: /stop ends the agent process, and its background tasks with it,
// because the person asked for it.
func (e *Engine) stopTasksOf(interactiveKey string) {
	e.interactiveMu.Lock()
	state := e.interactiveStates[interactiveKey]
	e.interactiveMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	agent := state.agentSession
	state.mu.Unlock()
	e.settleTasks(agent, TaskCardStopped)
}

func (e *Engine) settleTasks(agent AgentSession, end TaskCardState) {
	if agent == nil {
		return
	}
	m := e.taskCards
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.tasks {
		if c.agent != agent || c.ended {
			continue
		}
		c.ended, c.endedAt, c.state = true, time.Now(), end
		m.scheduleLocked(e, c)
	}
}

const taskSummaryPrompt = "你在给用户看的后台任务卡片上写一行进展。只写一句中文，不超过 25 个字，说明这个任务现在在做什么。" +
	"只依据给出的步骤，不要编造结果、数量或进度百分比，不要加引号或前缀。这句话只写一遍。"

// maybeSummarizeLocked asks the quick model for a progress line when the
// agent's own line is missing or has not changed for cliStale: at most every
// summaryGap, and only after new steps unless the card has been idle. A
// failure leaves the line as it was. Caller holds m.mu.
func (m *taskCardManager) maybeSummarizeLocked(e *Engine, c *cardTask, idle bool) {
	cfg := e.streamPreview.QuickLine
	if !cfg.Enabled || c.ended || c.summarizing || c.card == nil || c.card.handle == nil || c.card.eventOnly || c.card.retired ||
		time.Since(c.cliAt) < m.cliStale ||
		c.steps == 0 || (!idle && c.steps == c.summarizedRows) ||
		time.Since(c.lastSummaryAt) < m.summaryGap {
		return
	}
	c.summarizing = true
	asked := time.Now()
	c.lastSummaryAt = asked
	c.summarizedRows = c.steps
	prompt := "任务：" + clipRunes(c.desc, 200) + "\n最近的步骤：\n- " + strings.Join(c.details, "\n- ")
	if idle {
		prompt += "\n（最近一段时间没有新步骤，任务还在做最后这一步。）"
	}
	if c.recent != "" {
		prompt += "\n上一句进展：" + c.recent + "\n不要重复上一句。"
	}
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, quickLineTimeout(cfg))
		defer cancel()
		line, err := m.fetchProgress(ctx, cfg, taskSummaryPrompt, []map[string]string{{"role": "user", "content": prompt}})
		m.mu.Lock()
		defer m.mu.Unlock()
		c.summarizing = false
		card := c.card
		if c.ended || card.eventOnly || card.retired || e.ctx.Err() != nil {
			return
		}
		if err != nil {
			card.progressFailures++
			if stopTaskCardRefresh(err, card.progressFailures) {
				card.eventOnly = true
				poke(card.wake)
				slog.Warn("task card: periodic refresh stopped", "card", taskCardID(card), "failures", card.progressFailures, "error", err)
			}
			return
		}
		card.progressFailures = 0
		// The agent's own line wins if it arrived while the quick model wrote.
		if !c.ended && !c.cliAt.After(asked) && line != c.recent {
			c.recent = line
			poke(c.card.wake)
		}
	}()
}
