package orca

import (
	"context"
	"fmt"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// A transcript belongs to the chat, not to a Send. Only the submitted user
// message (or an explicit steer) opens a segment for this poller.
type turnWindow struct {
	prev                []orcaEntry
	baselined, isolated bool
	limited             bool // the baseline was truncated by the CLI
	prompt              string
	started, open       bool
	turnID, user        string
	answer              orcaEntry // raw: its text identifies the reply cursor
	shown               string    // cleaned draft already emitted for answer
	acknowledged        []string
}

func userMessage(e orcaEntry) bool { return e.Kind == "message" && e.Role == "user" }

func (w *turnWindow) matches(e orcaEntry) bool {
	if !userMessage(e) || w.prompt == "" {
		return false
	}
	text := strings.TrimSpace(e.Text)
	// The orchestration fallback wraps the message in a mail envelope.
	return text == w.prompt || (strings.Contains(text, "[Reply:") &&
		strings.Contains("\n"+text+"\n", "\n"+w.prompt+"\n"))
}

// After a discontinuity never interpret a bare assistant entry as an
// append. Rebind at an identifiable boundary, even if it is mid-window.
func (w *turnWindow) anchor(entries []orcaEntry) int {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if w.open {
			if w.turnID != "" && transcriptID(e.TurnID) == w.turnID {
				for i > 0 && !userMessage(entries[i]) && transcriptID(entries[i-1].TurnID) == w.turnID {
					i--
				}
				return i
			}
			// A wider read can expose the user again, with older history
			// before it that prevented a suffix/prefix match.
			if w.turnID == "" && w.user != "" && userMessage(e) && e.Text == w.user {
				return i
			}
		}
		if !w.started && w.matches(e) {
			// Repeated scheduled prompts may also exist in the baseline.
			for _, old := range w.prev {
				if entryKey(old) == entryKey(e) {
					return -1
				}
			}
			return i
		}
	}
	return -1
}

func (w *turnWindow) read(ctx context.Context, s *Session, chat string) (*orcaReadResult, string, []orcaEntry, error) {
	limit := s.agent.readLimit
	for {
		snap, err := s.client.readSession(ctx, chat, limit)
		if err != nil {
			return nil, "", nil, err
		}
		cur := snap.Entries
		if len(cur) == 0 {
			return snap, "", nil, nil
		}
		delta, _, added := diffEntries(w.prev, cur)
		truncated := snap.Limited || len(cur) >= limit
		if added == nil || !w.baselined || (len(w.prev) == 0 && truncated) {
			start := w.anchor(cur)
			if start < 0 && truncated && limit < maxReadLimit {
				limit = maxReadLimit
				continue
			}
			delta, added = "", nil
			if start >= 0 {
				added = cur[start:]
				if w.open && userMessage(added[0]) {
					added = added[1:]
				}
			} else if w.open {
				// No continuity proof. Do not settle with pre-gap progress.
				w.open = false
				w.answer = orcaEntry{}
			}
		} else if !w.started && len(w.prev) == 0 && s.agent.replies == nil {
			// Legacy assistant-only transcripts are usable only after an
			// observed empty baseline, without a shared async reader.
			hasUser := false
			for _, entry := range added {
				hasUser = hasUser || userMessage(entry)
			}
			if !hasUser {
				w.started, w.open = true, true
			}
		}
		// Isolated adapters can rewrite their first user message. Never
		// extend that allowance beyond a known, empty initial baseline.
		w.isolated = w.isolated && w.baselined && len(w.prev) == 0 && !truncated
		w.prev, w.baselined = cur, true
		return snap, delta, added, nil
	}
}

func (w *turnWindow) acknowledge() {
	if w.answer.Kind != "" {
		w.acknowledged = append(w.acknowledged, replyCursor(w.turnID, w.user, w.answer))
		// The background reader uses the normal window even after the
		// foreground widened its read. The user may already be out of view.
		if w.user != "" && w.turnID == "" && transcriptID(w.answer.ID) == "" {
			w.acknowledged = append(w.acknowledged, replyCursor("", "", w.answer))
		}
	}
}

// Drafts are appended by the reader, so emit only the unseen suffix. If the
// cleaned text no longer extends what was shown, start the draft over.
func (w *turnWindow) showDraft(s *Session, chat string, turn *steerTracker) {
	text := cleanOrcaVisualDraft(w.answer.Text)
	if rest, ok := strings.CutPrefix(w.shown, text); ok && strings.TrimSpace(rest) == "" {
		return // at most trailing whitespace was withdrawn
	}
	if !strings.HasPrefix(text, w.shown) {
		s.emitTurn(turn, core.Event{Type: core.EventProgress, PreviewOnly: true, SessionID: chat})
		w.shown = ""
	}
	if text == "" {
		return
	}
	s.emitTurn(turn, core.Event{Type: core.EventText, PreviewOnly: true, Content: text[len(w.shown):], SessionID: chat})
	w.shown = text
}

// Without this boundary the next message would be glued onto the draft,
// e.g. an intermediate NO_REPLY followed by the actual answer.
func (w *turnWindow) endDraft(s *Session, chat string, turn *steerTracker, keep bool) {
	content := ""
	if keep {
		content = cleanOrcaVisuals(w.answer.Text)
	}
	if w.shown != "" || content != "" {
		s.emitTurn(turn, core.Event{Type: core.EventProgress, PreviewOnly: true, Content: content, SessionID: chat})
	}
	w.shown = ""
}

// Keep only the last assistant entry after the last tool. A different user
// closes this turn without replacing its answer. A steer starts a new segment.
func (w *turnWindow) apply(s *Session, chat string, turn *steerTracker, delta string, added []orcaEntry) bool {
	changed := false
	if delta != "" && w.open && w.answer.Kind != "" {
		w.answer.Text += delta
		turn.observeFallbackEntry("assistant")
		w.showDraft(s, chat, turn)
		changed = true
	}
	for _, e := range added {
		id := transcriptID(e.TurnID)
		if userMessage(e) {
			first := !w.started && (w.matches(e) || w.isolated)
			if !first && !turn.takePrompt(strings.TrimSpace(e.Text)) {
				w.open = false
				continue
			}
			if w.answer.Kind != "" {
				w.acknowledge()
			}
			w.endDraft(s, chat, turn, true)
			w.started, w.open, changed = true, true, true
			w.turnID, w.user, w.answer = id, e.Text, orcaEntry{}
			turn.observeFallbackEntry("user")
			continue
		}
		if !w.open {
			continue
		}
		if id != "" {
			if w.turnID != "" && w.turnID != id {
				w.open = false
				continue
			}
			w.turnID = id
		}
		switch {
		case e.Kind == "message" && e.Role == "assistant":
			turn.observeFallbackEntry(e.Role)
			if e.Text != w.answer.Text {
				// A rewrite of the same message replaces its draft.
				rewrite := transcriptID(e.ID) != "" && transcriptID(e.ID) == transcriptID(w.answer.ID)
				w.endDraft(s, chat, turn, !rewrite)
			}
			w.answer, changed = e, true
			w.showDraft(s, chat, turn)
		case e.Kind == "tool":
			// The reader itself ends the draft at a tool call.
			w.answer, w.shown, changed = orcaEntry{}, "", true
			pid := fmt.Sprintf("orca-tool-%d", s.toolSeq.Add(1))
			s.emitTurn(turn, toolStepEvent(pid, e.Name, e.State))
		}
	}
	return changed
}
