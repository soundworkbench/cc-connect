package orca

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestListWorkEnrichesActiveWorkersFromWorktreePS(t *testing.T) {
	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(2, len(args))], " ")
			switch cmd {
			case "bot work":
				return mustEnvelope(t, map[string]any{
					"botName": "伙伴助理",
					"items": []map[string]any{
						{
							"id":         "row-1",
							"dispatchId": "ctx_tool",
							"title":      "修复飞书任务卡进度",
							"state":      "running",
							"workspace":  "fix-task-card",
							"ageMs":      120000,
						},
						{
							"id":         "row-2",
							"dispatchId": "ctx_msg",
							"title":      "重构插件配置加载逻辑",
							"state":      "working",
							"workspace":  "refactor-cfg",
							"ageMs":      60000,
						},
						{
							"id":         "row-3",
							"dispatchId": "ctx_fallback",
							"title":      "尚未匹配到工作树的任务",
							"state":      "running",
							"ageMs":      30000,
						},
						{
							"id":         "row-4",
							"dispatchId": "ctx_done",
							"title":      "已完成的历史任务",
							"state":      "completed",
							"workspace":  "done-ws",
							"ageMs":      500000,
						},
					},
					"workspaces": []map[string]any{
						{"id": "repo::/ws/fix-task-card", "name": "fix-task-card", "agent": "working"},
						{"id": "repo::/ws/refactor-cfg", "name": "refactor-cfg", "agent": "working"},
					},
				}), nil
			case "worktree ps":
				return mustEnvelope(t, map[string]any{
					"worktrees": []map[string]any{
						{
							"worktreeId":  "folder:bot-home",
							"bot":         "伙伴助理",
							"botHome":     true,
							"displayName": "伙伴助理",
							"status":      "working",
							"agents": []map[string]any{
								{
									"orcaSessionId":        "sess-home",
									"state":                "working",
									"toolName":             "execute",
									"toolInput":            "should-not-leak",
									"lastAssistantMessage": "bot home message",
									"updatedAt":            9999999999,
								},
							},
						},
						{
							"worktreeId":  "repo::/ws/fix-task-card",
							"repo":        "cc-connect",
							"path":        "/ws/fix-task-card",
							"branch":      "refs/heads/fix-task-card",
							"bot":         "伙伴助理",
							"botHome":     false,
							"displayName": "fix-task-card",
							"status":      "working",
							"agents": []map[string]any{
								{
									"orcaSessionId":        "sess-tool",
									"state":                "working",
									"toolName":             "execute",
									"toolInput":            "go test -race ./agent/orca/...",
									"lastAssistantMessage": "正在跑单测",
									"updatedAt":            1796480775639,
								},
							},
						},
						{
							"worktreeId":  "repo::/ws/refactor-cfg",
							"repo":        "cc-connect",
							"path":        "/ws/refactor-cfg",
							"branch":      "refs/heads/refactor-cfg",
							"bot":         "伙伴助理",
							"botHome":     false,
							"displayName": "refactor-cfg",
							"status":      "working",
							"agents": []map[string]any{
								{
									"orcaSessionId":        "sess-msg",
									"state":                "working",
									"toolName":             "",
									"toolInput":            "",
									"lastAssistantMessage": "已完成核心配置解析器改造，接下来补充边界用例并执行全量测试验证回归情况是否全部通过。",
									"updatedAt":            1796480775640,
								},
							},
						},
					},
				}), nil
			}
			return nil, fmt.Errorf("unexpected cmd: %v", args)
		},
	}

	client := &orcaClient{runner: runner}
	snaps, err := client.listWork(context.Background(), "伙伴助理")
	if err != nil {
		t.Fatalf("listWork error: %v", err)
	}
	if len(snaps) != 4 {
		t.Fatalf("len(snaps) = %d, want 4", len(snaps))
	}

	// Worker 1: matched toolName + toolInput
	if snaps[0].ID != "ctx_tool" {
		t.Fatalf("snaps[0].ID = %q", snaps[0].ID)
	}
	if !strings.HasPrefix(snaps[0].Step, "执行命令：go test -race") {
		t.Fatalf("snaps[0].Step = %q, want prefix %q", snaps[0].Step, "执行命令：go test -race")
	}

	// Worker 2: matched lastAssistantMessage, clipped to <= maxWorkerStepRunes + ellipsis
	if snaps[1].ID != "ctx_msg" {
		t.Fatalf("snaps[1].ID = %q", snaps[1].ID)
	}
	if !strings.HasPrefix(snaps[1].Step, "已完成核心配置解析器改造") {
		t.Fatalf("snaps[1].Step = %q, want assistant message summary", snaps[1].Step)
	}
	if got := len([]rune(snaps[1].Step)); got > maxWorkerStepRunes+1 {
		t.Fatalf("snaps[1].Step too long: %d runes (%q)", got, snaps[1].Step)
	}

	// Worker 3: unmatched active worker stays empty in snapshot (defaulted in workerTracker.sync)
	if snaps[2].ID != "ctx_fallback" || snaps[2].Step != "" {
		t.Fatalf("snaps[2] = %+v, want empty Step before tracker fallback", snaps[2])
	}

	// Worker 4: inactive worker not enriched
	if snaps[3].Active {
		t.Fatalf("snaps[3].Active = true, want false")
	}
}

func TestListWorkSkipsWorktreePSWhenNoActiveWorkersAndHandlesPSFailure(t *testing.T) {
	t.Run("no active workers skips worktree ps", func(t *testing.T) {
		psCalls := 0
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				if args[0] == "worktree" {
					psCalls++
					return nil, errors.New("should not be called")
				}
				return mustEnvelope(t, map[string]any{
					"botName": "伙伴助理",
					"items": []map[string]any{
						{"dispatchId": "ctx_done", "title": "旧任务", "state": "completed"},
					},
				}), nil
			},
		}
		client := &orcaClient{runner: runner}
		snaps, err := client.listWork(context.Background(), "伙伴助理")
		if err != nil {
			t.Fatalf("listWork error: %v", err)
		}
		if len(snaps) != 1 || psCalls != 0 {
			t.Fatalf("len(snaps)=%d psCalls=%d, want 1 and 0", len(snaps), psCalls)
		}
	})

	t.Run("worktree ps failure is non-fatal", func(t *testing.T) {
		runner := &mockRunner{
			handler: func(args []string, _ []byte) ([]byte, error) {
				if args[0] == "worktree" {
					return nil, errors.New("worktree ps temporary error")
				}
				return mustEnvelope(t, map[string]any{
					"botName": "伙伴助理",
					"items": []map[string]any{
						{"dispatchId": "ctx_live", "title": "构建服务", "state": "running", "ageMs": 5000},
					},
				}), nil
			},
		}
		client := &orcaClient{runner: runner}
		snaps, err := client.listWork(context.Background(), "伙伴助理")
		if err != nil {
			t.Fatalf("listWork should succeed when worktree ps fails: %v", err)
		}
		if len(snaps) != 1 || !snaps[0].Active {
			t.Fatalf("unexpected snaps: %+v", snaps)
		}
	})
}

func TestWorkerTrackerEmitsStepCommandAndLiveStepUpdates(t *testing.T) {
	var mu sync.Mutex
	poll := 0

	runner := &mockRunner{
		handler: func(args []string, _ []byte) ([]byte, error) {
			cmd := strings.Join(args[:min(2, len(args))], " ")
			mu.Lock()
			p := poll
			mu.Unlock()
			switch cmd {
			case "bot work":
				mu.Lock()
				poll++
				p = poll
				mu.Unlock()
				switch p {
				case 1:
					// Active worker with no worktree ps match yet -> fallback "后台执行中"
					return mustEnvelope(t, map[string]any{
						"botName": "伙伴助理",
						"items": []map[string]any{
							{"dispatchId": "wk-live", "title": "开发新特性", "state": "running", "workspace": "feat-x", "ageMs": 5000},
						},
					}), nil
				case 2:
					// Still no match -> same fallback step, should NOT emit duplicate TaskProgress
					return mustEnvelope(t, map[string]any{
						"botName": "伙伴助理",
						"items": []map[string]any{
							{"dispatchId": "wk-live", "title": "开发新特性", "state": "running", "workspace": "feat-x", "ageMs": 15000},
						},
					}), nil
				case 3:
					// Matched with edit_file tool -> emits TaskProgress with StepCommand=true
					return mustEnvelope(t, map[string]any{
						"botName": "伙伴助理",
						"items": []map[string]any{
							{"dispatchId": "wk-live", "title": "开发新特性", "state": "running", "workspace": "feat-x", "ageMs": 60000},
						},
					}), nil
				default:
					// Matched with lastAssistantMessage -> emits TaskProgress with StepCommand=true
					return mustEnvelope(t, map[string]any{
						"botName": "伙伴助理",
						"items": []map[string]any{
							{"dispatchId": "wk-live", "title": "开发新特性", "state": "running", "workspace": "feat-x", "ageMs": 120000},
						},
					}), nil
				}
			case "worktree ps":
				switch p {
				case 1, 2:
					return mustEnvelope(t, map[string]any{"worktrees": []any{}}), nil
				case 3:
					return mustEnvelope(t, map[string]any{
						"worktrees": []map[string]any{
							{
								"worktreeId":  "repo::/ws/feat-x",
								"displayName": "feat-x",
								"bot":         "伙伴助理",
								"status":      "working",
								"agents": []map[string]any{
									{
										"orcaSessionId": "sess-x",
										"state":         "working",
										"toolName":      "edit_file",
										"toolInput":     "agent/orca/workers.go",
										"updatedAt":     1001,
									},
								},
							},
						},
					}), nil
				default:
					return mustEnvelope(t, map[string]any{
						"worktrees": []map[string]any{
							{
								"worktreeId":  "repo::/ws/feat-x",
								"displayName": "feat-x",
								"bot":         "伙伴助理",
								"status":      "working",
								"agents": []map[string]any{
									{
										"orcaSessionId":        "sess-x",
										"state":                "working",
										"toolName":             "",
										"lastAssistantMessage": "单测已全部通过，正在准备提交代码",
										"updatedAt":            1002,
									},
								},
							},
						},
					}), nil
				}
			}
			return nil, fmt.Errorf("unexpected cmd: %v", args)
		},
	}

	client := &orcaClient{runner: runner}
	wt := newWorkerTracker()
	var got []*core.TaskEvent
	emit := func(ev core.Event) {
		if ev.Type == core.EventTask && ev.Task != nil {
			got = append(got, ev.Task)
		}
	}

	for i := 0; i < 4; i++ {
		snaps, err := client.listWork(context.Background(), "伙伴助理")
		if err != nil {
			t.Fatal(err)
		}
		wt.apply(snaps, emit)
	}

	if len(got) != 3 {
		t.Fatalf("got %d task events, want 3 (no duplicate on unchanged fallback): %+v", len(got), got)
	}
	if got[0].Kind != core.TaskStarted || got[0].Step != defaultWorkerStep || !got[0].StepCommand {
		t.Fatalf("event[0] = %+v, want TaskStarted with Step=%q StepCommand=true", got[0], defaultWorkerStep)
	}
	if got[1].Kind != core.TaskProgress || got[1].Step != "修改文件：agent/orca/workers.go" || !got[1].StepCommand {
		t.Fatalf("event[1] = %+v, want TaskProgress with edit_file step and StepCommand=true", got[1])
	}
	if got[2].Kind != core.TaskProgress || got[2].Step != "单测已全部通过，正在准备提交代码" || !got[2].StepCommand {
		t.Fatalf("event[2] = %+v, want TaskProgress with assistant message step and StepCommand=true", got[2])
	}
}

func TestMatchWorkerAgentBySessionIDAndTitleFallback(t *testing.T) {
	wts := []orcaWorktree{
		{
			WorktreeID:  "wt-1",
			DisplayName: "other-ws",
			Bot:         "伙伴助理",
			Agents: []orcaWorktreeAgent{
				{
					OrcaSessionID: "sess-direct",
					State:         "working",
					ToolName:      "read_file",
					ToolInput:     "README.md",
					UpdatedAt:     200,
				},
			},
		},
		{
			WorktreeID:  "wt-2",
			DisplayName: "unnamed",
			Bot:         "伙伴助理",
			Agents: []orcaWorktreeAgent{
				{
					OrcaSessionID:        "sess-title",
					State:                "working",
					TaskTitle:            "排查生产日志告警",
					LastAssistantMessage: "正在分析错误堆栈",
					UpdatedAt:            300,
				},
			},
		},
	}

	snaps := []orcaWorkerSnapshot{
		{ID: "w1", Active: true, OrcaSessionID: "sess-direct"},
		{ID: "w2", Active: true, RawTitle: "排查生产日志告警", BotName: "伙伴助理"},
	}
	enrichWorkerSnapshots(snaps, wts)

	if snaps[0].Step != "读取文件：README.md" {
		t.Fatalf("snaps[0].Step = %q, want %q", snaps[0].Step, "读取文件：README.md")
	}
	if snaps[1].Step != "正在分析错误堆栈" {
		t.Fatalf("snaps[1].Step = %q, want %q", snaps[1].Step, "正在分析错误堆栈")
	}
}

func TestFormatWorkerToolStep(t *testing.T) {
	if got := formatWorkerToolStep("execute", "go test ./..."); got != "执行命令：go test ./..." {
		t.Fatalf("got %q", got)
	}
	if got := formatWorkerToolStep("edit_file", ""); got != "修改文件" {
		t.Fatalf("got %q", got)
	}
	if got := formatWorkerToolStep("read_file", strings.Repeat("a", 80)); len([]rune(got)) > maxWorkerStepRunes+1 {
		t.Fatalf("clipped step too long: %d runes (%q)", len([]rune(got)), got)
	}
	// Ensure elapsed parsing still works alongside enrichment helpers.
	if d := parseWorkerElapsed(map[string]any{"ageMs": float64(20 * time.Minute / time.Millisecond)}); d != 20*time.Minute {
		t.Fatalf("parseWorkerElapsed = %v, want 20m", d)
	}
}

func TestWorkerProgressExcludesOtherBotsAndPrivateInputs(t *testing.T) {
	worker := orcaWorkerSnapshot{BotName: "bot-a", Workspace: "common", RawTitle: "task", Active: true}
	for _, wt := range []orcaWorktree{
		{Bot: "bot-b", DisplayName: "common"},
		{Bot: "bot-a", DisplayName: "common", BotHome: true},
	} {
		wt.Agents = []orcaWorktreeAgent{{TaskTitle: "task", LastAssistantMessage: "unrelated"}}
		if _, ok := matchWorkerAgent(worker, []orcaWorktree{wt}); ok {
			t.Fatal("matched unrelated agent")
		}
	}
	if got := formatWorkerToolStep("execute", "cat .env"); got != "执行命令" {
		t.Fatalf("unexpected tool details: %q", got)
	}
}
