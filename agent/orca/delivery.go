package orca

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	deliveryStateVersion   = 1
	homeDeliverySessionKey = "__home__"
	defaultOfflineRetryMs  = 3000
	defaultOfflineMaxMs    = 30000
	defaultOfflineMaxQueue = 500
	maxDeliveredHistory    = 2048
	offlineQueuedNotice    = "Orca 当前离线，消息已本地保存，恢复连接后将按序自动补投。"
)

// queuedDelivery represents one user message persisted to disk while Orca was
// offline or unreachable, waiting for ordered replay.
type queuedDelivery struct {
	Seq        uint64         `json:"seq"`
	DedupKey   string         `json:"dedup_key,omitempty"`
	SessionKey string         `json:"session_key"`
	IsHomeChat bool           `json:"is_home_chat"`
	Private    bool           `json:"private,omitempty"`
	MessageID  string         `json:"message_id,omitempty"`
	Req        sendMessageReq `json:"req"`
	CreatedAt  int64          `json:"created_at"`
	Attempts   int            `json:"attempts"`
	LastError  string         `json:"last_error,omitempty"`
}

// deliveredRecord records a confirmed (session, dedup_key) pair so process
// restarts and webhook retries never duplicate already-confirmed deliveries.
type deliveredRecord struct {
	SessionKey  string `json:"session_key"`
	DedupKey    string `json:"dedup_key"`
	DeliveredAt int64  `json:"delivered_at"`
}

type deliveryState struct {
	Version   int               `json:"version"`
	NextSeq   uint64            `json:"next_seq"`
	Pending   []queuedDelivery  `json:"pending"`
	Delivered []deliveredRecord `json:"delivered"`
}

// deliveryQueue persists unsent Orca messages atomically on disk, enforces
// strict per-session deduplication, and replays pending messages in FIFO order
// per session once Orca reconnects.
type deliveryQueue struct {
	path     string
	maxQueue int
	nowFunc  func() time.Time

	replayMu sync.Mutex // serializes network replay so concurrent callers never double-send
	mu       sync.Mutex // guards state and disk writes; never held across CLI calls
	state    deliveryState
}

func newDeliveryQueue(dataDir, project, botID string, maxQueue int, nowFunc func() time.Time) *deliveryQueue {
	if maxQueue <= 0 {
		maxQueue = defaultOfflineMaxQueue
	}
	scope := sha256.Sum256([]byte(project + "\x00" + botID))
	path := filepath.Join(dataDir, "orca-delivery", fmt.Sprintf("%x", scope), "queue.json")
	q := &deliveryQueue{
		path:     path,
		maxQueue: maxQueue,
		nowFunc:  nowFunc,
		state: deliveryState{
			Version: deliveryStateVersion,
		},
	}
	q.load()
	return q
}

func (q *deliveryQueue) now() time.Time {
	if q.nowFunc != nil {
		return q.nowFunc()
	}
	return time.Now()
}

func (q *deliveryQueue) load() {
	raw, err := os.ReadFile(q.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("orca: cannot read offline delivery queue", "path", q.path, "error", err)
		}
		return
	}
	var st deliveryState
	if err := json.Unmarshal(raw, &st); err != nil {
		backup := fmt.Sprintf("%s.corrupt.%d", q.path, q.now().UnixNano())
		_ = os.Rename(q.path, backup)
		slog.Warn("orca: corrupt offline delivery queue backed up and reset",
			"path", q.path, "backup", backup, "error", err)
		return
	}
	if st.Version == 0 {
		st.Version = deliveryStateVersion
	}
	var maxSeq uint64
	for _, item := range st.Pending {
		if item.Seq > maxSeq {
			maxSeq = item.Seq
		}
	}
	if st.NextSeq <= maxSeq {
		st.NextSeq = maxSeq + 1
	}
	sort.Slice(st.Pending, func(i, j int) bool { return st.Pending[i].Seq < st.Pending[j].Seq })
	q.state = st
}

// saveLocked atomically writes the queue state to disk via temp file + fsync + rename.
func (q *deliveryQueue) saveLocked() error {
	dir := filepath.Dir(q.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("orca: mkdir delivery dir: %w", err)
	}
	data, err := json.MarshalIndent(q.state, "", "  ")
	if err != nil {
		return fmt.Errorf("orca: marshal delivery queue: %w", err)
	}
	f, err := os.CreateTemp(dir, ".queue-*.tmp")
	if err != nil {
		return fmt.Errorf("orca: create temp delivery queue: %w", err)
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("orca: write temp delivery queue: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("orca: sync temp delivery queue: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("orca: close temp delivery queue: %w", err)
	}
	if err := os.Rename(tmpName, q.path); err != nil {
		return fmt.Errorf("orca: rename delivery queue: %w", err)
	}
	cleanup = false
	return nil
}

func deliverySessionKey(chatID string, isHomeChat bool) string {
	if bare := bareSessionID(chatID); bare != "" {
		return bare
	}
	if isHomeChat {
		return homeDeliverySessionKey
	}
	return ""
}

func deliveryDedupKey(messageID string) string {
	id := strings.TrimSpace(messageID)
	if id == "" {
		return ""
	}
	return "msg:" + id
}

func (q *deliveryQueue) isDuplicateLocked(sessionKey, dedupKey string) bool {
	if dedupKey == "" {
		return false
	}
	for _, item := range q.state.Pending {
		if item.SessionKey == sessionKey && item.DedupKey == dedupKey {
			return true
		}
	}
	for _, rec := range q.state.Delivered {
		if rec.SessionKey == sessionKey && rec.DedupKey == dedupKey {
			return true
		}
	}
	return false
}

func (q *deliveryQueue) isDuplicate(sessionKey, dedupKey string) bool {
	if q == nil || dedupKey == "" {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.isDuplicateLocked(sessionKey, dedupKey)
}

func (q *deliveryQueue) hasPending(sessionKey string) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.state.Pending {
		if sessionKey == "" || item.SessionKey == sessionKey {
			return true
		}
	}
	return false
}

func (q *deliveryQueue) pendingCount() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.state.Pending)
}

func (q *deliveryQueue) pendingSnapshot(sessionKey string) []queuedDelivery {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []queuedDelivery
	for _, item := range q.state.Pending {
		if sessionKey == "" || item.SessionKey == sessionKey {
			out = append(out, item)
		}
	}
	return out
}

func (q *deliveryQueue) enqueue(sessionKey, dedupKey string, req sendMessageReq, isHomeChat, private bool, messageID, lastErr string) (queued bool, duplicate bool, err error) {
	if q == nil {
		return false, false, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.isDuplicateLocked(sessionKey, dedupKey) {
		return false, true, nil
	}
	if len(q.state.Pending) >= q.maxQueue {
		return false, false, fmt.Errorf("orca: offline delivery queue full (%d items)", q.maxQueue)
	}
	if q.state.NextSeq == 0 {
		q.state.NextSeq = 1
	}
	seq := q.state.NextSeq
	q.state.NextSeq++
	q.state.Pending = append(q.state.Pending, queuedDelivery{
		Seq:        seq,
		DedupKey:   dedupKey,
		SessionKey: sessionKey,
		IsHomeChat: isHomeChat,
		Private:    private,
		MessageID:  strings.TrimSpace(messageID),
		Req:        req,
		CreatedAt:  q.now().UnixMilli(),
		Attempts:   1,
		LastError:  strings.TrimSpace(lastErr),
	})
	if err := q.saveLocked(); err != nil {
		// Roll back in-memory append if atomic persist failed so memory and disk never diverge.
		q.state.Pending = q.state.Pending[:len(q.state.Pending)-1]
		return false, false, err
	}
	return true, false, nil
}

func (q *deliveryQueue) recordDeliveredLocked(sessionKey, dedupKey string) bool {
	if dedupKey == "" || sessionKey == "" {
		return false
	}
	for _, rec := range q.state.Delivered {
		if rec.SessionKey == sessionKey && rec.DedupKey == dedupKey {
			return false
		}
	}
	q.state.Delivered = append(q.state.Delivered, deliveredRecord{
		SessionKey:  sessionKey,
		DedupKey:    dedupKey,
		DeliveredAt: q.now().UnixMilli(),
	})
	if len(q.state.Delivered) > maxDeliveredHistory {
		q.state.Delivered = q.state.Delivered[len(q.state.Delivered)-maxDeliveredHistory:]
	}
	return true
}

func (q *deliveryQueue) markDelivered(sessionKeys []string, dedupKey string) {
	if q == nil || dedupKey == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	changed := false
	for _, sk := range sessionKeys {
		if q.recordDeliveredLocked(sk, dedupKey) {
			changed = true
		}
	}
	if changed {
		if err := q.saveLocked(); err != nil {
			slog.Warn("orca: could not persist delivered message marker", "error", err)
		}
	}
}

func (q *deliveryQueue) completePending(seq uint64, extraSessionKey string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	idx := -1
	for i := range q.state.Pending {
		if q.state.Pending[i].Seq == seq {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	item := q.state.Pending[idx]
	q.state.Pending = append(q.state.Pending[:idx], q.state.Pending[idx+1:]...)
	if item.DedupKey != "" {
		q.recordDeliveredLocked(item.SessionKey, item.DedupKey)
		if extraSessionKey != "" && extraSessionKey != item.SessionKey {
			q.recordDeliveredLocked(extraSessionKey, item.DedupKey)
		}
	}
	if err := q.saveLocked(); err != nil {
		slog.Warn("orca: could not persist completed replay", "seq", seq, "error", err)
	}
}

func (q *deliveryQueue) dropPending(seq uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.state.Pending {
		if q.state.Pending[i].Seq == seq {
			q.state.Pending = append(q.state.Pending[:i], q.state.Pending[i+1:]...)
			if err := q.saveLocked(); err != nil {
				slog.Warn("orca: could not persist dropped replay item", "seq", seq, "error", err)
			}
			return
		}
	}
}

func (q *deliveryQueue) recordAttemptFailure(seq uint64, errMsg string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.state.Pending {
		if q.state.Pending[i].Seq == seq {
			q.state.Pending[i].Attempts++
			q.state.Pending[i].LastError = strings.TrimSpace(errMsg)
			if err := q.saveLocked(); err != nil {
				slog.Warn("orca: could not persist replay retry metadata", "seq", seq, "error", err)
			}
			return
		}
	}
}

// isTransientOfflineError reports whether err indicates Orca is temporarily
// offline, unreachable, or timed out, as opposed to a permanent semantic or
// authorization refusal.
func isTransientOfflineError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, core.ErrSessionNotProvisioned) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var cliErr *orcaCLIError
	if errors.As(err, &cliErr) {
		switch strings.ToLower(strings.TrimSpace(cliErr.Code)) {
		case "refused", "unauthorized", "forbidden", "permission_denied",
			"not_found", "invalid_argument", "bad_request", "unknown_command", "closed":
			return false
		case "offline", "unavailable", "disconnected", "connection_refused",
			"timeout", "timed_out", "daemon_unavailable", "network_error",
			"gateway_timeout", "service_unavailable":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection refused",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"eof",
		"i/o timeout",
		"timed out",
		"timeout",
		"deadline exceeded",
		"no such host",
		"network is unreachable",
		"host is down",
		"cannot connect",
		"failed to connect",
		"dial tcp",
		"dial unix",
		"connect: no such file",
		"offline",
		"disconnected",
		"unavailable",
		"daemon is not running",
		"daemon not running",
		"not connected",
		"server closed",
		"502 bad gateway",
		"503 service unavailable",
		"504 gateway timeout",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func sendRequestWithClient(ctx context.Context, client *orcaClient, req sendMessageReq) error {
	if req.ItemNumber == 0 && req.ChatID != "" && len(req.Body) <= maxAgentSendArgBytes {
		_, err := client.sendAgentMessage(ctx, req.ChatID, req.Body)
		var cliErr *orcaCLIError
		if !errors.As(err, &cliErr) || cliErr.Code != "unknown_command" {
			return err
		}
	}
	return client.sendMessage(ctx, req)
}

// flushDeliverySession replays pending messages in FIFO order. When sessionKey
// is empty, all sessions are replayed; otherwise only that session is replayed.
// Returns (delivered, remaining).
func (a *Agent) flushDeliverySession(ctx context.Context, sessionKey string) (int, int) {
	q := a.delivery
	if q == nil {
		return 0, 0
	}
	q.replayMu.Lock()
	defer q.replayMu.Unlock()

	items := q.pendingSnapshot(sessionKey)
	if len(items) == 0 {
		return 0, 0
	}

	client := a.client()
	blockedSessions := make(map[string]bool)
	delivered := 0

	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		if blockedSessions[item.SessionKey] {
			continue
		}

		// Double-check delivered history in case of a prior crash right after send.
		if item.DedupKey != "" {
			q.mu.Lock()
			alreadyDelivered := false
			for _, rec := range q.state.Delivered {
				if rec.SessionKey == item.SessionKey && rec.DedupKey == item.DedupKey {
					alreadyDelivered = true
					break
				}
			}
			q.mu.Unlock()
			if alreadyDelivered {
				q.dropPending(item.Seq)
				continue
			}
		}

		// Private member sessions MUST re-verify isolation before replay and
		// never fall back to Home Chat.
		if item.Private {
			if !a.isUserSessionID(item.Req.ChatID) {
				slog.Warn("orca: dropping queued private message because user binding was removed",
					"bot", a.botID, "seq", item.Seq, "session", item.SessionKey)
				q.dropPending(item.Seq)
				continue
			}
			if err := a.verifyPrivateForReplay(ctx, client, item.Req.ChatID); err != nil {
				if isTransientOfflineError(err) {
					q.recordAttemptFailure(item.Seq, err.Error())
					blockedSessions[item.SessionKey] = true
					continue
				}
				slog.Warn("orca: dropping queued private message because bound chat is no longer valid",
					"bot", a.botID, "seq", item.Seq, "session", item.SessionKey, "error", err)
				q.dropPending(item.Seq)
				continue
			}
		}

		req := item.Req
		resolvedChat := bareSessionID(req.ChatID)
		if item.IsHomeChat && req.ItemNumber == 0 && resolvedChat == "" {
			homeID, err := client.findHomeChat(ctx, a.botID)
			if err != nil {
				q.recordAttemptFailure(item.Seq, err.Error())
				blockedSessions[item.SessionKey] = true
				continue
			}
			if homeID != "" {
				req.ChatID = homeID
				resolvedChat = bareSessionID(homeID)
			}
		}

		if err := sendRequestWithClient(ctx, client, req); err != nil {
			if isTransientOfflineError(err) {
				q.recordAttemptFailure(item.Seq, err.Error())
				blockedSessions[item.SessionKey] = true
				slog.Debug("orca: offline replay deferred; Orca still unreachable",
					"bot", a.botID, "seq", item.Seq, "session", item.SessionKey, "error", err)
				continue
			}
			slog.Warn("orca: dropping queued message after permanent send error",
				"bot", a.botID, "seq", item.Seq, "session", item.SessionKey, "error", err)
			q.dropPending(item.Seq)
			continue
		}

		q.completePending(item.Seq, resolvedChat)
		delivered++
		slog.Info("orca: replayed queued offline message",
			"bot", a.botID, "seq", item.Seq, "session", item.SessionKey, "message_id", item.MessageID)
	}

	if delivered > 0 {
		a.mu.Lock()
		p := a.poller
		a.mu.Unlock()
		if p != nil {
			p.notify()
		}
	}

	remaining := len(q.pendingSnapshot(sessionKey))
	return delivered, remaining
}

// verifyPrivateForReplay checks whether a queued private-session chat is still
// open and non-home, preserving transient lookup errors so replay can retry
// when Orca comes back online while rejecting permanently closed/home chats.
func (a *Agent) verifyPrivateForReplay(ctx context.Context, client *orcaClient, chatID string) error {
	chats, err := client.listChats(ctx, a.botID)
	if err != nil {
		return err
	}
	for _, ch := range chats {
		if bareSessionID(ch.ID) == bareSessionID(chatID) && !ch.Closed && !ch.Home {
			return nil
		}
	}
	return fmt.Errorf("%w: bound chat unavailable", core.ErrSessionNotProvisioned)
}

func (a *Agent) ensureDeliveryReplayer() {
	if a.delivery == nil {
		return
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	if a.replayerDone != nil {
		wake := a.replayerWake
		a.mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
		return
	}
	if a.delivery.pendingCount() == 0 {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	a.replayerCancel = cancel
	a.replayerWake = wake
	a.replayerDone = done
	a.mu.Unlock()

	go a.runDeliveryReplayer(ctx, wake, done)
}

func (a *Agent) runDeliveryReplayer(ctx context.Context, wake <-chan struct{}, done chan struct{}) {
	defer close(done)

	base := a.offlineRetryEvery
	if base <= 0 {
		base = defaultOfflineRetryMs * time.Millisecond
	}
	maxDelay := a.offlineMaxRetry
	if maxDelay < base {
		maxDelay = base
	}
	backoff := base

	timer := time.NewTimer(backoff)
	defer timer.Stop()

	// Attempt an immediate flush on startup (for persisted items from before a
	// restart) so recovered messages do not wait an extra full backoff tick.
	if a.delivery.pendingCount() > 0 {
		delivered, remaining := a.flushDeliverySession(ctx, "")
		if delivered > 0 || remaining == 0 {
			backoff = base
		} else {
			backoff = min(backoff*2, maxDelay)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if remaining > 0 {
			timer.Reset(backoff)
		}
	} else {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}

	for {
		var tick <-chan time.Time
		if a.delivery.pendingCount() > 0 {
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			backoff = base
			if a.delivery.pendingCount() == 0 {
				continue
			}
		case <-tick:
		}

		delivered, remaining := a.flushDeliverySession(ctx, "")
		if remaining == 0 {
			backoff = base
			continue
		}
		if delivered > 0 {
			backoff = base
		} else {
			backoff = min(backoff*2, maxDelay)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(backoff)
	}
}
