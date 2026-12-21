package orca

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultReplayTTL     = 20 * 60
	defaultReplayRetries = 25
	receiptRetention     = 24 * time.Hour
)

func digest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// The directory binds the bot, project, Orca home and sender. Only pending
// deliveries known to be unsent need a body. A crash during a CLI call leaves
// a check-only record, never a command that can be blindly executed again.
type delivery struct {
	Key     string
	Chat    string
	Item    int      `json:",omitempty"`
	Body    string   `json:",omitempty"`
	Files   []string `json:",omitempty"`
	Check   bool     `json:",omitempty"`
	Expires time.Time
	Next    time.Time
	Retries int
	active  bool
}

type journal struct {
	Pending []*delivery
	Seen    map[string]time.Time
}

type deliveryQueue struct {
	mu sync.Mutex
	journal
	path        string
	bot, sender string
	home        string
	inflight    sync.WaitGroup
	ttl         time.Duration
	maxRetries  int
	client      *orcaClient
	ctx         context.Context
	cancel      context.CancelFunc
	wake        chan struct{}
	done        chan struct{}
}

func openQueue(a *Agent, project string, ttl, retries int) (*deliveryQueue, error) {
	if ttl <= 0 || ttl > 86400 || retries <= 0 || retries > 1000 {
		return nil, errors.New("orca: invalid replay limits")
	}
	scope := digest(project, a.botID, a.orcaHome, a.senderID)
	q := &deliveryQueue{
		path: filepath.Join(a.dataDir, "orca-delivery", scope, "queue.json"),
		bot:  a.botID, sender: a.senderID, client: a.client(),
		ttl: time.Duration(ttl) * time.Second, maxRetries: retries,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	// Clean only our own uncommitted snapshots after an interrupted rename.
	dir := filepath.Dir(q.path)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, errJournal
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".queue-") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return nil, errJournal
			}
		}
	}
	raw, err := os.ReadFile(q.path)
	if err == nil {
		if json.Unmarshal(raw, &q.journal) != nil || q.Seen == nil {
			return nil, errors.New("orca: invalid delivery journal")
		}
		for _, d := range q.Pending {
			if d == nil || d.Key == "" || d.Expires.IsZero() || d.Retries < 0 {
				return nil, errors.New("orca: invalid pending delivery")
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, errors.New("orca: cannot read delivery journal")
	} else {
		q.Seen = make(map[string]time.Time)
	}
	q.ctx, q.cancel = context.WithCancel(context.Background())
	go q.run()
	return q, nil
}

func (q *deliveryQueue) stop() {
	q.mu.Lock()
	q.cancel()
	q.mu.Unlock()
	<-q.done
	q.inflight.Wait()
}

// Always rename on the destination filesystem. Never fall back to truncating
// the only copy, including when the system temp directory is on another mount.
func (q *deliveryQueue) save() error {
	raw, err := json.Marshal(q.journal)
	if err != nil {
		return err
	}
	dir := filepath.Dir(q.path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".queue-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), q.path)
}

var errJournal = errors.New("orca: unable to persist delivery state")

func (q *deliveryQueue) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// An unresolved Home destination and its subsequently discovered ID are
// the same FIFO. A named non-Home chat must never inherit that alias.
func (q *deliveryQueue) rememberHome(chat string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.home = chat
}

func marker(key string) string { return "[cc:" + key + "]" }

// submit reserves the key before sending, including for simultaneous duplicate
// events. Do not hold mu over CLI calls. Other chats can proceed independently.
func (q *deliveryQueue) submit(ctx context.Context, id string, req sendMessageReq) (bool, error) {
	if strings.TrimSpace(id) == "" {
		// Synthetic turns without a platform ID are distinct, even for equal text.
		id = shortRandHex(16)
	}
	key := digest(q.bot, req.ChatID, id)
	q.mu.Lock()
	if q.ctx.Err() != nil || ctx.Err() != nil {
		q.mu.Unlock()
		return false, context.Canceled
	}
	now := time.Now()
	alias := key
	if req.ChatID == q.home {
		alias = digest(q.bot, "", id)
	}
	if now.Before(q.Seen[key]) || now.Before(q.Seen[alias]) {
		q.mu.Unlock()
		return false, nil
	}
	behind := false
	for _, p := range q.Pending {
		if p.Key == key || p.Key == alias {
			q.mu.Unlock()
			return false, nil
		}
		if p.Chat == req.ChatID || (p.Chat == "" && req.ChatID == q.home) {
			behind = true
		}
	}
	d := &delivery{Key: key, Chat: req.ChatID, Item: req.ItemNumber, Expires: now.Add(q.ttl), Next: now, active: !behind, Check: !behind}
	if behind {
		d.Body, d.Files = req.Body, req.Files
	}
	q.Pending = append(q.Pending, d)
	if err := q.save(); err != nil {
		q.Pending = q.Pending[:len(q.Pending)-1]
		q.mu.Unlock()
		return false, errJournal
	}
	if !behind {
		q.inflight.Add(1)
	}
	q.mu.Unlock()
	if behind {
		q.notify()
		return false, nil
	}
	defer q.inflight.Done()
	return q.attempt(ctx, d, req.Body, req.Files, false)
}

// The subject is an opaque receipt marker, never the user's first line (CLI
// arguments may be visible in process listings). Keep stdin unmodified.
func (q *deliveryQueue) attempt(parent context.Context, d *delivery, body string, files []string, check bool) (bool, error) {
	ctx, cancel := context.WithDeadline(parent, d.Expires)
	defer cancel()
	var err error
	if check {
		err = errUnconfirmed
	} else if parent.Err() != nil && d.Retries == 0 {
		err = errRejected
	} else {
		req := sendMessageReq{BotID: q.bot, From: q.sender, ChatID: d.Chat, ItemNumber: d.Item,
			Type: "question", Subject: marker(d.Key), Body: body, Files: files}
		if d.Item > 0 {
			req.Type = "handoff"
		}
		if d.Retries > 0 && d.Item > 0 {
			// --item and --chat are mutually exclusive. Never hand off to
			// an item that has moved to a different conversation.
			item, lookupErr := q.client.showItem(ctx, d.Item)
			switch {
			case lookupErr != nil:
				err = errOffline
			case item.Number != d.Item || (d.Chat != "" && itemChatID(item) != d.Chat):
				err = errRejected
			}
		}
		if err == nil {
			if ctx.Err() != nil || !time.Now().Before(d.Expires) {
				err = errOffline
			} else {
				err = q.client.sendMessage(ctx, req)
			}
		}
	}
	if errors.Is(err, errUnconfirmed) && ctx.Err() == nil && q.confirmed(ctx, d) {
		err = nil
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	d.active = false
	now := time.Now()
	switch {
	case err == nil, errors.Is(err, errRejected):
		q.finish(d, now)
	case !now.Before(d.Expires), d.Retries >= q.maxRetries:
		q.finish(d, now)
		slog.Warn("orca: delivery expired or retry limit reached")
	default:
		if errors.Is(err, errOffline) {
			d.Check = false
			d.Body, d.Files = body, files
		}
		delay := min(time.Second<<min(d.Retries, 6), time.Minute)
		d.Next = now.Add(delay)
		slog.Warn("orca: delivery pending", "verify_only", d.Check, "retries", d.Retries)
	}
	q.notify()
	if saveErr := q.save(); saveErr != nil {
		return false, errJournal
	}
	if errors.Is(err, errRejected) {
		return false, err
	}
	return err == nil, nil
}

// A limited transcript cannot prove non-delivery. Only a positive receipt
// in the target session can resolve an ambiguous send before expiry.
func (q *deliveryQueue) confirmed(ctx context.Context, d *delivery) bool {
	chat := d.Chat
	if chat == "" {
		var err error
		chat, err = q.client.findHomeChat(ctx, q.bot)
		if err != nil || chat == "" {
			return false
		}
	}
	snap, err := q.client.readSession(ctx, chat, 100)
	if err != nil || (snap.OrcaSessionID != "" && snap.OrcaSessionID != strings.TrimPrefix(chat, "orca_session_id:")) {
		return false
	}
	for _, e := range snap.Entries {
		if e.Kind == "message" && e.Role == "user" && strings.Contains(e.Text, marker(d.Key)) {
			return true
		}
	}
	return false
}

func (q *deliveryQueue) finish(d *delivery, now time.Time) {
	q.Seen[d.Key] = now.Add(receiptRetention)
	q.Pending = slices.DeleteFunc(q.Pending, func(p *delivery) bool { return p == d })
}

func (q *deliveryQueue) run() {
	defer close(q.done)
	for q.ctx.Err() == nil {
		wait, err := q.step()
		if err != nil {
			slog.Error("orca: delivery worker stopped after journal failure")
			q.cancel()
			return
		}
		if wait <= 0 {
			continue
		}
		select {
		case <-q.ctx.Done():
			return
		case <-q.wake:
		case <-time.After(wait):
		}
	}
}

// Only the oldest pending message of each chat may advance. Check expiration
// even for followers so a blocked head cannot extend their lifetime.
func (q *deliveryQueue) step() (time.Duration, error) {
	q.mu.Lock()
	now := time.Now()
	next := now.Add(receiptRetention)
	dirty := false
	for k, until := range q.Seen {
		if !now.Before(until) {
			delete(q.Seen, k)
			dirty = true
		} else if until.Before(next) {
			next = until
		}
	}
	q.Pending = slices.DeleteFunc(q.Pending, func(d *delivery) bool {
		if d.active || (now.Before(d.Expires) && d.Retries < q.maxRetries) {
			return false
		}
		q.Seen[d.Key] = now.Add(receiptRetention)
		slog.Warn("orca: discarded expired or exhausted delivery")
		dirty = true
		return true
	})
	heads := map[string]bool{}
	var ready *delivery
	for _, d := range q.Pending {
		chat := d.Chat
		if chat == "" {
			chat = q.home
		}
		first := !heads[chat]
		heads[chat] = true
		if d.active {
			continue
		}
		if d.Expires.Before(next) {
			next = d.Expires
		}
		if !first {
			continue
		}
		if !now.Before(d.Next) {
			ready = d
			break
		}
		if d.Next.Before(next) {
			next = d.Next
		}
	}
	if ready == nil {
		defer q.mu.Unlock()
		if dirty {
			return time.Until(next), q.save()
		}
		return time.Until(next), nil
	}
	body, files, check := ready.Body, ready.Files, ready.Check
	ready.Retries++
	ready.active, ready.Check = true, true
	ready.Body, ready.Files = "", nil
	if err := q.save(); err != nil {
		q.mu.Unlock()
		return 0, errJournal
	}
	q.mu.Unlock()
	_, err := q.attempt(q.ctx, ready, body, files, check)
	if errors.Is(err, errRejected) {
		slog.Warn("orca: replay rejected")
		return 0, nil
	}
	return 0, err
}
