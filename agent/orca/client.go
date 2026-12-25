package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultOrcaHome       = ""
	defaultSenderID       = "feishu-bridge-orca"
	defaultPollIntervalMs = 600
	defaultTurnTimeoutSec = 1800
	defaultWorkPollMs     = 2000
	defaultItemPollMs     = 3000
	defaultReadLimit      = 50
	maxReadLimit          = 100
	defaultWaitSliceSec   = 10
	maxAgentSendArgBytes  = 100 * 1024
	defaultCLITimeout     = 20 * time.Second
)

// execExitError wraps a non-zero exit from the Orca CLI while retaining its
// stdout so commands like `orca agent wait` (which emit structured JSON with
// exit code 2 for timed_out or exit code 1 for unproven/fenced/refused) can
// still decode their JSON payload.
type execExitError struct {
	exitCode int
	stdout   []byte
	err      error
}

func (e *execExitError) Error() string { return e.err.Error() }
func (e *execExitError) Unwrap() error { return e.err }

// resolveDefaultOrcaBin finds the Orca CLI binary when orca_bin is not configured:
//  1. <orcaHome>/.config/orca/cli/bin/orca (falling back to os.UserHomeDir() when orcaHome is empty)
//  2. exec.LookPath("orca")
//  3. "orca"
func resolveDefaultOrcaBin(orcaHome string) string {
	home := strings.TrimSpace(orcaHome)
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home != "" {
		candidate := filepath.Join(home, ".config", "orca", "cli", "bin", "orca")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	if p, err := exec.LookPath("orca"); err == nil && strings.TrimSpace(p) != "" {
		return p
	}
	return "orca"
}

// cliRunner abstracts execution of the official Orca CLI for testability.
type cliRunner interface {
	Run(ctx context.Context, args []string, stdin []byte) ([]byte, error)
}

type execRunner struct {
	bin        string
	home       string
	cliTimeout time.Duration
}

func (r *execRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, error) {
	timeout := r.cliTimeout
	if timeout <= 0 {
		timeout = defaultCLITimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin, args...)
	cmd.Env = buildCleanOrcaEnv(os.Environ(), r.home)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		wrapped := fmt.Errorf("orca %s: %s: %w", strings.Join(args[:min(len(args), 3)], " "), detail, err)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && stdout.Len() > 0 {
			return nil, &execExitError{
				exitCode: exitErr.ExitCode(),
				stdout:   append([]byte(nil), stdout.Bytes()...),
				err:      wrapped,
			}
		}
		return nil, wrapped
	}
	return stdout.Bytes(), nil
}

// buildCleanOrcaEnv strips inherited ORCA_* variables so cc-connect always
// invokes the Orca CLI as the host user rather than inheriting a bot-scoped
// session token. When orcaHome is non-empty it overrides HOME; otherwise the
// process HOME is preserved.
func buildCleanOrcaEnv(base []string, orcaHome string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "ORCA_") {
			continue
		}
		if orcaHome != "" && k == "HOME" {
			continue
		}
		out = append(out, kv)
	}
	if orcaHome != "" {
		out = append(out, "HOME="+orcaHome)
	}
	return out
}

type orcaClient struct {
	runner cliRunner
}

type orcaEnvelope struct {
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func decodeOrcaResult(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("orca: empty JSON response")
	}
	var env orcaEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return fmt.Errorf("orca: decode response: %w", err)
	}
	if env.OK != nil && !*env.OK {
		return fmt.Errorf("orca: %w", extractOrcaError(env.Error))
	}
	payload := env.Result
	if len(payload) == 0 {
		payload = trimmed
	}
	if dst == nil {
		return nil
	}
	if err := json.Unmarshal(payload, dst); err != nil {
		return fmt.Errorf("orca: decode result: %w", err)
	}
	return nil
}

type orcaCLIError struct {
	Code    string
	Message string
}

func (e *orcaCLIError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func extractOrcaError(raw json.RawMessage) error {
	var cliErr orcaCLIError
	if json.Unmarshal(raw, &cliErr) == nil && (cliErr.Code != "" || cliErr.Message != "") {
		return &cliErr
	}
	var msg string
	if json.Unmarshal(raw, &msg) != nil || msg == "" {
		msg = "command returned ok=false"
	}
	return &orcaCLIError{Message: msg}
}

type orcaBotInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Agent string `json:"agent"`
}

type orcaBotsResult struct {
	Bots []orcaBotInfo `json:"bots"`
}

func (c *orcaClient) listBots(ctx context.Context) ([]orcaBotInfo, error) {
	raw, err := c.runner.Run(ctx, []string{"bot", "list", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaBotsResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	return res.Bots, nil
}

type orcaRateLimitWindow struct {
	UsedPercent      float64 `json:"usedPercent"`
	WindowMinutes    int     `json:"windowMinutes"`
	ResetsAt         int64   `json:"resetsAt"`
	ResetDescription string  `json:"resetDescription"`
}

type orcaRateLimitBucket struct {
	Name             string  `json:"name"`
	Group            string  `json:"group"`
	WindowName       string  `json:"windowName"`
	UsedPercent      float64 `json:"usedPercent"`
	WindowMinutes    int     `json:"windowMinutes"`
	ResetsAt         int64   `json:"resetsAt"`
	ResetDescription string  `json:"resetDescription"`
}

type orcaRateLimit struct {
	Provider  string                `json:"provider"`
	Session   *orcaRateLimitWindow  `json:"session"`
	Weekly    *orcaRateLimitWindow  `json:"weekly"`
	Monthly   *orcaRateLimitWindow  `json:"monthly"`
	Buckets   []orcaRateLimitBucket `json:"buckets"`
	UpdatedAt int64                 `json:"updatedAt"`
	Error     string                `json:"error"`
	Status    string                `json:"status"`
}

type orcaAccountListResult struct {
	RateLimits map[string]json.RawMessage `json:"rateLimits"`
}

func (c *orcaClient) accountRateLimits(ctx context.Context) (map[string]orcaRateLimit, error) {
	raw, err := c.runner.Run(ctx, []string{"account", "list", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaAccountListResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	out := make(map[string]orcaRateLimit)
	for key, val := range res.RateLimits {
		trimmed := bytes.TrimSpace(val)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var rl orcaRateLimit
		if err := json.Unmarshal(trimmed, &rl); err != nil {
			continue
		}
		if rl.Provider == "" && rl.Status == "" {
			continue
		}
		out[key] = rl
	}
	return out, nil
}

type orcaChat struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	LastActivityAt int64  `json:"lastActivityAt"`
	LastAsked      string `json:"lastAsked"`
	LastSaid       string `json:"lastSaid"`
	Home           bool   `json:"home"`
	Self           bool   `json:"self"`
	Closed         bool   `json:"closed"`
}

type orcaChatsResult struct {
	Bot   string     `json:"bot"`
	Chats []orcaChat `json:"chats"`
}

func (c *orcaClient) listChats(ctx context.Context, botID string) ([]orcaChat, error) {
	return c.runListChats(ctx, []string{"bot", "chats", "--bot", botID, "--json"})
}

// listAllChats also returns the closed chats of the bot.
func (c *orcaClient) listAllChats(ctx context.Context, botID string) ([]orcaChat, error) {
	return c.runListChats(ctx, []string{"bot", "chats", "--bot", botID, "--all", "--json"})
}

// openChat reopens a closed chat, which keeps its ID and history.
func (c *orcaClient) openChat(ctx context.Context, botID, chatID string) error {
	raw, err := c.runner.Run(ctx, []string{"bot", "chats", "open", chatID, "--bot", botID, "--json"}, nil)
	if err != nil {
		return err
	}
	return decodeOrcaResult(raw, nil)
}

func (c *orcaClient) runListChats(ctx context.Context, args []string) ([]orcaChat, error) {
	raw, err := c.runner.Run(ctx, args, nil)
	if err != nil {
		return nil, err
	}
	var res orcaChatsResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	return res.Chats, nil
}

func (c *orcaClient) findHomeChat(ctx context.Context, botID string) (string, error) {
	chats, err := c.listChats(ctx, botID)
	if err != nil {
		return "", err
	}
	for _, ch := range chats {
		if ch.Home && !ch.Closed && strings.TrimSpace(ch.ID) != "" {
			return ch.ID, nil
		}
	}
	return "", nil
}

type orcaEntry struct {
	ID     json.RawMessage `json:"id,omitempty"`
	TurnID json.RawMessage `json:"turnId,omitempty"`
	Kind   string          `json:"kind"`
	Role   string          `json:"role,omitempty"`
	Text   string          `json:"text,omitempty"`
	Name   string          `json:"name,omitempty"`
	State  string          `json:"state,omitempty"`
}

type orcaReadResult struct {
	OrcaSessionID string      `json:"orcaSessionId"`
	Kind          string      `json:"kind"`
	Agent         string      `json:"agent"`
	Source        string      `json:"source"`
	Entries       []orcaEntry `json:"entries"`
	Limited       bool        `json:"limited"`
	State         string      `json:"state"`
}

func (c *orcaClient) readSession(ctx context.Context, sessionID string, limit int) (*orcaReadResult, error) {
	if limit <= 0 {
		limit = defaultReadLimit
	}
	if limit > maxReadLimit {
		limit = maxReadLimit
	}
	ref := sessionID
	if !strings.HasPrefix(ref, "orca_session_id:") {
		ref = "orca_session_id:" + ref
	}
	raw, err := c.runner.Run(ctx, []string{"agent", "read", ref, "--limit", strconv.Itoa(limit), "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaReadResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	if res.OrcaSessionID != "" && strings.TrimPrefix(res.OrcaSessionID, "orca_session_id:") != strings.TrimPrefix(sessionID, "orca_session_id:") {
		return nil, errors.New("orca: transcript belongs to another chat")
	}
	return &res, nil
}

type sendMessageReq struct {
	BotID      string
	From       string
	Type       string
	Subject    string
	Body       string
	ChatID     string
	ItemNumber int
	Files      []string
}

type agentSendReceipt struct {
	RequestID     string `json:"requestId"`
	Delivery      string `json:"delivery"`
	OrcaSessionID string `json:"orcaSessionId"`
}

type agentSendResult struct {
	Status    string           `json:"status"`
	RequestID string           `json:"requestId"`
	Receipt   agentSendReceipt `json:"receipt"`
}

func (r *agentSendResult) requestID() string {
	if r == nil {
		return ""
	}
	if id := strings.TrimSpace(r.Receipt.RequestID); id != "" {
		return id
	}
	return strings.TrimSpace(r.RequestID)
}

type agentWaitResult struct {
	RequestID     string `json:"requestId"`
	OrcaSessionID string `json:"orcaSessionId"`
	Status        string `json:"status"` // "done", "timed_out", "unproven", "fenced", "refused"
	Turn          string `json:"turn"`   // "own", "shared"
	Outcome       string `json:"outcome"`
	Stage         string `json:"stage"`     // "queued", "submitted", "turn_running"
	BlockedOn     string `json:"blockedOn"` // "permission", "question"
	Reason        string `json:"reason"`
	Message       string `json:"message"`
}

// sendAgentMessage sends a plain user message directly to an Orca chat session
// via `orca agent send`, avoiding the inter-agent mail envelope (`botRequest`
// and `[Reply: orca orchestration reply --id ...]`) injected by `orchestration send`.
func (c *orcaClient) sendAgentMessage(ctx context.Context, chatID, text string) (*agentSendResult, error) {
	return c.sendAgentMessageWithOptions(ctx, chatID, text, false)
}

// steerAgentMessage injects a mid-turn steering message into an active Orca
// chat session via `orca agent send --now --json` and returns the receipt
// (including requestId for tracking via `orca agent wait`).
func (c *orcaClient) steerAgentMessage(ctx context.Context, chatID, text string) (*agentSendResult, error) {
	return c.sendAgentMessageWithOptions(ctx, chatID, text, true)
}

func (c *orcaClient) sendAgentMessageWithOptions(ctx context.Context, chatID, text string, now bool) (*agentSendResult, error) {
	ref := strings.TrimSpace(chatID)
	if ref == "" {
		return nil, errors.New("orca: agent send requires a chat session ID")
	}
	if !strings.HasPrefix(ref, "orca_session_id:") {
		ref = "orca_session_id:" + ref
	}
	// Use `--text=<value>` so messages beginning with `-` are never parsed as flags.
	args := []string{"agent", "send", "--id", ref, "--text=" + text}
	if now {
		args = append(args, "--now")
	}
	args = append(args, "--json")

	raw, err := c.runner.Run(ctx, args, nil)
	if err != nil {
		var exit *execExitError
		if errors.As(err, &exit) {
			var env orcaEnvelope
			if json.Unmarshal(exit.stdout, &env) == nil && env.OK != nil && !*env.OK {
				return nil, extractOrcaError(env.Error)
			}
		}
		return nil, err
	}
	var res agentSendResult
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := decodeOrcaResult(raw, &res); err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(res.Status), "refused") {
			return nil, &orcaCLIError{Code: "refused", Message: "agent send refused"}
		}
	}
	return &res, nil
}

// waitAgentRequest waits up to timeoutSec seconds for the turn handling
// requestID to finish via `orca agent wait <request-id> --timeout <n> --json`.
// Orca exits 0 for "done", 2 for "timed_out", and 1 for "unproven"/"fenced"/
// "refused", emitting structured JSON on stdout in all of those cases.
func (c *orcaClient) waitAgentRequest(ctx context.Context, requestID string, timeoutSec int) (*agentWaitResult, error) {
	id := strings.TrimSpace(requestID)
	if id == "" {
		return nil, errors.New("orca: agent wait requires a request ID")
	}
	if timeoutSec <= 0 {
		timeoutSec = defaultWaitSliceSec
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	args := []string{"agent", "wait", id, "--timeout", strconv.Itoa(timeoutSec), "--json"}
	raw, err := c.runner.Run(ctx, args, nil)
	if err != nil {
		// Decode structured wait JSON even on expected non-zero exit codes
		// (exit 2 = timed_out, exit 1 = unproven/fenced/refused).
		payload := raw
		if len(bytes.TrimSpace(payload)) == 0 {
			var exitErr *execExitError
			if errors.As(err, &exitErr) {
				payload = exitErr.stdout
			}
		}
		if len(bytes.TrimSpace(payload)) > 0 {
			var res agentWaitResult
			if decErr := decodeOrcaResult(payload, &res); decErr == nil && strings.TrimSpace(res.Status) != "" {
				return &res, nil
			}
		}
		return nil, err
	}
	var res agentWaitResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *orcaClient) sendMessage(ctx context.Context, req sendMessageReq) error {
	_, err := c.runner.Run(ctx, messageArgs(req), []byte(req.Body))
	return err
}

func messageArgs(req sendMessageReq) []string {
	msgType := req.Type
	if msgType == "" {
		msgType = "question"
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = "飞书消息"
	}
	args := []string{
		"orchestration", "send",
		"--to", "bot:" + req.BotID,
		"--from", req.From,
		"--type", msgType,
		"--subject", subject,
	}
	if req.ItemNumber > 0 {
		args = append(args, "--item", strconv.Itoa(req.ItemNumber))
		// Orca CLI only accepts --file together with --to bot:<name> --item <n>.
		for _, f := range req.Files {
			if strings.TrimSpace(f) != "" {
				args = append(args, "--file", f)
			}
		}
	} else if strings.TrimSpace(req.ChatID) != "" {
		args = append(args, "--chat", strings.TrimSpace(req.ChatID))
	}
	args = append(args, "--body-file", "-")

	return args
}

// orcaWorkListResult decodes `orca bot work list --bot <id> --json`.
type orcaWorkListResult struct {
	Items      []map[string]any `json:"items"`
	Workers    []map[string]any `json:"workers"`
	BotName    string           `json:"botName"`
	Workspaces []map[string]any `json:"workspaces"`
}

type orcaWorktreeAgent struct {
	OrcaSessionID        string `json:"orcaSessionId"`
	State                string `json:"state"`
	AgentType            string `json:"agentType"`
	TaskTitle            string `json:"taskTitle"`
	DisplayName          string `json:"displayName"`
	ConversationName     string `json:"conversationName"`
	LastAssistantMessage string `json:"lastAssistantMessage"`
	ToolName             string `json:"toolName"`
	ToolInput            string `json:"toolInput"`
	UpdatedAt            int64  `json:"updatedAt"`
}

type orcaWorktree struct {
	WorktreeID     string              `json:"worktreeId"`
	Repo           string              `json:"repo"`
	Path           string              `json:"path"`
	Branch         string              `json:"branch"`
	Bot            string              `json:"bot"`
	BotHome        bool                `json:"botHome"`
	DisplayName    string              `json:"displayName"`
	Status         string              `json:"status"`
	SidebarStatus  string              `json:"sidebarStatus"`
	LastActivityAt int64               `json:"lastActivityAt"`
	Agents         []orcaWorktreeAgent `json:"agents"`
}

type orcaWorktreePSResult struct {
	Worktrees []orcaWorktree `json:"worktrees"`
}

func (c *orcaClient) listWorktrees(ctx context.Context) ([]orcaWorktree, error) {
	raw, err := c.runner.Run(ctx, []string{"worktree", "ps", "--since", "24h", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaWorktreePSResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	return res.Worktrees, nil
}

func (c *orcaClient) listWork(ctx context.Context, botID string) ([]orcaWorkerSnapshot, error) {
	raw, err := c.runner.Run(ctx, []string{"bot", "work", "list", "--bot", botID, "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaWorkListResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	rows := res.Items
	if len(rows) == 0 && len(res.Workers) > 0 {
		rows = res.Workers
	}

	wsNameToID := make(map[string]string, len(res.Workspaces))
	for _, ws := range res.Workspaces {
		name := firstNonEmptyStr(ws, "name", "displayName")
		id := firstNonEmptyStr(ws, "id", "worktreeId")
		if name != "" && id != "" {
			wsNameToID[name] = id
		}
	}

	botName := strings.TrimSpace(res.BotName)
	if botName == "" {
		botName = strings.TrimSpace(botID)
	}

	out := make([]orcaWorkerSnapshot, 0, len(rows))
	hasActive := false
	for _, row := range rows {
		if snap, ok := parseWorkerRow(row); ok {
			if snap.BotName == "" {
				snap.BotName = botName
			}
			if snap.WorktreeID == "" && snap.Workspace != "" {
				if id, ok := wsNameToID[snap.Workspace]; ok {
					snap.WorktreeID = id
				}
			}
			if snap.Active {
				hasActive = true
			}
			out = append(out, snap)
		}
	}

	if hasActive {
		wts, psErr := c.listWorktrees(ctx)
		if psErr != nil {
			slog.Debug("orca: worktree ps enrichment skipped", "bot", botID, "error", psErr)
		} else if len(wts) > 0 {
			enrichWorkerSnapshots(out, wts)
		}
	}
	return out, nil
}

type orcaItemChat struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

type orcaItemReply struct {
	Label       string `json:"label"`
	Recommended bool   `json:"recommended"`
}

type orcaItemDecision struct {
	Question string          `json:"question"`
	Replies  []orcaItemReply `json:"replies"`
}

type orcaItemQuestion struct {
	EventID   string             `json:"eventId"`
	Gist      string             `json:"gist"`
	Text      string             `json:"text"`
	Decisions []orcaItemDecision `json:"decisions"`
}

type itemBot struct {
	BotID string `json:"botId"`
}

type orcaItem struct {
	Owner          itemBot           `json:"owner"`
	Assignee       itemBot           `json:"assignee"`
	LastActivityAt int64             `json:"lastActivityAt"`
	UID            string            `json:"uid"`
	Number         int               `json:"number"`
	Title          string            `json:"title"`
	Description    string            `json:"description"`
	Status         string            `json:"status"`
	Version        int               `json:"version"`
	LastEventID    string            `json:"lastEventId"`
	Chat           *orcaItemChat     `json:"chat"`
	Question       *orcaItemQuestion `json:"question"`
}

type orcaItemListResult struct {
	Items []orcaItem `json:"items"`
}

type orcaItemShowResult struct {
	Item *orcaItem `json:"item"`
}

func (c *orcaClient) listNeedsYouItems(ctx context.Context, botID string) ([]orcaItem, error) {
	raw, err := c.runner.Run(ctx, []string{"bot", "item", "list", "--bot", botID, "--status", "needs-you", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaItemListResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (c *orcaClient) showItem(ctx context.Context, number int) (*orcaItem, error) {
	raw, err := c.runner.Run(ctx, []string{"bot", "item", "show", strconv.Itoa(number), "--json"}, nil)
	if err != nil {
		return nil, err
	}
	var res orcaItemShowResult
	if err := decodeOrcaResult(raw, &res); err != nil {
		return nil, err
	}
	if res.Item == nil {
		return nil, fmt.Errorf("orca: item #%d not found in response", number)
	}
	return res.Item, nil
}
