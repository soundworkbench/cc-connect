package orca

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	defaultOfflineRetryMs = 5000
	maxOutboxPending      = 500
	maxOutboxDone         = 1000
	outboxDoneRetention   = 72 * time.Hour
	minOutboxOverlap      = 3
)

// errOrcaOffline reports that Orca could not be reached.
var errOrcaOffline = errors.New("orca is offline")

type outboxState string

const (
	outboxQueued  outboxState = "queued"  // certainly not sent
	outboxSending outboxState = "sending" // may have been sent, check before retrying
	outboxDone    outboxState = "done"    // kept as a tombstone for deduplication
)

// outboxRecord is one accepted message. Chat is empty until the Home Chat of
// a bot that was already unreachable at session start becomes known.
type outboxRecord struct {
	ID     string              `json:"id"`
	Chat   string              `json:"chat,omitempty"`
	Home   bool                `json:"home,omitempty"`
	State  outboxState         `json:"state"`
	At     time.Time           `json:"at"`
	Origin *core.SessionOrigin `json:"origin,omitempty"`
	Req    *sendMessageReq     `json:"req,omitempty"`
	Tries  int                 `json:"tries,omitempty"`

	// Set before a send: the submitted text and digests of the transcript
	// preceding it. Whole means that the transcript was not truncated.
	Sent      string   `json:"sent,omitempty"`
	Before    []string `json:"before,omitempty"`
	Baselined bool     `json:"baselined,omitempty"`
	Whole     bool     `json:"whole,omitempty"`

	live bool // owned by a Session.Send in this process, not by the replayer
}

func (r *outboxRecord) in(chat string, home bool) bool {
	if r.Chat == "" || chat == "" {
		return r.Home && home
	}
	return bareSessionID(r.Chat) == bareSessionID(chat)
}

func (r *outboxRecord) waiting() bool { return r.State != outboxDone && !r.live }

func (r *outboxRecord) valid() bool {
	switch r.State {
	case outboxDone:
		return r.ID != ""
	case outboxQueued, outboxSending:
		return r.ID != "" && r.Req != nil
	}
	return false
}

// outbox is the durable ledger of one bot in one project. Its file holds one
// JSON record per line in order of arrival and is only ever replaced as a whole.
type outbox struct {
	path    string
	mu      sync.Mutex
	records []*outboxRecord
}

func openOutbox(dataDir, project, bot string) *outbox {
	scope := sha256.Sum256([]byte(project + "\x00" + bot))
	b := &outbox{path: filepath.Join(dataDir, "orca-outbox", fmt.Sprintf("%x.jsonl", scope))}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b
	}
	if err != nil {
		// Never replace a ledger that could not be read.
		slog.Error("orca: offline queue disabled, its file is unreadable", "path", b.path, "error", err)
		return nil
	}
	bad := 0
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		r := new(outboxRecord)
		if json.Unmarshal(line, r) != nil || !r.valid() {
			bad++
			continue
		}
		b.records = append(b.records, r)
	}
	if bad > 0 {
		backup := fmt.Sprintf("%s.corrupt-%d", b.path, time.Now().UnixNano())
		err := writeCursor(backup, string(data))
		slog.Error("orca: offline queue file has damaged records, keeping the rest",
			"path", b.path, "damaged", bad, "backup", backup, "backup_error", err)
	}
	return b
}

// Called under mu.
func (b *outbox) save() error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range b.records {
		if err := enc.Encode(r); err != nil {
			return fmt.Errorf("orca: encode offline queue: %w", err)
		}
	}
	if err := writeCursor(b.path, buf.String()); err != nil {
		return fmt.Errorf("orca: save offline queue: %w", err)
	}
	dir, err := os.Open(filepath.Dir(b.path))
	if err != nil {
		return fmt.Errorf("orca: open offline queue directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("orca: sync offline queue directory: %w", err)
	}
	return nil
}

// Called under mu.
func (b *outbox) prune() {
	cutoff, done := time.Now().Add(-outboxDoneRetention), 0
	for i := len(b.records) - 1; i >= 0; i-- {
		if r := b.records[i]; r.State == outboxDone {
			if done++; done > maxOutboxDone || r.At.Before(cutoff) {
				b.records = slices.Delete(b.records, i, i+1)
			}
		}
	}
}

// lookup reports whether a message of a chat was already accepted, and whether
// kept messages of that chat are still waiting.
func (b *outbox) lookup(id, chat string, home bool) (known, waiting bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lookupLocked(id, chat, home)
}

func (b *outbox) lookupLocked(id, chat string, home bool) (known, waiting bool) {
	for _, r := range b.records {
		if r.in(chat, home) {
			known = known || r.ID == id
			waiting = waiting || r.waiting()
		}
	}
	return known, waiting
}

// admit stores a new message. It is owned by the caller unless hold is set or
// older messages of the same chat are waiting.
func (b *outbox) admit(r *outboxRecord, hold bool) (known bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	known, waiting := b.lookupLocked(r.ID, r.Chat, r.Home)
	if known {
		return true, nil
	}
	pending := 0
	for _, other := range b.records {
		if other.State != outboxDone {
			pending++
		}
	}
	if pending >= maxOutboxPending {
		return false, errors.New("orca: offline queue is full")
	}
	b.prune()
	r.State, r.At, r.live = outboxQueued, time.Now(), !hold && !waiting
	b.records = append(b.records, r)
	if err := b.save(); err != nil {
		b.records = b.records[:len(b.records)-1]
		return false, err
	}
	return false, nil
}

// change applies fn to a record. The new state stands in memory even if it
// could not be saved.
func (b *outbox) change(fn func()) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn()
	return b.save()
}

// begin must be durable before the CLI runs, or a crash could repeat the send.
func (b *outbox) begin(r *outboxRecord, chat string, w *turnWindow, limit int) error {
	before := make([]string, 0, len(w.prev))
	for _, e := range w.prev {
		before = append(before, entryDigest(e))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	old := *r
	r.State, r.Chat, r.Sent = outboxSending, chat, w.prompt
	r.Before, r.Baselined = before, w.baselined
	r.Whole = w.baselined && !w.limited && len(w.prev) < limit
	if err := b.save(); err != nil {
		*r = old
		return err
	}
	return nil
}

func (b *outbox) finish(r *outboxRecord) {
	err := b.change(func() {
		*r = outboxRecord{ID: r.ID, Chat: r.Chat, Home: r.Home, State: outboxDone, At: time.Now()}
	})
	if err != nil {
		slog.Warn("orca: delivery not recorded, it will be checked after a restart", "error", err)
	}
}

// requeue returns a message that certainly did not arrive to the queue.
func (b *outbox) requeue(r *outboxRecord, refused bool) {
	err := b.change(func() {
		r.State = outboxQueued
		if refused {
			r.Tries++
		}
	})
	if err != nil {
		slog.Warn("orca: offline queue not saved", "error", err)
	}
}

// release hands a message over to the replayer.
func (b *outbox) release(r *outboxRecord) {
	b.mu.Lock()
	r.live = false
	b.mu.Unlock()
}

// forget drops a message whose failure was reported to its sender.
func (b *outbox) forget(r *outboxRecord) {
	err := b.change(func() {
		b.records = slices.DeleteFunc(b.records, func(o *outboxRecord) bool { return o == r })
	})
	if err != nil {
		slog.Warn("orca: offline queue not saved", "error", err)
	}
}

// recordSent remembers a message delivered without the queue.
func (b *outbox) recordSent(id, chat string, home bool) {
	err := b.change(func() {
		b.prune()
		b.records = append(b.records, &outboxRecord{ID: id, Chat: chat, Home: home, State: outboxDone, At: time.Now()})
	})
	if err != nil {
		slog.Warn("orca: offline queue not saved", "error", err)
	}
}

// chats lists the chats with waiting messages, "" standing for an unknown Home.
func (b *outbox) chats() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, r := range b.records {
		if chat := bareSessionID(r.Chat); r.waiting() && !slices.Contains(out, chat) {
			out = append(out, chat)
		}
	}
	return out
}

// bindHome gives messages accepted before the Home Chat was known their
// address. Members never have such messages, because they are always bound.
func (b *outbox) bindHome(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.records {
		if r.waiting() && r.Chat == "" && r.Home && (r.Origin == nil || r.Origin.Admin) {
			r.Chat = id // saved with the next change
		}
	}
}

// next returns the oldest waiting message of a chat and a copy of its content.
func (b *outbox) next(chat string) (*outboxRecord, outboxRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.records {
		if r.waiting() && r.Chat != "" && bareSessionID(r.Chat) == chat {
			return r, *r
		}
	}
	return nil, outboxRecord{}
}

func (b *outbox) copyOf(r *outboxRecord) outboxRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	return *r
}

func entryDigest(e orcaEntry) string {
	sum := sha256.Sum256([]byte(entryKey(e)))
	return fmt.Sprintf("%x", sum[:12])
}

type arrival int

const (
	arrivalUnknown arrival = iota
	arrivalFound
	arrivalAbsent
)

// arrived decides from the transcript whether an interrupted send reached the
// chat. Only entries after the recorded baseline count, because the same text
// may have been sent before. Without a provable continuation it is unknown.
func (r *outboxRecord) arrived(snap *orcaReadResult, limit int) arrival {
	if !r.Baselined || r.Req == nil || r.Req.ItemNumber > 0 {
		return arrivalUnknown // item replies travel as mail, not as chat messages
	}
	w := turnWindow{prompt: r.Sent}
	cur := snap.Entries
	whole := !snap.Limited && len(cur) < limit
	scan := func(entries []orcaEntry) arrival {
		for _, e := range entries {
			// Isolated adapters can rewrite the first message of an empty chat.
			if w.matches(e) || (userMessage(e) && r.Whole && len(r.Before) == 0 && !r.Home) {
				return arrivalFound
			}
		}
		return arrivalAbsent
	}
	if len(r.Before) == 0 {
		if got := scan(cur); r.Whole && (got == arrivalFound || whole) {
			return got
		}
		return arrivalUnknown
	}
	digests := make([]string, len(cur))
	for i, e := range cur {
		digests[i] = entryDigest(e)
	}
	// The last baseline entry may have been an answer that kept growing.
	for last := len(r.Before) - 1; last >= max(0, len(r.Before)-2); last-- {
		result, matched := arrivalUnknown, false
		for i := range cur {
			if (r.Whole && i > last) || (whole && i < last) {
				continue // would contradict a complete history
			}
			n := min(i, last) + 1
			if n < min(minOutboxOverlap, last+1) || !slices.Equal(digests[i+1-n:i+1], r.Before[last+1-n:last+1]) {
				continue
			}
			got := scan(cur[i+1:])
			if matched && got != result {
				return arrivalUnknown
			}
			result, matched = got, true
		}
		if matched {
			return result
		}
	}
	return arrivalUnknown
}

// cliError extracts Orca's own error report, if the CLI got as far as one.
func cliError(err error) *orcaCLIError {
	var reported *orcaCLIError
	if errors.As(err, &reported) {
		return reported
	}
	var exit *execExitError
	if errors.As(err, &exit) {
		var env orcaEnvelope
		if json.Unmarshal(exit.stdout, &env) == nil && env.OK != nil && !*env.OK && errors.As(extractOrcaError(env.Error), &reported) {
			return reported
		}
	}
	return nil
}

var connectionErrors = []string{
	"connection refused", "econnrefused", "connection reset", "not running", "unreachable", "offline",
	"could not connect", "cannot connect", "failed to connect", "runtime_unavailable", "runtime unavailable",
	"no such container", "is the docker daemon running",
}

// connectionLost recognizes failures to contact Orca at all.
func connectionLost(err error) bool {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	text := err.Error()
	if reported := cliError(err); reported != nil {
		text = reported.Error()
	}
	text = strings.ToLower(text)
	return slices.ContainsFunc(connectionErrors, func(s string) bool { return strings.Contains(text, s) })
}

// unreachable reports whether a command failed without an answer from Orca.
// An error reported by Orca itself proves that it is running.
func unreachable(err error) bool {
	return err != nil && (cliError(err) == nil || connectionLost(err))
}
