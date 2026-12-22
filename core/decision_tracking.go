package core

import (
	"context"
	"log/slog"
)

// DecisionTracker handles a card whose result belongs to a durable operation,
// independently of any foreground chat turn. Only SubmitDecision may mutate
// the remote system. The receipt and source are opaque to the engine.
type DecisionTracker interface {
	LegacyDecisionSource(Decision) string
	SubmitDecision(context.Context, Decision) (receipt string, status MsgKey)
	DecisionStatus(context.Context, Decision) MsgKey
}

// DecisionTracking is replaced as a unit under the store lock. Delivered is
// set before submission, so even an older binary cannot replay the action.
type DecisionTracking struct {
	Source   string `json:"source"`
	Receipt  string `json:"receipt,omitempty"`
	Status   MsgKey `json:"status,omitempty"`
	Shown    MsgKey `json:"shown,omitempty"`
	Finished bool   `json:"finished,omitempty"`
}

func (s *DecisionStore) hasDecisionSource(project, source string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.list {
		if d.Project == project && d.Tracking != nil && d.Tracking.Source == source {
			return true
		}
	}
	return false
}

// Compare against the exact snapshot. A missed disk write before submission
// must not be followed by a business call. After submission a crash without
// a receipt leaves an explicit verification request, never an automatic retry.
func (s *DecisionStore) checkpoint(d *Decision, next DecisionTracking) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.find(d.ID)
	if stored == nil || stored.Tracking != d.Tracking || stored.Delivered != d.Delivered || stored.State != decisionAnswered {
		return false
	}
	stored.Tracking = &next
	stored.Delivered = true
	if err := s.saveLocked(); err != nil {
		stored.Tracking, stored.Delivered = d.Tracking, d.Delivered
		slog.Error("decision: checkpoint failed", "id", d.ID, "error", err)
		return false
	}
	*d = *stored
	return true
}

func (e *Engine) trackedDecision(d *Decision) bool {
	tracker, ok := e.agent.(DecisionTracker)
	var source string
	if d.Tracking == nil {
		if !ok || d.State != decisionAnswered {
			return false
		}
		source = tracker.LegacyDecisionSource(*d)
		if source == "" {
			return false
		}
	}
	done, admitted := e.trackWork(false)
	if !admitted {
		e.decisionInflight.Delete(d.ID)
		return true
	}
	go func() {
		defer done()
		defer e.decisionInflight.Delete(d.ID)
		if !ok || d.SessionKey == "" || d.MessageID == "" {
			slog.Error("decision: tracking target unavailable", "id", d.ID)
			return
		}
		e.advanceDecision(tracker, d, source)
	}()
	return true
}

func (e *Engine) advanceDecision(tracker DecisionTracker, d *Decision, source string) {
	var next DecisionTracking
	if d.Tracking != nil {
		next = *d.Tracking
	} else {
		next.Source = source
	}
	if !d.Delivered {
		next.Status = MsgDecisionUnconfirmed
		if !e.decisions.checkpoint(d, next) {
			return
		}
		next.Receipt, next.Status = tracker.SubmitDecision(e.ctx, *d)
		if !e.decisions.checkpoint(d, next) {
			return
		}
	}
	if next.Status == MsgDecisionAccepted && next.Shown == "" {
		if e.showDecisionStatus(d, next) {
			next = *d.Tracking
		}
	}
	if next.Receipt != "" && !terminalDecisionStatus(next.Status) {
		status := tracker.DecisionStatus(e.ctx, *d)
		if status == "" {
			return
		}
		if status != next.Status {
			next.Status = status
			if !e.decisions.checkpoint(d, next) {
				return
			}
		}
	}
	if next.Shown != next.Status {
		e.showDecisionStatus(d, next)
	}
}

func terminalDecisionStatus(status MsgKey) bool {
	switch status {
	case MsgDecisionCompleted, MsgDecisionCancelled, MsgDecisionFailed, MsgDecisionRejected, MsgDecisionStale:
		return true
	}
	return false
}

// Retrying a failed or interrupted PatchCard always addresses the same
// immutable message. Never send a second message or replay the decision.
func (e *Engine) showDecisionStatus(d *Decision, next DecisionTracking) bool {
	if err := e.patchDecisionCard(d); err != nil {
		slog.Warn("decision: status update pending", "id", d.ID)
		return false
	}
	next.Shown = next.Status
	next.Finished = terminalDecisionStatus(next.Status) || next.Receipt == ""
	return e.decisions.checkpoint(d, next)
}

// A late callback response must never overwrite a newer status patch.
func (e *Engine) decisionCallback(d *Decision) *Card {
	if d.Tracking == nil || d.State != decisionAnswered {
		return buildDecisionCard(d)
	}
	status := d.Tracking.Status
	if status == "" {
		status = MsgDecisionSubmitting
	}
	return &Card{Toast: e.i18n.T(status)}
}

func (e *Engine) decisionView(d *Decision) *Card {
	if d.Tracking == nil || d.State != decisionAnswered {
		return buildDecisionCard(d)
	}
	status := d.Tracking.Status
	if status == "" {
		status = MsgDecisionSubmitting
	}
	color := "blue"
	switch status {
	case MsgDecisionCompleted:
		color = "green"
	case MsgDecisionFailed, MsgDecisionRejected:
		color = "red"
	case MsgDecisionUnconfirmed, MsgDecisionStale, MsgDecisionUnknown:
		color = "orange"
	case MsgDecisionCancelled:
		color = "grey"
	}
	card := NewCard().Title(e.i18n.T(status), color).Markdown("**" + d.Question + "**").Markdown("→ " + d.ChosenLabel()).Build()
	card.Shared = true
	return card
}
