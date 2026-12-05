package orca

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const defaultWorkerStep = "后台执行中"

// orcaWorkerSnapshot is a normalized view of one Orca background worker
// reported by `orca bot work list --bot <id> --json` and enriched with live
// activity from `orca worktree ps --since 24h --json`.
type orcaWorkerSnapshot struct {
	ID            string
	Description   string
	Status        string // raw normalized lowercase status
	Step          string
	Summary       string
	Elapsed       time.Duration
	Active        bool
	EndStatus     string // "completed", "failed", or "stopped" when !Active
	Workspace     string
	WorktreeID    string
	WorktreePath  string
	OrcaSessionID string
	Branch        string
	Repo          string
	BotName       string
	RawTitle      string
	LastActivity  int64
}

func parseWorkerRow(row map[string]any) (orcaWorkerSnapshot, bool) {
	id := firstNonEmptyStr(row, "dispatchId", "dispatch_id", "workerId", "worker_id", "id", "taskId", "task_id", "uid")
	if id == "" {
		return orcaWorkerSnapshot{}, false
	}

	rawTitle := firstNonEmptyStr(row, "title", "subject", "taskTitle", "description", "spec", "name", "repo")
	desc := rawTitle
	if desc == "" {
		short := id
		if len(short) > 8 {
			short = short[:8]
		}
		desc = "后台任务 " + short
	}

	rawStatus := strings.ToLower(firstNonEmptyStr(row, "status", "state", "taskStatus", "task_status", "outcome", "terminalState"))
	step := firstNonEmptyStr(row, "phase", "step", "currentStep", "current_step", "progress", "lastActivity")
	summary := firstNonEmptyStr(row, "outcomeSummary", "summary", "result", "closeNote", "error", "prUrl", "pr_url")

	elapsed := parseWorkerElapsed(row)
	active, endStatus := classifyWorkerStatus(rawStatus)

	// If PR link is present and summary doesn't already include it, keep it visible.
	if prURL := firstNonEmptyStr(row, "prUrl", "pr_url"); prURL != "" && summary != prURL && !strings.Contains(summary, prURL) {
		if summary == "" {
			summary = prURL
		} else {
			summary = summary + " (" + prURL + ")"
		}
	}

	return orcaWorkerSnapshot{
		ID:            id,
		Description:   oneLineClip(desc, 60),
		Status:        rawStatus,
		Step:          oneLineClip(step, 80),
		Summary:       oneLineClip(summary, 300),
		Elapsed:       elapsed,
		Active:        active,
		EndStatus:     endStatus,
		Workspace:     firstNonEmptyStr(row, "workspace", "workspaceName", "workspace_name"),
		WorktreeID:    firstNonEmptyStr(row, "worktreeId", "worktree_id"),
		WorktreePath:  firstNonEmptyStr(row, "worktreePath", "worktree_path", "path"),
		OrcaSessionID: firstNonEmptyStr(row, "orcaSessionId", "orca_session_id", "conversationId", "conversation_id", "sessionId", "session_id"),
		Branch:        firstNonEmptyStr(row, "branch"),
		Repo:          firstNonEmptyStr(row, "repo"),
		BotName:       firstNonEmptyStr(row, "botName", "bot_name", "bot"),
		RawTitle:      rawTitle,
	}, true
}

// enrichWorkerSnapshots overlays live tool/message activity from
// `orca worktree ps --since 24h --json` onto active worker snapshots.
func enrichWorkerSnapshots(snaps []orcaWorkerSnapshot, worktrees []orcaWorktree) {
	for i := range snaps {
		w := &snaps[i]
		if !w.Active {
			continue
		}
		agent, ok := matchWorkerAgent(*w, worktrees)
		if !ok {
			continue
		}
		if agent.UpdatedAt > 0 {
			w.LastActivity = agent.UpdatedAt
		}
		if liveStep := formatWorkerLiveStep(agent); liveStep != "" {
			w.Step = liveStep
		}
	}
}

func formatWorkerLiveStep(a orcaWorktreeAgent) string {
	if strings.EqualFold(strings.TrimSpace(a.State), "working") && strings.TrimSpace(a.ToolName) != "" {
		return formatWorkerToolStep(a.ToolName, a.ToolInput)
	}
	if msg := formatProgressText(a.LastAssistantMessage); msg != "" {
		return oneLineClip(msg, maxWorkerStepRunes)
	}
	return ""
}

func matchWorkerAgent(w orcaWorkerSnapshot, worktrees []orcaWorktree) (orcaWorktreeAgent, bool) {
	// 1. Exact OrcaSessionID match across all worktrees.
	if w.OrcaSessionID != "" {
		for _, wt := range worktrees {
			for _, a := range wt.Agents {
				if a.OrcaSessionID == w.OrcaSessionID {
					return a, true
				}
			}
		}
	}

	// 2. Exact WorktreeID match.
	if w.WorktreeID != "" {
		for _, wt := range worktrees {
			if wt.WorktreeID == w.WorktreeID {
				return pickWorktreeAgent(w, wt)
			}
		}
	}

	// 3. Exact WorktreePath match.
	if w.WorktreePath != "" {
		cleanPath := filepath.Clean(w.WorktreePath)
		for _, wt := range worktrees {
			if wt.Path != "" && filepath.Clean(wt.Path) == cleanPath {
				return pickWorktreeAgent(w, wt)
			}
		}
	}

	// 4. Workspace name or branch match on non-botHome worktrees (prefer same bot).
	if w.Workspace != "" || w.Branch != "" {
		var best *orcaWorktree
		bestScore := -1
		wantBranch := strings.TrimPrefix(w.Branch, "refs/heads/")
		for i := range worktrees {
			wt := &worktrees[i]
			if wt.BotHome || len(wt.Agents) == 0 {
				continue
			}
			wtBranch := strings.TrimPrefix(wt.Branch, "refs/heads/")
			wtBase := ""
			if wt.Path != "" {
				wtBase = filepath.Base(wt.Path)
			}
			matched := false
			if w.Workspace != "" && (wt.DisplayName == w.Workspace || wtBase == w.Workspace || wtBranch == w.Workspace) {
				matched = true
			}
			if !matched && wantBranch != "" && wtBranch == wantBranch {
				matched = true
			}
			if !matched {
				continue
			}
			score := 0
			if w.BotName != "" && wt.Bot == w.BotName {
				score += 4
			}
			if w.Repo != "" && wt.Repo == w.Repo {
				score += 2
			}
			if strings.EqualFold(wt.Status, "working") || strings.EqualFold(wt.SidebarStatus, "working") {
				score += 1
			}
			if score > bestScore {
				bestScore = score
				best = wt
			}
		}
		if best != nil {
			return pickWorktreeAgent(w, *best)
		}
	}

	// 5. Fallback: match by task title / displayName / conversationName on non-botHome worktrees.
	if w.RawTitle != "" {
		var bestAgent orcaWorktreeAgent
		bestScore := -1
		for _, wt := range worktrees {
			if wt.BotHome {
				continue
			}
			for _, a := range wt.Agents {
				if a.TaskTitle != w.RawTitle && a.DisplayName != w.RawTitle && a.ConversationName != w.RawTitle {
					continue
				}
				score := 0
				if w.BotName != "" && wt.Bot == w.BotName {
					score += 4
				}
				if strings.EqualFold(a.State, "working") {
					score += 2
				}
				if score > bestScore || (score == bestScore && a.UpdatedAt > bestAgent.UpdatedAt) {
					bestScore = score
					bestAgent = a
				}
			}
		}
		if bestScore >= 0 {
			return bestAgent, true
		}
	}

	return orcaWorktreeAgent{}, false
}

func pickWorktreeAgent(w orcaWorkerSnapshot, wt orcaWorktree) (orcaWorktreeAgent, bool) {
	if len(wt.Agents) == 0 {
		return orcaWorktreeAgent{}, false
	}
	if w.OrcaSessionID != "" {
		for _, a := range wt.Agents {
			if a.OrcaSessionID == w.OrcaSessionID {
				return a, true
			}
		}
	}
	bestIdx := -1
	bestScore := -1
	for i, a := range wt.Agents {
		score := 0
		if strings.EqualFold(a.State, "working") {
			score += 4
		}
		if w.RawTitle != "" && (a.TaskTitle == w.RawTitle || a.DisplayName == w.RawTitle || a.ConversationName == w.RawTitle) {
			score += 2
		}
		if strings.TrimSpace(a.ToolName) != "" {
			score += 1
		}
		if bestIdx < 0 || score > bestScore || (score == bestScore && a.UpdatedAt > wt.Agents[bestIdx].UpdatedAt) {
			bestIdx = i
			bestScore = score
		}
	}
	return wt.Agents[bestIdx], true
}

func classifyWorkerStatus(status string) (active bool, endStatus string) {
	switch status {
	case "", "running", "working", "in_progress", "active", "pending", "queued", "starting", "open", "waiting":
		return true, ""
	case "failed", "error", "errored", "timed_out", "timeout":
		return false, "failed"
	case "stopped", "cancelled", "canceled", "killed", "aborted", "closed":
		return false, "stopped"
	default:
		// completed, done, succeeded, finished, merged, etc.
		return false, "completed"
	}
}

func parseWorkerElapsed(row map[string]any) time.Duration {
	if ms, ok := asInt64(row["ageMs"]); ok && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if ms, ok := asInt64(row["durationMs"]); ok && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	for _, key := range []string{"startedAt", "createdAt", "started_at", "created_at"} {
		v, exists := row[key]
		if !exists || v == nil {
			continue
		}
		if ts, ok := asInt64(v); ok && ts > 0 {
			var t time.Time
			if ts > 1e12 {
				t = time.UnixMilli(ts)
			} else {
				t = time.Unix(ts, 0)
			}
			if d := time.Since(t); d > 0 {
				return d
			}
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
				if d := time.Since(t); d > 0 {
					return d
				}
			}
		}
	}
	return 0
}

type trackedWorker struct {
	snap    orcaWorkerSnapshot
	started bool
	ended   bool
}

// workerTracker diffs `orca bot work list` snapshots and emits cc-connect
// EventTask lifecycle events (TaskStarted / TaskProgress / TaskEnded) to drive
// native Feishu background task cards.
type workerTracker struct {
	mu        sync.Mutex
	baselined bool
	workers   map[string]*trackedWorker
	liveCount atomic.Int32
}

func newWorkerTracker() *workerTracker {
	return &workerTracker{
		workers: make(map[string]*trackedWorker),
	}
}

func (wt *workerTracker) RunningCount() int {
	return int(wt.liveCount.Load())
}

// baseline records already-ended workers so session startup never replays
// historical tasks as fresh cards.
func (wt *workerTracker) baseline(ctx context.Context, client *orcaClient, botID string) {
	snaps, err := client.listWork(ctx, botID)
	if err != nil {
		slog.Debug("orca: worker baseline skipped", "bot", botID, "error", err)
		return
	}
	wt.mu.Lock()
	defer wt.mu.Unlock()
	wt.baselined = true
	for _, w := range snaps {
		if !w.Active {
			wt.workers[w.ID] = &trackedWorker{snap: w, ended: true}
		}
	}
}

func (wt *workerTracker) sync(ctx context.Context, client *orcaClient, botID string, emit func(core.Event)) {
	snaps, err := client.listWork(ctx, botID)
	if err != nil {
		slog.Debug("orca: poll workers failed", "bot", botID, "error", err)
		return
	}

	var events []core.Event

	wt.mu.Lock()
	if !wt.baselined {
		wt.baselined = true
		for _, w := range snaps {
			if !w.Active {
				wt.workers[w.ID] = &trackedWorker{snap: w, ended: true}
			}
		}
	}

	seenNow := make(map[string]struct{}, len(snaps))
	bgTrue := true

	for _, w := range snaps {
		if w.Active && w.Step == "" {
			w.Step = defaultWorkerStep
		}
		seenNow[w.ID] = struct{}{}
		cur := wt.workers[w.ID]
		if cur == nil {
			if !w.Active {
				wt.workers[w.ID] = &trackedWorker{snap: w, ended: true}
				continue
			}
			wt.workers[w.ID] = &trackedWorker{snap: w, started: true}
			events = append(events, core.Event{
				Type: core.EventTask,
				Task: &core.TaskEvent{
					Kind:        core.TaskStarted,
					TaskID:      w.ID,
					Description: w.Description,
					Background:  &bgTrue,
					Step:        w.Step,
					StepCommand: true,
					Elapsed:     w.Elapsed,
				},
			})
			continue
		}

		if cur.ended {
			continue
		}

		if !w.Active {
			cur.ended = true
			cur.snap = w
			summary := w.Summary
			if summary == "" {
				summary = defaultWorkerEndSummary(w.EndStatus)
			}
			events = append(events, core.Event{
				Type: core.EventTask,
				Task: &core.TaskEvent{
					Kind:        core.TaskEnded,
					TaskID:      w.ID,
					Description: w.Description,
					Background:  &bgTrue,
					Status:      w.EndStatus,
					Summary:     summary,
					Elapsed:     w.Elapsed,
				},
			})
			continue
		}

		// Still active: emit TaskProgress if step, description or summary changed.
		if w.Step != cur.snap.Step || w.Summary != cur.snap.Summary || w.Description != cur.snap.Description {
			cur.snap = w
			events = append(events, core.Event{
				Type: core.EventTask,
				Task: &core.TaskEvent{
					Kind:        core.TaskProgress,
					TaskID:      w.ID,
					Description: w.Description,
					Background:  &bgTrue,
					Step:        w.Step,
					StepCommand: true,
					Summary:     w.Summary,
					Elapsed:     w.Elapsed,
				},
			})
		}
	}

	// Any previously started worker that vanished from the active listing has ended.
	for id, cur := range wt.workers {
		if cur.ended || !cur.started {
			continue
		}
		if _, ok := seenNow[id]; ok {
			continue
		}
		cur.ended = true
		events = append(events, core.Event{
			Type: core.EventTask,
			Task: &core.TaskEvent{
				Kind:        core.TaskEnded,
				TaskID:      id,
				Description: cur.snap.Description,
				Background:  &bgTrue,
				Status:      "completed",
				Summary:     cur.snap.Summary,
			},
		})
	}

	var live int32
	for _, cur := range wt.workers {
		if cur.started && !cur.ended {
			live++
		}
	}
	wt.liveCount.Store(live)
	wt.mu.Unlock()

	for _, ev := range events {
		emit(ev)
	}
}

func defaultWorkerEndSummary(status string) string {
	switch status {
	case "failed":
		return "后台任务执行失败"
	case "stopped":
		return "后台任务已停止"
	default:
		return ""
	}
}

func firstNonEmptyStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch s := v.(type) {
			case string:
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			case map[string]any:
				// Nested objects such as {"url": "..."} or {"text": "..."}
				if nested := firstNonEmptyStr(s, "text", "title", "url", "name", "id"); nested != "" {
					return nested
				}
			}
		}
	}
	return ""
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case jsonNumber:
		if x, err := n.Int64(); err == nil {
			return x, true
		}
	}
	return 0, false
}

type jsonNumber interface {
	Int64() (int64, error)
}

func oneLineClip(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

func makeWorkerSummaryLine(desc, status string) string {
	if status == "" {
		return desc
	}
	return fmt.Sprintf("%s (%s)", desc, status)
}
