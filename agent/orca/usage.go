package orca

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.UsageReporter = (*Agent)(nil)

const (
	botInfoCacheTTL = 5 * time.Minute
	fiveHourSeconds = 5 * 3600
	sevenDaySeconds = 7 * 86400
	oneDaySeconds   = 24 * 3600
)

type cachedBotInfo struct {
	info      orcaBotInfo
	fetchedAt time.Time
}

type usageExecFunc func(ctx context.Context, bin string, args []string, home string) ([]byte, error)

func parseUsageCmdOption(v any) []string {
	switch raw := v.(type) {
	case string:
		return strings.Fields(strings.TrimSpace(raw))
	case []string:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func (a *Agent) now() time.Time {
	if a.nowFunc != nil {
		return a.nowFunc()
	}
	return time.Now()
}

// GetUsage queries quota usage for the Orca bot's backing provider.
//
// Primary source is `orca account list --json` (`result.rateLimits`), which
// works uniformly across host and containerized Orca deployments for all
// supported providers (antigravity, claude, codex, etc.). For antigravity bots,
// `<agyBin> -p /usage` is kept as an automatic fallback when `orca account list`
// does not return an active quota snapshot.
func (a *Agent) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	botInfo, infoErr := a.resolveBotInfo(ctx)

	if len(a.usageCmd) > 0 {
		if infoErr != nil {
			botInfo = orcaBotInfo{ID: a.botID, Name: a.botID}
		}
		out, err := a.execUsage(ctx, a.usageCmd[0], a.usageCmd[1:])
		if err != nil {
			return nil, err
		}
		return parseAgyUsageTSV(out, a.now(), botInfo, a.botID)
	}

	if infoErr != nil {
		return nil, fmt.Errorf("orca: resolve bot metadata: %w", infoErr)
	}

	engine := strings.TrimSpace(botInfo.Agent)

	// 1. Primary path: query `orca account list --json` via orcaClient.
	rateLimits, rlErr := a.client().accountRateLimits(ctx)
	if rlErr == nil {
		if rl, ok := findRateLimitForEngine(rateLimits, engine); ok {
			if strings.EqualFold(strings.TrimSpace(rl.Status), "ok") {
				report, err := buildUsageReportFromRateLimit(rl, a.now(), botInfo, a.botID)
				if err == nil {
					return report, nil
				}
				slog.Debug("orca usage: rateLimit payload incomplete, checking fallback", "bot", a.botID, "engine", engine, "error", err)
			} else if rl.Error != "" {
				slog.Debug("orca usage: account rateLimit unavailable", "bot", a.botID, "engine", engine, "status", rl.Status, "detail", rl.Error)
			}
		}
	} else {
		slog.Debug("orca usage: account list failed, checking fallback", "bot", a.botID, "engine", engine, "error", rlErr)
	}

	// 2. Fallback for antigravity bots: run `agy -p /usage`.
	if strings.EqualFold(engine, "antigravity") {
		return a.getAntigravityCLIUsage(ctx, botInfo)
	}

	// 3. Non-antigravity bot without active rate limit in Orca.
	botLabel := strings.TrimSpace(botInfo.Name)
	if botLabel == "" {
		botLabel = a.botID
	}
	if engine == "" {
		engine = "unknown"
	}
	return nil, &core.UserMessageError{
		Key:  core.MsgUsageBackendUnsupported,
		Args: []any{botLabel, engine},
	}
}

func (a *Agent) getAntigravityCLIUsage(ctx context.Context, botInfo orcaBotInfo) (*core.UsageReport, error) {
	bin := a.usageBin
	if a.usageExecOverride == nil {
		resolved, err := a.resolveAgyBin()
		if err != nil {
			return nil, err
		}
		bin = resolved
	} else if bin == "" {
		bin = "agy"
	}

	out, err := a.execUsage(ctx, bin, []string{"-p", "/usage"})
	if err != nil {
		return nil, err
	}
	return parseAgyUsageTSV(out, a.now(), botInfo, a.botID)
}

func normalizeProviderKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

func findRateLimitForEngine(rateLimits map[string]orcaRateLimit, engine string) (orcaRateLimit, bool) {
	target := normalizeProviderKey(engine)
	if target == "" {
		return orcaRateLimit{}, false
	}
	for key, rl := range rateLimits {
		if normalizeProviderKey(rl.Provider) == target || normalizeProviderKey(key) == target {
			return rl, true
		}
	}
	// Handle aliases such as "opencode" -> "opencodeGo"/"opencode-go".
	if target == "opencode" {
		for key, rl := range rateLimits {
			if normalizeProviderKey(rl.Provider) == "opencodego" || normalizeProviderKey(key) == "opencodego" {
				return rl, true
			}
		}
	}
	return orcaRateLimit{}, false
}

func buildUsageReportFromRateLimit(rl orcaRateLimit, now time.Time, botInfo orcaBotInfo, fallbackBotID string) (*core.UsageReport, error) {
	type bucketAcc struct {
		name    string
		windows []core.UsageWindow
	}
	bucketsByKey := make(map[string]*bucketAcc)
	var bucketOrder []string

	addWindow := func(groupName string, win core.UsageWindow) {
		groupName = strings.TrimSpace(groupName)
		if groupName == "" {
			groupName = "Usage"
		}
		key := strings.ToLower(groupName)
		acc, exists := bucketsByKey[key]
		if !exists {
			acc = &bucketAcc{name: groupName}
			bucketsByKey[key] = acc
			bucketOrder = append(bucketOrder, key)
		}
		acc.windows = append(acc.windows, win)
	}

	if len(rl.Buckets) > 0 {
		for _, b := range rl.Buckets {
			group := strings.TrimSpace(b.Group)
			if group == "" {
				group = strings.TrimSpace(b.Name)
			}
			winName := strings.TrimSpace(b.WindowName)
			if winName == "" {
				winName = strings.TrimSpace(b.Name)
			}
			winSec := b.WindowMinutes * 60
			if winSec <= 0 {
				winSec = inferUsageWindowSeconds(winName)
			}
			resetUnix, resetAfter := parseResetEpoch(b.ResetsAt, now)
			addWindow(group, core.UsageWindow{
				Name:              winName,
				UsedPercent:       clampPercent(int(math.Round(b.UsedPercent))),
				WindowSeconds:     winSec,
				ResetAtUnix:       resetUnix,
				ResetAfterSeconds: resetAfter,
			})
		}
	} else {
		if rl.Session != nil {
			winSec := rl.Session.WindowMinutes * 60
			if winSec <= 0 {
				winSec = fiveHourSeconds
			}
			resetUnix, resetAfter := parseResetEpoch(rl.Session.ResetsAt, now)
			addWindow("Usage", core.UsageWindow{
				Name:              "Session",
				UsedPercent:       clampPercent(int(math.Round(rl.Session.UsedPercent))),
				WindowSeconds:     winSec,
				ResetAtUnix:       resetUnix,
				ResetAfterSeconds: resetAfter,
			})
		}
		if rl.Weekly != nil {
			winSec := rl.Weekly.WindowMinutes * 60
			if winSec <= 0 {
				winSec = sevenDaySeconds
			}
			resetUnix, resetAfter := parseResetEpoch(rl.Weekly.ResetsAt, now)
			addWindow("Usage", core.UsageWindow{
				Name:              "Weekly",
				UsedPercent:       clampPercent(int(math.Round(rl.Weekly.UsedPercent))),
				WindowSeconds:     winSec,
				ResetAtUnix:       resetUnix,
				ResetAfterSeconds: resetAfter,
			})
		}
		if rl.Monthly != nil {
			winSec := rl.Monthly.WindowMinutes * 60
			resetUnix, resetAfter := parseResetEpoch(rl.Monthly.ResetsAt, now)
			addWindow("Usage", core.UsageWindow{
				Name:              "Monthly",
				UsedPercent:       clampPercent(int(math.Round(rl.Monthly.UsedPercent))),
				WindowSeconds:     winSec,
				ResetAtUnix:       resetUnix,
				ResetAfterSeconds: resetAfter,
			})
		}
	}

	if len(bucketOrder) == 0 {
		return nil, errors.New("orca: no usage windows in rateLimit snapshot")
	}

	sort.SliceStable(bucketOrder, func(i, j int) bool {
		return bucketSortRank(bucketsByKey[bucketOrder[i]].name) < bucketSortRank(bucketsByKey[bucketOrder[j]].name)
	})

	buckets := make([]core.UsageBucket, 0, len(bucketOrder))
	for _, key := range bucketOrder {
		acc := bucketsByKey[key]
		sortUsageWindows(acc.windows)
		buckets = append(buckets, finalizeUsageBucket(acc.name, acc.windows))
	}

	return &core.UsageReport{
		Provider:  "orca",
		AccountID: resolveUsageAccountID(botInfo, fallbackBotID),
		Plan:      formatUsagePlan(botInfo.Agent, rl.Provider),
		Buckets:   buckets,
	}, nil
}

func (a *Agent) resolveBotInfo(ctx context.Context) (orcaBotInfo, error) {
	now := a.now()
	a.mu.Lock()
	if a.botInfoCache != nil && now.Sub(a.botInfoCache.fetchedAt) < botInfoCacheTTL {
		info := a.botInfoCache.info
		a.mu.Unlock()
		return info, nil
	}
	a.mu.Unlock()

	bots, err := a.client().listBots(ctx)
	if err != nil {
		return orcaBotInfo{}, err
	}

	info, ok := matchBotInfo(bots, a.botID)
	if !ok {
		return orcaBotInfo{}, fmt.Errorf("bot %q not found in orca bot list", a.botID)
	}

	a.mu.Lock()
	a.botInfoCache = &cachedBotInfo{info: info, fetchedAt: now}
	a.mu.Unlock()
	return info, nil
}

func matchBotInfo(bots []orcaBotInfo, target string) (orcaBotInfo, bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return orcaBotInfo{}, false
	}
	for _, b := range bots {
		if strings.TrimSpace(b.ID) == target || strings.TrimSpace(b.Name) == target {
			return b, true
		}
	}
	for _, b := range bots {
		if strings.EqualFold(strings.TrimSpace(b.ID), target) || strings.EqualFold(strings.TrimSpace(b.Name), target) {
			return b, true
		}
	}
	return orcaBotInfo{}, false
}

func (a *Agent) resolveAgyBin() (string, error) {
	if a.usageBin != "" {
		if path, ok := lookupExecutable(a.usageBin); ok {
			return path, nil
		}
		return "", &core.UserMessageError{
			Key:  core.MsgUsageCLIUnavailable,
			Args: []any{a.usageBin},
		}
	}

	// 1. Check sibling agy wrapper next to orca_bin (e.g. orca-peipei -> agy-peipei or agy).
	if a.orcaBin != "" && strings.ContainsRune(a.orcaBin, os.PathSeparator) {
		dir := filepath.Dir(a.orcaBin)
		base := filepath.Base(a.orcaBin)
		if strings.HasPrefix(base, "orca-") {
			candidate := filepath.Join(dir, "agy-"+strings.TrimPrefix(base, "orca-"))
			if isExecutableFile(candidate) {
				return candidate, nil
			}
		}
		if candidate := filepath.Join(dir, "agy"); isExecutableFile(candidate) {
			return candidate, nil
		}
	}

	// 2. Check <orcaHome>/../shim/agy (standard Orca butler host layout).
	if a.orcaHome != "" {
		candidate := filepath.Join(a.orcaHome, "..", "shim", "agy")
		if isExecutableFile(candidate) {
			return filepath.Clean(candidate), nil
		}
	}

	// 3. Fall back to PATH lookup.
	if path, err := exec.LookPath("agy"); err == nil {
		return path, nil
	}

	return "", &core.UserMessageError{
		Key:  core.MsgUsageCLIUnavailable,
		Args: []any{"agy"},
	}
}

func lookupExecutable(name string) (string, bool) {
	if strings.ContainsRune(name, os.PathSeparator) {
		if isExecutableFile(name) {
			return name, true
		}
		return "", false
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", false
	}
	return path, true
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func (a *Agent) execUsage(ctx context.Context, bin string, args []string) ([]byte, error) {
	if a.usageExecOverride != nil {
		return a.usageExecOverride(ctx, bin, args, a.orcaHome)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = buildCleanOrcaEnv(os.Environ(), a.orcaHome)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("orca usage command %s: %s: %w", filepath.Base(bin), detail, err)
	}
	return stdout.Bytes(), nil
}

func parseAgyUsageTSV(raw []byte, now time.Time, botInfo orcaBotInfo, fallbackBotID string) (*core.UsageReport, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	type bucketAcc struct {
		name    string
		windows []core.UsageWindow
	}
	bucketsByKey := make(map[string]*bucketAcc)
	var bucketOrder []string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 3 {
			continue
		}
		bucketName := strings.TrimSpace(cols[0])
		windowName := strings.TrimSpace(cols[1])
		pctStr := strings.TrimSpace(cols[2])
		if bucketName == "" || windowName == "" || pctStr == "" {
			continue
		}

		pctVal, ok := parsePercentValue(pctStr)
		if !ok {
			continue
		}
		pctVal = clampPercent(pctVal)

		// Column 2 from `agy -p /usage` is Remaining percent (e.g. "99%").
		// core.UsageWindow.UsedPercent expects Used percent (100 - remaining).
		usedPercent := 100 - pctVal
		lowerWin := strings.ToLower(windowName)
		if strings.Contains(lowerWin, "used") && !strings.Contains(lowerWin, "remaining") {
			usedPercent = pctVal
		}
		usedPercent = clampPercent(usedPercent)

		var resetAtUnix int64
		var resetAfterSeconds int
		if len(cols) >= 4 {
			resetAtUnix, resetAfterSeconds = parseUsageResetTimestamp(cols[3], now)
		}

		win := core.UsageWindow{
			Name:              windowName,
			UsedPercent:       usedPercent,
			WindowSeconds:     inferUsageWindowSeconds(windowName),
			ResetAtUnix:       resetAtUnix,
			ResetAfterSeconds: resetAfterSeconds,
		}

		key := strings.ToLower(bucketName)
		acc, exists := bucketsByKey[key]
		if !exists {
			acc = &bucketAcc{name: bucketName}
			bucketsByKey[key] = acc
			bucketOrder = append(bucketOrder, key)
		}
		acc.windows = append(acc.windows, win)
	}

	if len(bucketOrder) == 0 {
		return nil, errors.New("orca: no usage quota data found in output")
	}

	// Place Gemini Models bucket first so selectUsageWindows & reply footer pick it as primary.
	sort.SliceStable(bucketOrder, func(i, j int) bool {
		return bucketSortRank(bucketsByKey[bucketOrder[i]].name) < bucketSortRank(bucketsByKey[bucketOrder[j]].name)
	})

	buckets := make([]core.UsageBucket, 0, len(bucketOrder))
	for _, key := range bucketOrder {
		acc := bucketsByKey[key]
		sortUsageWindows(acc.windows)
		buckets = append(buckets, finalizeUsageBucket(acc.name, acc.windows))
	}

	return &core.UsageReport{
		Provider:  "orca",
		AccountID: resolveUsageAccountID(botInfo, fallbackBotID),
		Plan:      formatUsagePlan(botInfo.Agent, ""),
		Buckets:   buckets,
	}, nil
}

func sortUsageWindows(windows []core.UsageWindow) {
	// Order 5h window before 7d window (shorter known windows first).
	sort.SliceStable(windows, func(i, j int) bool {
		wi, wj := windows[i].WindowSeconds, windows[j].WindowSeconds
		if wi == wj {
			return false
		}
		if wi == 0 {
			return false
		}
		if wj == 0 {
			return true
		}
		return wi < wj
	})
}

func finalizeUsageBucket(name string, windows []core.UsageWindow) core.UsageBucket {
	limitReached := false
	allowed := false
	for _, w := range windows {
		if w.UsedPercent >= 100 {
			limitReached = true
		} else {
			allowed = true
		}
	}
	return core.UsageBucket{
		Name:         name,
		Allowed:      allowed,
		LimitReached: limitReached,
		Windows:      windows,
	}
}

func resolveUsageAccountID(botInfo orcaBotInfo, fallbackBotID string) string {
	if name := strings.TrimSpace(botInfo.Name); name != "" {
		return name
	}
	if id := strings.TrimSpace(fallbackBotID); id != "" {
		return id
	}
	return "Antigravity"
}

func formatUsagePlan(botAgent, provider string) string {
	engine := strings.TrimSpace(botAgent)
	if engine == "" {
		engine = strings.TrimSpace(provider)
	}
	switch strings.ToLower(engine) {
	case "antigravity":
		return "Antigravity"
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		return engine
	}
}

func bucketSortRank(name string) int {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "gemini models" || strings.HasPrefix(lower, "gemini") {
		return 0
	}
	return 1
}

func parsePercentValue(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "%")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int(math.Round(f)), true
}

func clampPercent(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func parseResetEpoch(raw int64, now time.Time) (int64, int) {
	if raw <= 0 {
		return 0, 0
	}
	sec := raw
	if raw > 1_000_000_000_000 {
		sec = raw / 1000
	}
	if sec <= 0 {
		return 0, 0
	}
	t := time.Unix(sec, 0).UTC()
	resetAfter := int(math.Round(t.Sub(now).Seconds()))
	if resetAfter < 0 {
		resetAfter = 0
	}
	return sec, resetAfter
}

func parseUsageResetTimestamp(raw string, now time.Time) (int64, int) {
	ts := strings.TrimSpace(raw)
	if ts == "" {
		return 0, 0
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return 0, 0
		}
	}
	// Treat Unix epoch (1970-01-01T00:00:00Z) and non-positive timestamps as unset.
	if t.Unix() <= 0 {
		return 0, 0
	}
	resetAfter := int(math.Round(t.Sub(now).Seconds()))
	if resetAfter < 0 {
		resetAfter = 0
	}
	return t.Unix(), resetAfter
}

func inferUsageWindowSeconds(windowName string) int {
	lower := strings.ToLower(strings.TrimSpace(windowName))
	switch {
	case strings.Contains(lower, "five hour"), strings.Contains(lower, "5 hour"), strings.Contains(lower, "5-hour"), strings.Contains(lower, "5h"):
		return fiveHourSeconds
	case strings.Contains(lower, "weekly"), strings.Contains(lower, "7 day"), strings.Contains(lower, "7-day"), strings.Contains(lower, "7d"), strings.Contains(lower, "week"):
		return sevenDaySeconds
	case strings.Contains(lower, "daily"), strings.Contains(lower, "24 hour"), strings.Contains(lower, "24h"), strings.Contains(lower, "1 day"):
		return oneDaySeconds
	default:
		return 0
	}
}
