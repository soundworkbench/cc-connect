package orca

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAgentImplementsUsageReporter(t *testing.T) {
	var _ core.UsageReporter = (*Agent)(nil)
}

func TestParseAgyUsageTSV(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 48, 0, 0, time.UTC)
	// Intentionally put Claude/GPT before Gemini and Weekly before Five Hour
	// to verify canonical bucket and window ordering.
	raw := strings.Join([]string{
		"",
		"noise line without tabs",
		"Claude and GPT models\tWeekly Limit Remaining\t100%\t1970-01-01T00:00:00Z",
		"Claude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z",
		"Gemini Models\tWeekly Limit Remaining\t99%\t2026-12-12T23:24:24Z",
		"Gemini Models\tFive Hour Limit Remaining\t97%\t2026-12-06T04:24:24Z",
		"bad\trow\tnot-a-percent\t2026-12-06T04:24:24Z",
	}, "\n")

	bot := orcaBotInfo{
		ID:    "e8b4c37a-28db-4a19-b089-db04d3364f18",
		Name:  "伙伴助理",
		Agent: "antigravity",
	}
	report, err := parseAgyUsageTSV([]byte(raw), now, bot, bot.ID)
	if err != nil {
		t.Fatalf("parseAgyUsageTSV() error: %v", err)
	}

	if report.Provider != "orca" {
		t.Fatalf("Provider = %q, want %q", report.Provider, "orca")
	}
	if report.AccountID != "伙伴助理" {
		t.Fatalf("AccountID = %q, want %q", report.AccountID, "伙伴助理")
	}
	if report.Plan != "Antigravity" {
		t.Fatalf("Plan = %q, want %q", report.Plan, "Antigravity")
	}
	if len(report.Buckets) != 2 {
		t.Fatalf("len(Buckets) = %d, want 2", len(report.Buckets))
	}

	// Bucket 0 must be Gemini Models.
	gemini := report.Buckets[0]
	if gemini.Name != "Gemini Models" {
		t.Fatalf("Buckets[0].Name = %q, want %q", gemini.Name, "Gemini Models")
	}
	if !gemini.Allowed || gemini.LimitReached {
		t.Fatalf("Gemini Allowed=%v LimitReached=%v, want true/false", gemini.Allowed, gemini.LimitReached)
	}
	if len(gemini.Windows) != 2 {
		t.Fatalf("len(Gemini.Windows) = %d, want 2", len(gemini.Windows))
	}
	// Window 0: Five Hour Limit Remaining (97% remaining -> 3% used).
	w5h := gemini.Windows[0]
	if w5h.WindowSeconds != 18000 || w5h.UsedPercent != 3 {
		t.Fatalf("Gemini 5h window = %+v, want WindowSeconds=18000 UsedPercent=3", w5h)
	}
	want5hReset := time.Date(2026, 12, 6, 4, 24, 24, 0, time.UTC)
	if w5h.ResetAtUnix != want5hReset.Unix() {
		t.Fatalf("Gemini 5h ResetAtUnix = %d, want %d", w5h.ResetAtUnix, want5hReset.Unix())
	}
	if wantAfter := int(want5hReset.Sub(now).Seconds()); w5h.ResetAfterSeconds != wantAfter {
		t.Fatalf("Gemini 5h ResetAfterSeconds = %d, want %d", w5h.ResetAfterSeconds, wantAfter)
	}

	// Window 1: Weekly Limit Remaining (99% remaining -> 1% used).
	w7d := gemini.Windows[1]
	if w7d.WindowSeconds != 604800 || w7d.UsedPercent != 1 {
		t.Fatalf("Gemini 7d window = %+v, want WindowSeconds=604800 UsedPercent=1", w7d)
	}
	want7dReset := time.Date(2026, 12, 12, 23, 24, 24, 0, time.UTC)
	if w7d.ResetAtUnix != want7dReset.Unix() {
		t.Fatalf("Gemini 7d ResetAtUnix = %d, want %d", w7d.ResetAtUnix, want7dReset.Unix())
	}

	// Bucket 1: Claude and GPT models with epoch 1970 reset ignored.
	claude := report.Buckets[1]
	if claude.Name != "Claude and GPT models" {
		t.Fatalf("Buckets[1].Name = %q, want %q", claude.Name, "Claude and GPT models")
	}
	if len(claude.Windows) != 2 {
		t.Fatalf("len(Claude.Windows) = %d, want 2", len(claude.Windows))
	}
	for i, w := range claude.Windows {
		if w.UsedPercent != 0 {
			t.Fatalf("Claude window[%d].UsedPercent = %d, want 0", i, w.UsedPercent)
		}
		if w.ResetAtUnix != 0 || w.ResetAfterSeconds != 0 {
			t.Fatalf("Claude window[%d] epoch reset should be ignored, got ResetAtUnix=%d ResetAfterSeconds=%d", i, w.ResetAtUnix, w.ResetAfterSeconds)
		}
	}
	if claude.Windows[0].WindowSeconds != 18000 || claude.Windows[1].WindowSeconds != 604800 {
		t.Fatalf("Claude windows order = [%d, %d], want [18000, 604800]", claude.Windows[0].WindowSeconds, claude.Windows[1].WindowSeconds)
	}
}

func TestParseAgyUsageTSV_ClampingAndEmpty(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 48, 0, 0, time.UTC)
	raw := "Gemini Models\tFive Hour Limit Remaining\t120%\t2026-12-05T20:00:00Z\n" +
		"Gemini Models\tWeekly Limit Remaining\t-10%\t1969-12-31T23:59:59Z\n"
	report, err := parseAgyUsageTSV([]byte(raw), now, orcaBotInfo{Name: "bot", Agent: "antigravity"}, "bot")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	w5h := report.Buckets[0].Windows[0]
	w7d := report.Buckets[0].Windows[1]
	if w5h.UsedPercent != 0 || w5h.ResetAfterSeconds != 0 {
		t.Fatalf("clamped 5h = %+v, want UsedPercent=0 ResetAfterSeconds=0", w5h)
	}
	if w7d.UsedPercent != 100 || w7d.ResetAtUnix != 0 || w7d.ResetAfterSeconds != 0 {
		t.Fatalf("clamped 7d = %+v, want UsedPercent=100 ResetAtUnix=0 ResetAfterSeconds=0", w7d)
	}
	if !report.Buckets[0].LimitReached {
		t.Fatalf("expected LimitReached=true when a window has UsedPercent=100")
	}

	if _, err := parseAgyUsageTSV([]byte("\n\nnot valid\n"), now, orcaBotInfo{}, "bot"); err == nil {
		t.Fatalf("expected error on empty/invalid TSV")
	}
}

func sampleAccountListResult() map[string]any {
	return map[string]any{
		"rateLimits": map[string]any{
			"minimaxCookieConfigured": false,
			"inactiveClaudeAccounts":  []any{},
			"claude": map[string]any{
				"provider": "claude",
				"status":   "unavailable",
				"error":    "No subscription plan — API key billing",
			},
			"codex": map[string]any{
				"provider": "codex",
				"status":   "ok",
				"session": map[string]any{
					"usedPercent":   12,
					"windowMinutes": 300,
					"resetsAt":      time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC).UnixMilli(),
				},
				"weekly": map[string]any{
					"usedPercent":   25,
					"windowMinutes": 10080,
					"resetsAt":      time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC).UnixMilli(),
				},
			},
			"antigravity": map[string]any{
				"provider": "antigravity",
				"status":   "ok",
				"session": map[string]any{
					"usedPercent":   3,
					"windowMinutes": 300,
					"resetsAt":      time.Date(2026, 12, 6, 4, 24, 24, 0, time.UTC).UnixMilli(),
				},
				"weekly": map[string]any{
					"usedPercent":   1,
					"windowMinutes": 10080,
					"resetsAt":      time.Date(2026, 12, 12, 23, 24, 24, 0, time.UTC).UnixMilli(),
				},
				"buckets": []map[string]any{
					{
						"name":          "Claude and GPT models · Weekly",
						"group":         "Claude and GPT models",
						"windowName":    "Weekly Limit Remaining",
						"usedPercent":   0,
						"windowMinutes": 10080,
						"resetsAt":      0,
					},
					{
						"name":          "Claude and GPT models · Five Hour",
						"group":         "Claude and GPT models",
						"windowName":    "Five Hour Limit Remaining",
						"usedPercent":   0,
						"windowMinutes": 300,
						"resetsAt":      0,
					},
					{
						"name":          "Gemini Models · Weekly",
						"group":         "Gemini Models",
						"windowName":    "Weekly Limit Remaining",
						"usedPercent":   1,
						"windowMinutes": 10080,
						"resetsAt":      time.Date(2026, 12, 12, 23, 24, 24, 0, time.UTC).UnixMilli(),
					},
					{
						"name":          "Gemini Models · Five Hour",
						"group":         "Gemini Models",
						"windowName":    "Five Hour Limit Remaining",
						"usedPercent":   3,
						"windowMinutes": 300,
						"resetsAt":      time.Date(2026, 12, 6, 4, 24, 24, 0, time.UTC).UnixMilli(),
					},
				},
			},
		},
	}
}

func TestAgentGetUsage_PrimaryAccountListAndCache(t *testing.T) {
	botListCalls := 0
	accountListCalls := 0
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			if len(args) >= 3 && args[0] == "bot" && args[1] == "list" && args[2] == "--json" {
				botListCalls++
				return mustEnvelope(t, map[string]any{
					"bots": []map[string]any{
						{"id": "e8b4c37a-28db-4a19-b089-db04d3364f18", "name": "伙伴助理", "agent": "antigravity"},
						{"id": "codex-bot-1", "name": "编程助手", "agent": "codex"},
					},
				}), nil
			}
			if len(args) >= 3 && args[0] == "account" && args[1] == "list" && args[2] == "--json" {
				accountListCalls++
				return mustEnvelope(t, sampleAccountListResult()), nil
			}
			return nil, errors.New("unexpected command")
		},
	}

	a := newTestAgent(t, runner, nil)
	fixedNow := time.Date(2026, 12, 5, 23, 48, 0, 0, time.UTC)
	a.nowFunc = func() time.Time { return fixedNow }
	// Must NOT invoke agy CLI when account list succeeds.
	a.usageExecOverride = func(_ context.Context, _ string, _ []string, _ string) ([]byte, error) {
		t.Fatal("agy CLI fallback should not be called when orca account list succeeds")
		return nil, nil
	}

	report, err := a.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage() error: %v", err)
	}
	if report.AccountID != "伙伴助理" || report.Plan != "Antigravity" {
		t.Fatalf("AccountID/Plan = (%q, %q), want (伙伴助理, Antigravity)", report.AccountID, report.Plan)
	}
	if len(report.Buckets) != 2 || report.Buckets[0].Name != "Gemini Models" {
		t.Fatalf("unexpected buckets: %+v", report.Buckets)
	}
	if report.Buckets[0].Windows[0].WindowSeconds != 18000 || report.Buckets[0].Windows[0].UsedPercent != 3 {
		t.Fatalf("unexpected Gemini 5h window: %+v", report.Buckets[0].Windows[0])
	}
	if report.Buckets[0].Windows[1].WindowSeconds != 604800 || report.Buckets[0].Windows[1].UsedPercent != 1 {
		t.Fatalf("unexpected Gemini 7d window: %+v", report.Buckets[0].Windows[1])
	}
	if report.Buckets[1].Windows[0].ResetAtUnix != 0 || report.Buckets[1].Windows[0].ResetAfterSeconds != 0 {
		t.Fatalf("expected zero reset for resetsAt=0, got %+v", report.Buckets[1].Windows[0])
	}

	// Second call within cache TTL reuses bot info cache but fetches fresh account list.
	if _, err := a.GetUsage(context.Background()); err != nil {
		t.Fatalf("second GetUsage() error: %v", err)
	}
	if botListCalls != 1 || accountListCalls != 2 {
		t.Fatalf("calls = (botList=%d, accountList=%d), want (1, 2)", botListCalls, accountListCalls)
	}

	// Codex bot with status="ok" in account list works directly without buckets.
	codexAgent := newTestAgent(t, runner, map[string]any{"bot_id": "编程助手"})
	codexAgent.nowFunc = func() time.Time { return fixedNow }
	codexReport, err := codexAgent.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("codex GetUsage() error: %v", err)
	}
	if codexReport.AccountID != "编程助手" || codexReport.Plan != "Codex" {
		t.Fatalf("codex AccountID/Plan = (%q, %q), want (编程助手, Codex)", codexReport.AccountID, codexReport.Plan)
	}
	if len(codexReport.Buckets) != 1 || len(codexReport.Buckets[0].Windows) != 2 {
		t.Fatalf("unexpected codex buckets: %+v", codexReport.Buckets)
	}
	if codexReport.Buckets[0].Windows[0].UsedPercent != 12 || codexReport.Buckets[0].Windows[1].UsedPercent != 25 {
		t.Fatalf("unexpected codex windows: %+v", codexReport.Buckets[0].Windows)
	}
}

func TestAgentGetUsage_AntigravityFallbackToAgyCLI(t *testing.T) {
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			if len(args) >= 2 && args[0] == "bot" && args[1] == "list" {
				return mustEnvelope(t, map[string]any{
					"bots": []map[string]any{
						{"id": "e8b4c37a-28db-4a19-b089-db04d3364f18", "name": "伙伴助理", "agent": "antigravity"},
					},
				}), nil
			}
			if len(args) >= 2 && args[0] == "account" && args[1] == "list" {
				return nil, errors.New("account list unavailable")
			}
			return nil, errors.New("unexpected command")
		},
	}

	a := newTestAgent(t, runner, map[string]any{
		"orca_home": "/custom/orca/home",
	})
	a.nowFunc = func() time.Time { return time.Date(2026, 12, 5, 23, 48, 0, 0, time.UTC) }

	var gotBin, gotHome string
	var gotArgs []string
	a.usageExecOverride = func(_ context.Context, bin string, args []string, home string) ([]byte, error) {
		gotBin = bin
		gotArgs = append([]string(nil), args...)
		gotHome = home
		return []byte("Gemini Models\tFive Hour Limit Remaining\t97%\t2026-12-06T04:24:24Z\n"), nil
	}

	report, err := a.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage() fallback error: %v", err)
	}
	if gotBin != "agy" || strings.Join(gotArgs, " ") != "-p /usage" || gotHome != "/custom/orca/home" {
		t.Fatalf("exec args = (%q, %v, %q), want (agy, [-p /usage], /custom/orca/home)", gotBin, gotArgs, gotHome)
	}
	if report.AccountID != "伙伴助理" || len(report.Buckets) != 1 || report.Buckets[0].Windows[0].UsedPercent != 3 {
		t.Fatalf("unexpected fallback report: %+v", report)
	}
}

func TestAgentGetUsage_NonAntigravityBot(t *testing.T) {
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			if len(args) >= 2 && args[0] == "bot" && args[1] == "list" {
				return mustEnvelope(t, map[string]any{
					"bots": []map[string]any{
						{"id": "bot-claude-1", "name": "研发助手", "agent": "claude"},
					},
				}), nil
			}
			if len(args) >= 2 && args[0] == "account" && args[1] == "list" {
				return mustEnvelope(t, sampleAccountListResult()), nil
			}
			return nil, errors.New("unexpected command")
		},
	}

	a := newTestAgent(t, runner, map[string]any{
		"bot_id": "研发助手",
	})

	_, err := a.GetUsage(context.Background())
	if err == nil {
		t.Fatal("expected error for unavailable non-antigravity bot")
	}
	var userErr *core.UserMessageError
	if !errors.As(err, &userErr) {
		t.Fatalf("expected *core.UserMessageError, got %T: %v", err, err)
	}
	if userErr.Key != core.MsgUsageBackendUnsupported {
		t.Fatalf("UserMessageError.Key = %q, want %q", userErr.Key, core.MsgUsageBackendUnsupported)
	}
	zh := userErr.Localize(core.LangChinese)
	if !strings.Contains(zh, "研发助手") || !strings.Contains(zh, "claude") {
		t.Fatalf("unexpected zh localization: %q", zh)
	}
	en := userErr.Localize(core.LangEnglish)
	if !strings.Contains(en, "研发助手") || !strings.Contains(en, "claude") {
		t.Fatalf("unexpected en localization: %q", en)
	}

	// With usage_cmd configured, non-antigravity bot should execute usage_cmd.
	aWithCmd := newTestAgent(t, runner, map[string]any{
		"bot_id":    "研发助手",
		"usage_cmd": "/usr/local/bin/custom-usage --tsv",
	})
	var ranBin string
	var ranArgs []string
	aWithCmd.usageExecOverride = func(_ context.Context, bin string, args []string, _ string) ([]byte, error) {
		ranBin = bin
		ranArgs = args
		return []byte("Claude Models\tFive Hour Limit Remaining\t80%\t2026-12-06T04:00:00Z\n"), nil
	}
	report, err := aWithCmd.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage() with usage_cmd error: %v", err)
	}
	if ranBin != "/usr/local/bin/custom-usage" || strings.Join(ranArgs, " ") != "--tsv" {
		t.Fatalf("ran = (%q, %v), want (/usr/local/bin/custom-usage, [--tsv])", ranBin, ranArgs)
	}
	if report.Buckets[0].Windows[0].UsedPercent != 20 {
		t.Fatalf("UsedPercent = %d, want 20", report.Buckets[0].Windows[0].UsedPercent)
	}
}

func TestResolveAgyBin(t *testing.T) {
	makeExec := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Explicit usage_bin found.
	dir := t.TempDir()
	explicit := filepath.Join(dir, "my-agy")
	makeExec(t, explicit)
	a := &Agent{usageBin: explicit}
	got, err := a.resolveAgyBin()
	if err != nil || got != explicit {
		t.Fatalf("explicit resolveAgyBin = (%q, %v), want (%q, nil)", got, err, explicit)
	}

	// 2. Explicit usage_bin missing returns MsgUsageCLIUnavailable.
	aMissing := &Agent{usageBin: filepath.Join(dir, "missing-agy")}
	_, err = aMissing.resolveAgyBin()
	var userErr *core.UserMessageError
	if !errors.As(err, &userErr) || userErr.Key != core.MsgUsageCLIUnavailable {
		t.Fatalf("missing explicit error = %v, want MsgUsageCLIUnavailable", err)
	}

	// 3. Sibling wrapper orca-peipei -> agy-peipei.
	wrapDir := t.TempDir()
	makeExec(t, filepath.Join(wrapDir, "orca-peipei"))
	agyPeipei := filepath.Join(wrapDir, "agy-peipei")
	makeExec(t, agyPeipei)
	aWrap := &Agent{orcaBin: filepath.Join(wrapDir, "orca-peipei")}
	got, err = aWrap.resolveAgyBin()
	if err != nil || got != agyPeipei {
		t.Fatalf("wrapper resolveAgyBin = (%q, %v), want (%q, nil)", got, err, agyPeipei)
	}

	// 4. <orcaHome>/../shim/agy layout.
	root := t.TempDir()
	orcaHome := filepath.Join(root, "home")
	if err := os.MkdirAll(orcaHome, 0o755); err != nil {
		t.Fatal(err)
	}
	shimAgy := filepath.Join(root, "shim", "agy")
	makeExec(t, shimAgy)
	aShim := &Agent{orcaBin: filepath.Join(orcaHome, "bin", "orca"), orcaHome: orcaHome}
	got, err = aShim.resolveAgyBin()
	if err != nil || got != shimAgy {
		t.Fatalf("shim resolveAgyBin = (%q, %v), want (%q, nil)", got, err, shimAgy)
	}
}

type usageTestPlatform struct {
	mu           sync.Mutex
	sentTexts    []string
	repliedCards []*core.Card
}

func (p *usageTestPlatform) Name() string                    { return "feishu" }
func (p *usageTestPlatform) Start(core.MessageHandler) error { return nil }
func (p *usageTestPlatform) Stop() error                     { return nil }
func (p *usageTestPlatform) Send(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sentTexts = append(p.sentTexts, content)
	p.mu.Unlock()
	return nil
}
func (p *usageTestPlatform) Reply(_ context.Context, _ any, content string) error {
	p.mu.Lock()
	p.sentTexts = append(p.sentTexts, content)
	p.mu.Unlock()
	return nil
}

type usageTestCardPlatform struct {
	usageTestPlatform
}

func (p *usageTestCardPlatform) ReplyCard(_ context.Context, _ any, card *core.Card) error {
	p.mu.Lock()
	p.repliedCards = append(p.repliedCards, card)
	p.mu.Unlock()
	return nil
}
func (p *usageTestCardPlatform) SendCard(_ context.Context, _ any, card *core.Card) error {
	p.mu.Lock()
	p.repliedCards = append(p.repliedCards, card)
	p.mu.Unlock()
	return nil
}

func TestEngineCmdUsage_OrcaCardAndText(t *testing.T) {
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			if len(args) >= 2 && args[0] == "bot" && args[1] == "list" {
				return mustEnvelope(t, map[string]any{
					"bots": []map[string]any{
						{"id": "e8b4c37a-28db-4a19-b089-db04d3364f18", "name": "伙伴助理", "agent": "antigravity"},
					},
				}), nil
			}
			if len(args) >= 2 && args[0] == "account" && args[1] == "list" {
				return mustEnvelope(t, sampleAccountListResult()), nil
			}
			return nil, errors.New("unexpected command")
		},
	}

	a := newTestAgent(t, runner, nil)
	a.nowFunc = func() time.Time { return time.Date(2026, 12, 5, 23, 48, 0, 0, time.UTC) }

	// 1. Card-capable platform (Feishu).
	cardPlat := &usageTestCardPlatform{}
	engCard := core.NewEngine("partner", a, []core.Platform{cardPlat}, filepath.Join(t.TempDir(), "sessions.json"), core.LangChinese)
	defer engCard.Stop()

	engCard.ReceiveMessage(cardPlat, &core.Message{
		SessionKey: "feishu:chat1:user1",
		Platform:   "feishu",
		UserID:     "user1",
		Content:    "/usage",
		ReplyCtx:   "ctx-card",
	})

	cardPlat.mu.Lock()
	cards := append([]*core.Card(nil), cardPlat.repliedCards...)
	cardPlat.mu.Unlock()
	if len(cards) != 1 {
		t.Fatalf("expected 1 usage card, got %d (texts=%v)", len(cards), cardPlat.sentTexts)
	}
	rendered := cards[0].RenderText()
	for _, want := range []string{
		"账号：伙伴助理 (Antigravity)",
		"Gemini Models · 5小时限额",
		"剩余：97%",
		"Gemini Models · 7日限额",
		"剩余：99%",
		"Claude and GPT models · 5小时限额",
		"剩余：100%",
		"重置：-",
		"Claude and GPT models · 7日限额",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("card output missing %q:\n%s", want, rendered)
		}
	}
	// Verify Gemini 5h appears before Gemini 7d, and Gemini appears before Claude.
	idxGem5h := strings.Index(rendered, "Gemini Models · 5小时限额")
	idxGem7d := strings.Index(rendered, "Gemini Models · 7日限额")
	idxClaude := strings.Index(rendered, "Claude and GPT models · 5小时限额")
	if !(idxGem5h < idxGem7d && idxGem7d < idxClaude) {
		t.Errorf("unexpected section order (gem5h=%d, gem7d=%d, claude=%d):\n%s", idxGem5h, idxGem7d, idxClaude, rendered)
	}

	// 2. Plain-text platform.
	textPlat := &usageTestPlatform{}
	engText := core.NewEngine("partner-text", a, []core.Platform{textPlat}, filepath.Join(t.TempDir(), "sessions.json"), core.LangChinese)
	defer engText.Stop()

	engText.ReceiveMessage(textPlat, &core.Message{
		SessionKey: "feishu:chat2:user1",
		Platform:   "feishu",
		UserID:     "user1",
		Content:    "/usage",
		ReplyCtx:   "ctx-text",
	})

	textPlat.mu.Lock()
	texts := append([]string(nil), textPlat.sentTexts...)
	textPlat.mu.Unlock()
	if len(texts) != 1 {
		t.Fatalf("expected 1 text reply, got %d", len(texts))
	}
	if !strings.Contains(texts[0], "账号：伙伴助理 (Antigravity)") || !strings.Contains(texts[0], "Gemini Models · 5小时限额") {
		t.Fatalf("unexpected plain-text /usage output:\n%s", texts[0])
	}
}
