package orca

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func init() { core.RegisterAgent("orca", New) }

const (
	maxConsecutiveReadErrors = 5
	doneStableConfirmPolls   = 2
	homeChatResolveRetries   = 5
)

// Agent adapts an Orca Bot (accessed via the official `orca` CLI) to
// cc-connect's unified core.Agent interface.
type Agent struct {
	botID                        string
	orcaBin                      string
	orcaHome                     string
	senderID                     string
	dataDir                      string
	attachmentsDir               string
	attachmentsPathMap           []pathMapping
	chatSessionMap               map[string]string // group chat ID -> Orca chat UUID
	userSessionMap               map[string]string // private-chat user ID -> Orca chat UUID
	userNameMap                  map[string]string // user ID -> display name
	pollInterval                 time.Duration
	turnTimeout                  time.Duration
	workPollEvery                time.Duration
	itemPollEvery                time.Duration
	idleAfter, deepIdleAfter     time.Duration
	idleItemEvery, deepItemEvery time.Duration
	readLimit                    int
	syncNeedsYou                 bool
	replies                      *replySync
	delivery                     *deliveryQueue
	offlineRetryEvery            time.Duration
	offlineMaxRetry              time.Duration
	usageBin                     string
	usageCmd                     []string
	runnerOverride               cliRunner        // nil in production; set in tests
	usageExecOverride            usageExecFunc    // nil in production; set in tests
	nowFunc                      func() time.Time // nil in production; set in tests

	mu             sync.Mutex
	stopped        bool
	sessions       map[*Session]struct{}
	botInfoCache   *cachedBotInfo
	poller         *botPoller
	pushReply      func(string) error
	replayerCancel context.CancelFunc
	replayerDone   chan struct{}
	replayerWake   chan struct{}
}

// New constructs an Orca Bot agent from cc-connect options.
func New(opts map[string]any) (core.Agent, error) {
	getStr := func(k string) string {
		v, _ := opts[k].(string)
		return strings.TrimSpace(v)
	}
	getInt := func(k string, def int) int {
		v, ok := opts[k]
		if !ok || v == nil {
			return def
		}
		switch n := v.(type) {
		case int:
			return n
		case int64:
			return int(n)
		case float64:
			return int(n)
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
				return parsed
			}
		}
		return def
	}
	getBool := func(k string, def bool) bool {
		v, ok := opts[k]
		if !ok || v == nil {
			return def
		}
		if b, ok := v.(bool); ok {
			return b
		}
		return def
	}

	botID := getStr("bot_id")
	if botID == "" {
		return nil, errors.New("orca: bot_id is required")
	}

	orcaHome := getStr("orca_home")
	if orcaHome == "" {
		orcaHome = defaultOrcaHome
	}
	orcaBin := getStr("orca_bin")
	if orcaBin == "" {
		orcaBin = resolveDefaultOrcaBin(orcaHome)
	}
	senderID := getStr("sender_id")
	if senderID == "" {
		senderID = defaultSenderID
	}
	explicitDataDir := getStr("cc_data_dir")
	dataDir := explicitDataDir
	if dataDir == "" {
		dataDir = ".cc-connect"
	}
	customAttachmentsDir := getStr("attachments_dir")
	attachmentsDir := resolveAttachmentsRoot(dataDir, customAttachmentsDir)
	attachmentsPathMap, err := parseAttachmentsPathMap(opts["attachments_path_map"])
	if err != nil {
		return nil, err
	}

	positive := func(key string, fallback int) int {
		if n := getInt(key, fallback); n > 0 {
			return n
		}
		return fallback
	}
	millis := func(key string, fallback int) time.Duration {
		return time.Duration(positive(key, fallback)) * time.Millisecond
	}
	workMs := positive("work_poll_ms", defaultWorkPollMs)
	itemMs := positive("item_poll_ms", defaultItemPollMs)
	idleAfter := millis("idle_after_ms", 120000)
	idleItem := min(millis("idle_item_poll_ms", 15000), time.Minute)
	readLimit := getInt("read_limit", defaultReadLimit)
	if readLimit <= 0 || readLimit > maxReadLimit {
		readLimit = defaultReadLimit
	}

	if check := inspectAttachmentVisibility(orcaBin, attachmentsDir, customAttachmentsDir != "", attachmentsPathMap); check.Message != "" {
		attrs := []any{
			"bot", botID,
			"orca_bin", orcaBin,
			"attachments_dir", attachmentsDir,
		}
		if check.Reason != "" {
			attrs = append(attrs, "reason", check.Reason)
		}
		if len(attachmentsPathMap) > 0 {
			attrs = append(attrs, "attachments_path_map", formatPathMappings(attachmentsPathMap))
		}
		if check.Level >= slog.LevelWarn {
			slog.Warn(check.Message, attrs...)
		} else {
			slog.Info(check.Message, attrs...)
		}
	}

	usageBin := getStr("usage_bin")
	if usageBin == "" {
		usageBin = getStr("agy_bin")
	}
	usageCmd := parseUsageCmdOption(opts["usage_cmd"])

	a := &Agent{
		botID:              botID,
		orcaBin:            orcaBin,
		orcaHome:           orcaHome,
		senderID:           senderID,
		dataDir:            dataDir,
		attachmentsDir:     attachmentsDir,
		attachmentsPathMap: attachmentsPathMap,
		chatSessionMap:     parseStringMap(opts["chat_session_map"]),
		userNameMap:        parseStringMap(opts["user_name_map"]),
		usageBin:           usageBin,
		usageCmd:           usageCmd,
		pollInterval:       millis("poll_interval_ms", defaultPollIntervalMs),
		turnTimeout:        time.Duration(positive("turn_timeout_sec", defaultTurnTimeoutSec)) * time.Second,
		workPollEvery:      millis("work_poll_interval_ms", workMs),
		itemPollEvery:      min(millis("item_poll_interval_ms", itemMs), time.Minute),
		idleAfter:          idleAfter,
		deepIdleAfter:      max(idleAfter, millis("deep_idle_after_ms", 600000)),
		idleItemEvery:      idleItem,
		deepItemEvery:      max(idleItem, min(millis("deep_idle_item_poll_ms", 60000), time.Minute)),
		readLimit:          readLimit,
		syncNeedsYou:       getBool("sync_needs_you", true),
		offlineRetryEvery:  millis("offline_retry_ms", defaultOfflineRetryMs),
		offlineMaxRetry:    millis("offline_max_retry_ms", defaultOfflineMaxMs),
		sessions:           make(map[*Session]struct{}),
	}
	if a.offlineMaxRetry < a.offlineRetryEvery {
		a.offlineMaxRetry = a.offlineRetryEvery
	}
	a.userSessionMap = exclusiveSessions(parseStringMap(opts["user_session_map"]), a.chatSessionMap)
	if getBool("sync_async_replies", false) {
		a.replies = newReplySync(dataDir, getStr("cc_project"), botID)
	}
	_, offlineReplayExplicit := opts["offline_replay"]
	if getBool("offline_replay", true) && (explicitDataDir != "" || offlineReplayExplicit) {
		a.delivery = newDeliveryQueue(dataDir, getStr("cc_project"), botID, positive("offline_max_queue", defaultOfflineMaxQueue), nil)
	}
	return a, nil
}

func parseStringMap(raw any) map[string]string {
	out := make(map[string]string)
	switch m := raw.(type) {
	case map[string]string:
		for k, v := range m {
			kk, vv := strings.TrimSpace(k), strings.TrimSpace(v)
			if kk != "" && vv != "" {
				out[kk] = vv
			}
		}
	case map[string]any:
		for k, v := range m {
			s, _ := v.(string)
			kk, vv := strings.TrimSpace(k), strings.TrimSpace(s)
			if kk != "" && vv != "" {
				out[kk] = vv
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolveInitialSessionID implements core.InitialSessionIDResolver, binding
// configured IM chat IDs to their dedicated isolated Orca chat UUIDs.
func (a *Agent) ResolveInitialSessionID(sessionKey string) string {
	if len(a.chatSessionMap) == 0 {
		return ""
	}
	channelID := core.ExtractChannelID(sessionKey)
	if channelID == "" {
		return ""
	}
	if target, ok := a.chatSessionMap[channelID]; ok {
		return strings.TrimSpace(target)
	}
	return ""
}

func (a *Agent) isMappedSessionID(chatID string) bool {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return false
	}
	for _, target := range a.chatSessionMap {
		if strings.TrimSpace(target) == chatID {
			return true
		}
	}
	return a.isUserSessionID(chatID)
}

func (a *Agent) client() *orcaClient {
	if a.runnerOverride != nil {
		return &orcaClient{runner: a.runnerOverride}
	}
	return &orcaClient{
		runner: &execRunner{
			bin:        a.orcaBin,
			home:       a.orcaHome,
			cliTimeout: defaultCLITimeout,
		},
	}
}

func (a *Agent) Name() string           { return "orca" }
func (a *Agent) CLIBinaryName() string  { return a.orcaBin }
func (a *Agent) CLIDisplayName() string { return "Orca Bot" }

func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	chats, err := a.client().listChats(ctx, a.botID)
	if err != nil {
		return nil, err
	}
	out := make([]core.AgentSessionInfo, 0, len(chats))
	for _, ch := range chats {
		if ch.Closed || strings.TrimSpace(ch.ID) == "" {
			continue
		}
		summary := strings.TrimSpace(ch.Title)
		if summary == "" {
			summary = strings.TrimSpace(ch.LastAsked)
		}
		if summary == "" && ch.Home {
			summary = "Home"
		}
		var modified time.Time
		if ch.LastActivityAt > 0 {
			modified = time.UnixMilli(ch.LastActivityAt)
		}
		out = append(out, core.AgentSessionInfo{
			ID:         ch.ID,
			Summary:    oneLineClip(summary, 60),
			ModifiedAt: modified,
		})
	}
	return out, nil
}

func (a *Agent) Start(_ context.Context) error {
	a.ensureDeliveryReplayer()
	return nil
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	id := strings.TrimSpace(sessionID)
	private, err := a.authorizeStart(ctx, id)
	if err != nil {
		return nil, err
	}
	a.ensureDeliveryReplayer()
	s := newSession(ctx, a, id)
	if private {
		// Not a Home session: no poller, so no decision cards or worker progress.
		s.private = true
		a.register(s)
		go s.deliverBackground()
		return s, nil
	}
	homeID, err := s.client.findHomeChat(ctx, a.botID)
	if err != nil {
		slog.Warn("orca: initial home chat lookup failed", "bot", a.botID, "error", err)
	}
	s.isHomeChat = id == "" || (!a.isMappedSessionID(id) && (homeID == "" || homeID == id))
	if id == "" && homeID != "" {
		s.chatID.Store(homeID)
	}

	a.register(s)
	go s.deliverBackground()
	if s.poller == nil {
		return s, nil
	}
	select {
	case <-s.poller.ready:
		return s, nil
	case <-s.ctx.Done():
		_ = s.Close()
		return nil, s.ctx.Err()
	}
}

func (a *Agent) Stop() error {
	a.mu.Lock()
	a.stopped = true
	var watcher *botPoller
	if a.pushReply != nil {
		watcher = a.poller
		a.pushReply = nil
		watcher.cancel()
	}
	replayerCancel := a.replayerCancel
	replayerDone := a.replayerDone
	a.replayerCancel = nil
	a.replayerDone = nil
	a.replayerWake = nil
	list := make([]*Session, 0, len(a.sessions))
	for s := range a.sessions {
		list = append(list, s)
	}
	a.mu.Unlock()
	if replayerCancel != nil {
		replayerCancel()
	}
	for _, s := range list {
		_ = s.Close()
	}
	if watcher != nil {
		<-watcher.done
	}
	if replayerDone != nil {
		<-replayerDone
	}
	return nil
}

var (
	_ core.Agent                    = (*Agent)(nil)
	_ core.AgentStarter             = (*Agent)(nil)
	_ core.AgentDoctorInfo          = (*Agent)(nil)
	_ core.AgentSession             = (*Session)(nil)
	_ core.InitialSessionIDResolver = (*Agent)(nil)
	_ core.MemberSessionIsolator    = (*Agent)(nil)
	_ core.SenderNamer              = (*Agent)(nil)
	_ core.AgentSessionSteerer      = (*Session)(nil)
	_ core.AgentSessionCanceller    = (*Session)(nil)
	_ core.PermissionApprovalAll    = (*Session)(nil)
	_ core.BackgroundWorkReporter   = (*Session)(nil)
	_ core.RunningTasksReporter     = (*Session)(nil)
)

// steerTracker coordinates in-flight mid-turn `orca agent send --now` steers
// with pollTurn so Turn 1 completing while a steered message is still queued
// or running as Turn 2 can never prematurely finish pollTurn and drop Turn 2.
type steerTracker struct {
	mu              sync.Mutex
	prompts         []string
	inFlight        int
	fallbackPending int
	fallbackSawUser bool
	settledSeq      uint64
	notify          chan struct{}
	superseded      chan struct{} // closed once a newer Send owns the event stream
	supersedeOnce   sync.Once
}

func newSteerTracker() *steerTracker {
	return &steerTracker{
		notify:     make(chan struct{}, 1),
		superseded: make(chan struct{}),
	}
}

func (t *steerTracker) supersede() { t.supersedeOnce.Do(func() { close(t.superseded) }) }

func (t *steerTracker) signal() {
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

func (t *steerTracker) beginSteer(prompt string) {
	t.mu.Lock()
	t.inFlight++
	t.prompts = append(t.prompts, prompt)
	t.mu.Unlock()
}

func (t *steerTracker) takePrompt(prompt string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, p := range t.prompts {
		if p == prompt {
			t.prompts = append(t.prompts[:i], t.prompts[i+1:]...)
			return true
		}
	}
	return false
}

func (t *steerTracker) cancelSteer(prompt string) {
	t.takePrompt(prompt)
	t.mu.Lock()
	if t.inFlight > 0 {
		t.inFlight--
	}
	t.mu.Unlock()
	t.signal()
}

func (t *steerTracker) promoteToFallback() {
	t.mu.Lock()
	if t.inFlight > 0 {
		t.inFlight--
	}
	t.fallbackPending++
	t.fallbackSawUser = false
	t.mu.Unlock()
	t.signal()
}

func (t *steerTracker) finishSteer() {
	t.mu.Lock()
	if t.inFlight > 0 {
		t.inFlight--
	}
	t.settledSeq++
	t.mu.Unlock()
	t.signal()
}

func (t *steerTracker) observeFallbackEntry(role string) {
	t.mu.Lock()
	if t.fallbackPending > 0 {
		switch role {
		case "user":
			t.fallbackSawUser = true
		case "assistant":
			if t.fallbackSawUser {
				t.fallbackPending--
				t.fallbackSawUser = false
				t.settledSeq++
			}
		}
	}
	t.mu.Unlock()
}

func (t *steerTracker) snapshot() (pending bool, settled uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inFlight > 0 || t.fallbackPending > 0, t.settledSeq
}

// Session manages one Orca Bot chat session bridged into cc-connect.
type Session struct {
	agent  *Agent
	client *orcaClient
	poller *botPoller

	ctx    context.Context
	cancel context.CancelFunc

	isHomeChat bool
	private    bool         // a member's own session, re-verified before every send
	chatID     atomic.Value // string
	events     chan core.Event
	queueMu    sync.Mutex
	queued     []core.Event
	pending    chan struct{}

	closeMu   sync.Mutex
	closed    atomic.Bool
	closeOnce sync.Once
	wg        sync.WaitGroup

	turnMu     sync.Mutex
	turnActive bool
	turnCtx    context.Context
	activeTurn *steerTracker
	turnCancel context.CancelFunc
	turnDone   chan struct{} // closed when the latest turn poller has exited
	turnSeq    atomic.Uint64
	toolSeq    atomic.Uint64
	hasSent    atomic.Bool

	workers *workerTracker
	items   *itemTracker
}

func newSession(parent context.Context, a *Agent, initialChatID string) *Session {
	ctx, cancel := context.WithCancel(parent)
	s := &Session{
		agent:   a,
		client:  a.client(),
		ctx:     ctx,
		cancel:  cancel,
		events:  make(chan core.Event, 256),
		pending: make(chan struct{}, 1),
		workers: newWorkerTracker(),
		items:   newItemTracker(a.decisionInstance(), a.botID),
	}
	if initialChatID != "" {
		s.chatID.Store(initialChatID)
	}
	return s
}

// A session waiting on a user decision must not stall other subscribers.
// Only the poller enqueues. Its CLI schedule never waits on an event reader.
func (s *Session) enqueue(ev core.Event) {
	s.queueMu.Lock()
	s.queued = append(s.queued, ev)
	s.queueMu.Unlock()
	select {
	case s.pending <- struct{}{}:
	default:
	}
}

// The delivery goroutine owns closing events, after all foreground producers
// exit. Parent cancellation also unregisters a session without an explicit Close.
func (s *Session) deliverBackground() {
	defer close(s.events)
	defer s.wg.Wait()
	defer s.Close()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.pending:
			s.queueMu.Lock()
			batch := s.queued
			s.queued = nil
			s.queueMu.Unlock()
			for _, ev := range batch {
				s.emit(ev)
			}
		}
	}
}

func (s *Session) CurrentSessionID() string {
	if v := s.chatID.Load(); v != nil {
		return v.(string)
	}
	return ""
}

func (s *Session) Events() <-chan core.Event           { return s.events }
func (s *Session) Alive() bool                         { return !s.closed.Load() && s.ctx.Err() == nil }
func (s *Session) SupportsPermissionApprovalAll() bool { return false }
func (s *Session) RunningTasks() int                   { return s.workers.RunningCount() }
func (s *Session) HasBackgroundWork() bool             { return s.Alive() && s.workers.RunningCount() > 0 }

func (s *Session) emit(ev core.Event) {
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

// emitTurn delivers an event of one foreground turn. Events carry no turn ID,
// so anything a replaced turn still emits would be taken for the new answer.
func (s *Session) emitTurn(turn *steerTracker, ev core.Event) {
	select {
	case <-turn.superseded:
		return
	default:
	}
	select {
	case s.events <- ev:
	case <-turn.superseded:
	case <-s.ctx.Done():
	}
}

// Called under turnMu.
func (s *Session) retireTurnLocked() {
	if s.activeTurn != nil {
		s.activeTurn.supersede()
	}
	if s.turnCancel != nil {
		s.turnCancel()
	}
}

// retireTurn silences a turn poller that is still winding down and waits for
// it, so that nothing of it can follow the next prompt.
func (s *Session) retireTurn() {
	s.turnMu.Lock()
	s.retireTurnLocked()
	done := s.turnDone
	s.turnMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-s.ctx.Done():
	}
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.closeMu.Lock()
		s.closed.Store(true)
		s.closeMu.Unlock()

		s.turnMu.Lock()
		if s.turnCancel != nil {
			s.turnCancel()
			s.turnCancel = nil
		}
		s.turnCtx = nil
		s.activeTurn = nil
		s.turnActive = false
		s.turnMu.Unlock()

		s.cancel()
		s.agent.forgetSession(s)
	})
	return nil
}

// CancelTurn stops polling the active foreground turn cleanly while keeping
// the session alive for subsequent messages. Note: Orca CLI does not expose a
// remote turn-interrupt command for a bot chat, so cancellation is local to
// the bridge turn poller.
func (s *Session) CancelTurn() error {
	s.turnMu.Lock()
	cancel := s.turnCancel
	s.turnMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *Session) buildSendRequest(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment, defaultChatID string) (sendMessageReq, string) {
	prompt, saved := prepareAttachments(s.agent.attachmentsDir, messageID, prompt, images, files, s.agent.attachmentsPathMap)
	body := strings.TrimSpace(prompt)
	if body == "" && !saved.Empty() {
		body = "请查看附件。"
	}

	req := sendMessageReq{
		BotID:   s.agent.botID,
		From:    s.agent.senderID,
		Type:    "question",
		Subject: buildSubject(body, messageID),
		Body:    body,
	}

	// Only Home Chat sessions handle Needs-You item routing; non-home isolated
	// chats always stay pinned to their bound chat ID and never route to items
	// or Home Chat.
	targetChatID := defaultChatID
	if s.isHomeChat {
		if route, ok := s.items.matchDecisionPrompt(body); ok && route.Number > 0 {
			req.ItemNumber = route.Number
			req.Type = "handoff"
			req.Subject = fmt.Sprintf("飞书卡片决策 #%d", route.Number)
			req.Files = saved.AllPaths()
			if route.ChatID != "" {
				targetChatID = route.ChatID
			}
			return req, targetChatID
		}
	}
	if !saved.Empty() {
		req.Body = saved.appendRefsToBody(req.Body)
	}
	return req, targetChatID
}

// Send delivers a user message (plus optional images/files) to the Orca bot
// and starts polling the bot's chat transcript until the turn settles.
func (s *Session) Send(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !s.Alive() {
		return errors.New("orca: session closed")
	}
	if err := s.verifyPrivate(); err != nil {
		return err
	}

	req, targetChatID := s.buildSendRequest(prompt, messageID, images, files, s.CurrentSessionID())
	if req.ItemNumber > 0 {
		req.Body = s.withDecisionSync(req.Body, req.ItemNumber)
	}
	if targetChatID == "" && !s.isHomeChat {
		return errors.New("orca: non-home session has no bound chat ID")
	}

	sessionKey := deliverySessionKey(targetChatID, s.isHomeChat)
	dedupKey := deliveryDedupKey(messageID)
	if q := s.agent.delivery; q != nil {
		if dedupKey != "" && q.isDuplicate(sessionKey, dedupKey) {
			slog.Info("orca: duplicate message skipped",
				"bot", s.agent.botID, "session", sessionKey, "message_id", messageID)
			s.emit(core.Event{
				Type:      core.EventResult,
				SessionID: targetChatID,
				Done:      true,
			})
			return nil
		}
		if q.hasPending(sessionKey) {
			s.agent.flushDeliverySession(s.ctx, sessionKey)
			if q.hasPending(sessionKey) {
				queuedReq := req
				if queuedReq.ItemNumber == 0 {
					queuedReq.ChatID = targetChatID
				}
				_, dup, qErr := q.enqueue(sessionKey, dedupKey, queuedReq, s.isHomeChat, s.private, messageID, "queued behind pending offline backlog")
				if qErr != nil {
					return qErr
				}
				s.agent.ensureDeliveryReplayer()
				notice := offlineQueuedNotice
				if dup {
					notice = ""
				}
				s.emit(core.Event{
					Type:      core.EventResult,
					Content:   notice,
					SessionID: targetChatID,
					Done:      true,
				})
				return nil
			}
		}
	}

	s.retireTurn()

	// Reserve before reading the baseline or invoking the CLI. Even a
	// complete turn between two watcher reads must invalidate the older read.
	var replies *replySync
	if r := s.agent.replies; r != nil && r.begin(targetChatID, s.isHomeChat && targetChatID == s.CurrentSessionID()) {
		replies = r
		defer func() {
			if replies != nil {
				replies.end()
			}
		}()
	}

	// Capture baseline BEFORE sending so previous turns are never replayed.
	window := &turnWindow{prompt: req.Body, isolated: !s.isHomeChat && replies == nil}
	if targetChatID == "" {
		if homeID, err := s.client.findHomeChat(s.ctx, s.agent.botID); err == nil && homeID != "" {
			targetChatID = homeID
			s.chatID.Store(homeID)
		}
	}
	if targetChatID != "" {
		if snap, err := s.client.readSession(s.ctx, targetChatID, s.agent.readLimit); err == nil && snap != nil {
			window.prev = snap.Entries
			window.baselined = true
			if replies != nil {
				s.agent.syncBeforeSend(targetChatID, snap)
			}
		} else if err != nil {
			slog.Warn("orca: baseline read failed before send", "chat", targetChatID, "error", err)
		}
	}

	// Use the direct chat API for ordinary prompts. Only a definite
	// unsupported-command response is safe to retry via orchestration.
	if req.ItemNumber == 0 {
		req.ChatID = targetChatID
	}
	if err := s.sendRequest(req); err != nil {
		if q := s.agent.delivery; q != nil && isTransientOfflineError(err) {
			sk := deliverySessionKey(targetChatID, s.isHomeChat)
			_, dup, qErr := q.enqueue(sk, dedupKey, req, s.isHomeChat, s.private, messageID, err.Error())
			if qErr != nil {
				return fmt.Errorf("orca: send failed (%w) and offline queue persist failed: %v", err, qErr)
			}
			s.agent.ensureDeliveryReplayer()
			notice := offlineQueuedNotice
			if dup {
				notice = ""
			}
			slog.Warn("orca: send failed due to offline/transient error; message queued for replay",
				"bot", s.agent.botID, "session", sk, "message_id", messageID, "error", err)
			s.emit(core.Event{
				Type:      core.EventResult,
				Content:   notice,
				SessionID: targetChatID,
				Done:      true,
			})
			return nil
		}
		return err
	}
	s.hasSent.Store(true)
	s.poller.notify()

	// If no Home Chat existed before the first message, look it up now.
	if targetChatID == "" {
		targetChatID = s.resolveHomeChatAfterSend()
		if targetChatID != "" {
			s.chatID.Store(targetChatID)
		}
	}
	if q := s.agent.delivery; q != nil && dedupKey != "" {
		keys := []string{sessionKey}
		if resolvedKey := deliverySessionKey(targetChatID, s.isHomeChat); resolvedKey != "" && resolvedKey != sessionKey {
			keys = append(keys, resolvedKey)
		}
		q.markDelivered(keys, dedupKey)
	}

	s.closeMu.Lock()
	if s.closed.Load() {
		s.closeMu.Unlock()
		return errors.New("orca: session closed")
	}

	// A concurrent Send may have started another turn poller meanwhile.
	s.turnMu.Lock()
	s.retireTurnLocked()
	turnCtx, turnCancel := context.WithTimeout(s.ctx, s.agent.turnTimeout)
	turn := newSteerTracker()
	s.turnCtx = turnCtx
	s.activeTurn = turn
	s.turnCancel = turnCancel
	s.turnActive = true
	turnDone := make(chan struct{})
	s.turnDone = turnDone
	turnID := s.turnSeq.Add(1)
	s.turnMu.Unlock()

	s.wg.Add(1)
	s.closeMu.Unlock()

	reservation := replies
	replies = nil // the turn goroutine now owns the reservation
	go func() {
		defer s.wg.Done()
		defer close(turnDone)
		defer turnCancel()
		if reservation != nil {
			defer reservation.end()
		}
		defer func() {
			s.turnMu.Lock()
			if s.turnSeq.Load() == turnID {
				s.turnActive = false
				s.turnCtx = nil
				s.activeTurn = nil
				s.turnCancel = nil
			}
			s.turnMu.Unlock()
		}()
		s.pollTurn(turnCtx, turnID, targetChatID, window, turn, reservation)
	}()

	return nil
}

func (s *Session) sendRequest(req sendMessageReq) error {
	return sendRequestWithClient(s.ctx, s.client, req)
}

// Steer injects a mid-turn user message into the currently running Orca turn
// via `orca agent send --now --json` and tracks its returned requestId via
// `orca agent wait <request-id> --json`. Returns (false, nil) when idle, when
// the message cannot use `agent send` (item reply, missing chat ID, oversized),
// or on CLI error so cc-connect's engine safely queues the message instead.
func (s *Session) Steer(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (bool, error) {
	if !s.Alive() {
		return false, nil
	}

	// Fast idle check before writing attachments to disk.
	s.turnMu.Lock()
	active := s.turnActive && s.activeTurn != nil
	s.turnMu.Unlock()
	if !active {
		return false, nil
	}
	// Leave a refused message to the queue, whose Send reports the reason.
	if s.verifyPrivate() != nil {
		return false, nil
	}

	req, targetChatID := s.buildSendRequest(prompt, messageID, images, files, s.CurrentSessionID())
	if targetChatID == "" || req.ItemNumber > 0 || len(req.Body) > maxAgentSendArgBytes {
		return false, nil
	}

	// Atomically check turnActive and reserve an in-flight steer slot under
	// s.turnMu so pollTurn cannot exit while `orca agent send --now` is running.
	s.turnMu.Lock()
	if !s.turnActive || s.activeTurn == nil || s.turnCtx == nil {
		s.turnMu.Unlock()
		return false, nil
	}
	turn := s.activeTurn
	turnCtx := s.turnCtx
	turn.beginSteer(req.Body)
	s.turnMu.Unlock()

	res, err := s.client.steerAgentMessage(turnCtx, targetChatID, req.Body)
	if err != nil {
		turn.cancelSteer(req.Body)
		slog.Warn("orca: mid-turn steer via agent send --now failed; falling back to queue",
			"bot", s.agent.botID, "chat", targetChatID, "error", err)
		return false, nil
	}

	s.poller.notify()
	reqID := res.requestID()
	if reqID == "" {
		turn.promoteToFallback()
		return true, nil
	}

	s.closeMu.Lock()
	if s.closed.Load() {
		s.closeMu.Unlock()
		turn.finishSteer()
		return true, nil
	}
	s.wg.Add(1)
	s.closeMu.Unlock()

	go s.watchSteeredRequest(turnCtx, targetChatID, reqID, turn)
	return true, nil
}

// watchSteeredRequest loops `orca agent wait <request-id>` until Orca confirms
// the turn that took the steered message has ended (status == "done") or hit a
// terminal non-done state ("unproven", "fenced", "refused"), or until turnCtx
// is cancelled (/stop or session close).
func (s *Session) watchSteeredRequest(turnCtx context.Context, chatID, requestID string, turn *steerTracker) {
	defer s.wg.Done()
	defer turn.finishSteer()

	consecutiveErrs := 0
	for {
		if turnCtx.Err() != nil {
			return
		}
		res, err := s.client.waitAgentRequest(turnCtx, requestID, defaultWaitSliceSec)
		if err != nil {
			if turnCtx.Err() != nil {
				return
			}
			consecutiveErrs++
			slog.Warn("orca: agent wait failed",
				"chat", chatID, "request_id", requestID, "attempt", consecutiveErrs, "error", err)
			if consecutiveErrs >= maxConsecutiveReadErrors {
				return
			}
			select {
			case <-time.After(s.agent.pollInterval):
			case <-turnCtx.Done():
				return
			}
			continue
		}
		consecutiveErrs = 0

		status := strings.ToLower(strings.TrimSpace(res.Status))
		switch status {
		case "timed_out":
			// Still queued, submitted, or turn_running: keep waiting.
			continue
		case "done":
			return
		default:
			slog.Warn("orca: steered agent wait ended without done status",
				"chat", chatID, "request_id", requestID, "status", res.Status, "reason", res.Reason, "message", res.Message)
			return
		}
	}
}

func (s *Session) resolveHomeChatAfterSend() string {
	for i := 0; i < homeChatResolveRetries; i++ {
		if homeID, err := s.client.findHomeChat(s.ctx, s.agent.botID); err == nil && homeID != "" {
			return homeID
		}
		if i+1 < homeChatResolveRetries {
			select {
			case <-time.After(s.agent.pollInterval):
			case <-s.ctx.Done():
				return ""
			}
		}
	}
	return ""
}

// pollTurn watches the Orca chat transcript after Send(), emitting:
//   - EventText for each new assistant message (or in-place growth delta)
//   - EventToolUse with Chinese StepList metadata for each new tool entry
//   - EventResult{Done: true} once state settles at "done"
//   - EventError on timeout or sustained CLI failure
func (s *Session) pollTurn(turnCtx context.Context, turnID uint64, chatID string, window *turnWindow, turn *steerTracker, replies *replySync) {
	if chatID == "" {
		chatID = s.resolveHomeChatAfterSend()
		if chatID == "" {
			if s.ctx.Err() == nil {
				s.emitTurn(turn, core.Event{
					Type:  core.EventError,
					Error: errors.New("orca: could not locate bot Home Chat after sending message"),
				})
			}
			return
		}
		s.chatID.Store(chatID)
	}

	var (
		sawWorking      bool
		doneStablePolls int
		consecutiveErrs int
	)

	ticker := time.NewTicker(s.agent.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-turnCtx.Done():
			if s.ctx.Err() != nil {
				return
			}
			if errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
				s.emitTurn(turn, core.Event{
					Type:  core.EventError,
					Error: fmt.Errorf("orca: turn timed out after %v", s.agent.turnTimeout),
				})
				return
			}
			// Cancelled via CancelTurn (/stop): end cleanly without error.
			s.emitTurn(turn, core.Event{
				Type:      core.EventResult,
				Content:   visualReplyText(window.answer.Text),
				SessionID: chatID,
				Done:      true,
			})
			return
		case <-ticker.C:
		case <-turn.notify:
		}

		_, settledBeforeRead := turn.snapshot()
		snap, delta, added, err := window.read(turnCtx, s, chatID)
		if err != nil {
			if turnCtx.Err() != nil {
				continue
			}
			consecutiveErrs++
			slog.Warn("orca: agent read failed", "chat", chatID, "attempt", consecutiveErrs, "error", err)
			if consecutiveErrs >= maxConsecutiveReadErrors {
				s.emitTurn(turn, core.Event{
					Type:  core.EventError,
					Error: fmt.Errorf("orca: agent read failed %d consecutive times: %w", consecutiveErrs, err),
				})
				return
			}
			continue
		}
		consecutiveErrs = 0

		hadNew := window.apply(s, chatID, turn, delta, added)
		if hadNew {
			doneStablePolls = 0
		}
		sawAssistantMsg := window.answer.Kind != ""
		if pending, settled := turn.snapshot(); pending || settled != settledBeforeRead {
			doneStablePolls = 0
			continue
		}
		state := strings.ToLower(strings.TrimSpace(snap.State))
		if isWorkingState(state) {
			sawWorking = sawWorking || window.open
			doneStablePolls = 0
			continue
		}

		if isDoneState(state) && (sawAssistantMsg || sawWorking) {
			if !hadNew {
				doneStablePolls++
			}
			// Require either two consecutive stable "done" polls with no new
			// entries, or one stable poll if we already saw working -> done
			// with an assistant reply.
			needed := doneStableConfirmPolls
			if sawWorking && sawAssistantMsg {
				needed = 1
			}
			if doneStablePolls >= needed {
				s.turnMu.Lock()
				if s.turnSeq.Load() != turnID {
					s.turnMu.Unlock()
					return
				}
				if pending, settled := turn.snapshot(); pending || settled != settledBeforeRead {
					s.turnMu.Unlock()
					doneStablePolls = 0
					continue
				}
				s.turnActive = false
				s.turnMu.Unlock()
				if replies != nil {
					window.acknowledge()
					replies.foreground(chatID, snap, window.acknowledged)
				}
				s.emitTurn(turn, core.Event{
					Type:      core.EventResult,
					Content:   visualReplyText(window.answer.Text),
					SessionID: chatID,
					Done:      true,
				})
				// Coalesce the final worker and decision refresh with other turns.
				s.poller.notify()
				return
			}
		} else if window.started && state == "" {
			// Unknown state with activity: keep waiting until done or timeout.
			doneStablePolls = 0
		}
	}
}

// Only the bot in its own session can move a needs_you item to in-progress.
// Look up the current version at reply time, since the card may be stale.
func (s *Session) withDecisionSync(body string, number int) string {
	item, err := s.client.showItem(s.ctx, number)
	if err != nil {
		slog.Warn("orca: decision item lookup failed, requesting in-session check", "item", number, "error", err)
	} else if item.Status != "needs_you" {
		return body
	}

	return decisionSyncInstruction(body, number, item)
}

func decisionSyncInstruction(body string, number int, item *orcaItem) string {
	version := "<Version>"
	instruction := "请先在当前会话执行"
	if item != nil && item.Version > 0 {
		version = strconv.Itoa(item.Version)
	} else {
		instruction = fmt.Sprintf("请先在当前会话执行 orca bot item show %d 核对 Version，若仍为 needs_you，再执行", number)
	}
	return body + fmt.Sprintf("\n\n[Orca 待办同步] %s orca bot item set %d --expected-version %s --status in-progress --comment '飞书决策卡已确认：<简短摘要>' 以消除 Orca 界面的 Needs you 待办，再继续推进或切换 waiting/done。", instruction, number, version)
}

// RespondPermission handles answers for Orca `needs_you` items when cc-connect
// falls back to the blocking AskUserQuestion prompt (i.e. [decision] disabled
// or single-option questions). When [decision] is enabled, cc-connect calls
// RespondPermission with Behavior="deny" immediately after posting a
// non-blocking decision card, which we safely ignore because the user's pick
// will arrive through Send().
func (s *Session) RespondPermission(requestID string, result core.PermissionResult) error {
	route, ok := s.items.consumePending(requestID)
	if !ok {
		return nil
	}
	if !strings.EqualFold(result.Behavior, "allow") {
		return nil
	}

	choice := formatPermissionAnswers(result)
	if choice == "" {
		return nil
	}
	body := fmt.Sprintf("[飞书决策卡回传]\nItem: #%d\n用户选择/回复：%s%s\n请按此决定继续推进，并更新 Item #%d 的状态与评论。", route.Number, choice, result.Actor.Line(), route.Number)
	defer s.poller.notify()
	return s.client.sendMessage(s.ctx, sendMessageReq{
		BotID:      s.agent.botID,
		From:       s.agent.senderID,
		Type:       "handoff",
		Subject:    fmt.Sprintf("飞书卡片决策 #%d", route.Number),
		Body:       s.withDecisionSync(body, route.Number),
		ItemNumber: route.Number,
	})
}

func formatPermissionAnswers(result core.PermissionResult) string {
	answers, _ := result.UpdatedInput["answers"].(map[string]any)
	if len(answers) == 0 {
		return strings.TrimSpace(result.Message)
	}
	if len(answers) == 1 {
		for _, v := range answers {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	keys := make([]string, 0, len(answers))
	for k := range answers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if s, ok := answers[k].(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, fmt.Sprintf("%s：%s", k, strings.TrimSpace(s)))
		}
	}
	return strings.Join(parts, "\n")
}

func isWorkingState(state string) bool {
	switch state {
	case "working", "running", "in_progress", "thinking", "streaming":
		return true
	}
	return false
}

func isDoneState(state string) bool {
	switch state {
	case "done", "idle", "completed":
		return true
	}
	return false
}

func buildSubject(prompt, messageID string) string {
	firstLine := strings.TrimSpace(strings.SplitN(prompt, "\n", 2)[0])
	if firstLine != "" {
		return oneLineClip(firstLine, 40)
	}
	if id := strings.TrimSpace(messageID); id != "" {
		if len(id) > 6 {
			id = id[len(id)-6:]
		}
		return "飞书消息 " + id
	}
	return "飞书消息"
}
