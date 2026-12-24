package orca

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// The bot poller is the only background reader. A Send reservation spans
// the pre-send snapshot through the final foreground event. The generation
// also invalidates reads that straddle an entire foreground turn.
type replySync struct {
	mu                        sync.Mutex
	active                    int
	generation                uint64
	homeID, dir, path, cursor string
	dirty                     bool
	acknowledged              map[string]bool
}

func newReplySync(dataDir, project, bot string) *replySync {
	scope := sha256.Sum256([]byte(project + "\x00" + bot))
	return &replySync{dir: filepath.Join(dataDir, "orca-replies", fmt.Sprintf("%x", scope))}
}

func (r *replySync) begin(chat string, homeSession bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A scheduled session can be bound directly to the verified Home Chat.
	if !homeSession && (r.homeID == "" || chat != r.homeID) {
		return false
	}
	r.active++
	r.generation++
	return true
}

func (r *replySync) end() {
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
}

func (p *botPoller) pollReplies(push func(string) error) {
	a := p.agent
	r := a.replies
	r.mu.Lock()
	gen, busy, home := r.generation, r.active != 0, r.homeID
	r.mu.Unlock()
	if busy {
		return
	}
	if home == "" {
		id, err := p.client.findHomeChat(p.ctx, a.botID)
		if err != nil || id == "" || a.isMappedSessionID(id) {
			slog.Debug("orca: no verified Home Chat for async replies", "bot", a.botID)
			return
		}
		home = id
	}
	snap, err := p.client.readSession(p.ctx, home, a.readLimit)
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen != r.generation || p.ctx.Err() != nil {
		return
	}
	if err != nil || (snap.OrcaSessionID != "" && snap.OrcaSessionID != home) {
		slog.Debug("orca: Home Chat read failed", "bot", a.botID)
		r.homeID = ""
		return
	}
	r.homeID = home
	r.consume(home, snap, push)
}

// A wake may have completed during idle backoff, just before Send. Consume
// that already-final baseline before the foreground result moves past it.
// Only a Home Chat verified by the bot poller may ever supply a DM.
func (a *Agent) syncBeforeSend(chat string, snap *orcaReadResult) {
	a.mu.Lock()
	push := a.pushReply
	a.mu.Unlock()
	if push == nil || (snap.OrcaSessionID != "" && snap.OrcaSessionID != chat) {
		return
	}
	r := a.replies
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == 1 && r.homeID == chat {
		r.consume(chat, snap, push)
	}
}

// Only acknowledge replies actually owned by a foreground poller. Leave
// intervening wakes for the single background reader, even when two sends
// finish in the opposite order from their entries in the transcript.
func (r *replySync) foreground(chat string, snap *orcaReadResult, cursors []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.homeID != "" && chat != r.homeID {
		return
	}
	if r.acknowledged == nil {
		r.acknowledged = make(map[string]bool)
	}
	for _, cursor := range cursors {
		r.acknowledged[cursor] = true
	}
	if r.active == 1 {
		r.consume(chat, snap, nil)
	}
}

func replyCursor(turn, user string, last orcaEntry) string {
	key := turn + "\x00" + transcriptID(last.ID)
	if key == "\x00" {
		key = user + "\x00" + last.Text
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

type homeReply struct {
	cursor, text string
}

// Only the last assistant message of each turn is a candidate. Tool calls
// invalidate preceding progress text. Older CLI versions expose no entry
// IDs, so use an opaque digest of the turn as a fallback cursor.
func homeReplies(snap *orcaReadResult) []homeReply {
	var replies []homeReply
	var last *orcaEntry
	var turn, user string
	flush := func() {
		if last == nil || (last.State != "" && !isDoneState(strings.ToLower(strings.TrimSpace(last.State)))) {
			return
		}
		replies = append(replies, homeReply{replyCursor(turn, user, *last), last.Text})
	}
	for i := range snap.Entries {
		e := &snap.Entries[i]
		id := transcriptID(e.TurnID)
		if (e.Kind == "message" && e.Role == "user") || (id != "" && turn != "" && id != turn) {
			flush()
			last, user, turn = nil, "", ""
		}
		if id != "" {
			turn = id
		}
		switch {
		case e.Kind == "tool":
			last = nil
		case e.Kind == "message" && e.Role == "user":
			user = e.Text
		case e.Kind == "message" && e.Role == "assistant":
			last = e
		}
	}
	if isDoneState(strings.ToLower(strings.TrimSpace(snap.State))) {
		flush()
	}
	return replies
}

// Called under mu. A nil push acknowledges a foreground snapshot. On first
// observation, baseline even an empty transcript or a turn still in progress.
func (r *replySync) consume(chat string, snap *orcaReadResult, push func(string) error) {
	path := filepath.Join(r.dir, fmt.Sprintf("%x.cursor", sha256.Sum256([]byte(chat))))
	if r.path != path {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("orca: cannot read reply cursor")
			return
		}
		r.path, r.cursor, r.dirty = path, string(data), false
		if b, err := hex.DecodeString(r.cursor); err != nil || len(b) != sha256.Size {
			r.cursor = ""
		}
	}
	if r.dirty {
		r.advance(r.cursor)
	}
	if r.cursor != "" && !isDoneState(strings.ToLower(strings.TrimSpace(snap.State))) {
		return
	}
	replies := homeReplies(snap)
	if r.cursor == "" {
		if len(replies) > 0 {
			r.advance(replies[len(replies)-1].cursor)
		} else {
			r.advance(emptyCursor)
		}
		return
	}
	if len(replies) == 0 {
		return
	}
	// When the CLI window has rolled past our cursor, only the latest
	// final is safe to send. Never replay the whole truncated history.
	start := 0
	if r.cursor != emptyCursor {
		start = len(replies) - 1
		for i := len(replies) - 1; i >= 0; i-- {
			if replies[i].cursor == r.cursor {
				start = i + 1
				break
			}
		}
	}
	for _, reply := range replies[start:] {
		if r.acknowledged[reply.cursor] {
			r.advance(reply.cursor)
			delete(r.acknowledged, reply.cursor)
			continue
		}
		if push == nil {
			return
		}
		if err := push(visualReplyText(reply.text)); err != nil {
			slog.Warn("orca: async owner reply delivery failed")
			return
		}
		r.advance(reply.cursor)
	}
	if push != nil {
		// Older acknowledgements have fallen out of the read window.
		clear(r.acknowledged)
	}
}

const emptyCursor = "0000000000000000000000000000000000000000000000000000000000000000"

func (r *replySync) advance(cursor string) {
	if !r.dirty && r.cursor == cursor {
		return
	}
	r.cursor = cursor
	err := writeCursor(r.path, cursor)
	r.dirty = err != nil
	if err != nil {
		slog.Warn("orca: could not persist reply cursor")
	}
}

// Keep the temporary file on the same filesystem as the destination.
func writeCursor(path, cursor string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".cursor-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(cursor); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
