package core

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func refreshEngine(ctx context.Context) *Engine {
	m := newTaskCardManager()
	m.openDelay = 0
	return &Engine{ctx: ctx, taskCards: m, i18n: NewI18n(LangEnglish)}
}

func TestTaskCardProgressHTTP403StopsHeartbeatButKeepsFinalResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e := refreshEngine(ctx)
		m := e.taskCards
		p := &taskCardPlatform{}
		e.streamPreview.QuickLine.Enabled = true
		calls := 0
		m.fetchProgress = func(context.Context, QuickLineCfg, string, []map[string]string) (string, error) {
			calls++
			return "", errors.New("gateway HTTP 403")
		}
		m.handle(e, p, nil, nil, "session", &TaskEvent{Kind: TaskStarted, TaskID: "one", Background: yes(), Step: "step one"})
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		sent, updates := p.cards()
		if calls != 1 || len(sent) != 1 || len(updates) != 0 {
			t.Fatalf("after five minutes: summary calls=%d sent=%d periodic updates=%d", calls, len(sent), len(updates))
		}
		m.handle(e, p, nil, nil, "session", &TaskEvent{Kind: TaskProgress, TaskID: "one", Step: "step two"})
		time.Sleep(10 * time.Second)
		m.handle(e, p, nil, nil, "session", &TaskEvent{Kind: TaskEnded, TaskID: "one", Status: "completed"})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		_, updates = p.cards()
		if calls != 1 || len(updates) != 2 || updates[0].view.State != TaskCardRunning || updates[1].view.State != TaskCardCompleted {
			t.Fatalf("expected only real progress and completion, got %+v, calls=%d", updates, calls)
		}
		if len(m.open) != 0 || len(m.follow) != 0 || len(m.tasks) != 0 {
			t.Fatal("settled card retained")
		}
	})
}

type refreshFailurePlatform struct {
	taskCardPlatform
	err error
}

func (p *refreshFailurePlatform) UpdateTaskCard(ctx context.Context, h any, v TaskCardView) error {
	if err := p.taskCardPlatform.UpdateTaskCard(ctx, h, v); err != nil {
		return err
	}
	return p.err
}

func TestTaskCardRefreshFailureIsolated(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    int
	}{
		{"forbidden", "update: HTTP 403", 1},
		{"expired", "update: HTTP 410", 1},
		{"transient", "temporary failure", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				e := refreshEngine(ctx)
				m := e.taskCards
				bad := &refreshFailurePlatform{err: errors.New(tc.message)}
				good := &taskCardPlatform{}
				for key, p := range map[string]Platform{"failed": bad, "live": good} {
					m.handle(e, p, nil, nil, key, &TaskEvent{Kind: TaskStarted, TaskID: "t", Background: yes(), Step: "start"})
				}
				time.Sleep(time.Second)
				m.handle(e, bad, nil, nil, "failed", &TaskEvent{Kind: TaskProgress, TaskID: "t", Step: "changed"})
				time.Sleep(3 * time.Minute)
				m.handle(e, bad, nil, nil, "failed", &TaskEvent{Kind: TaskProgress, TaskID: "t", Background: yes(), Step: "late"})
				time.Sleep(time.Minute)
				synctest.Wait()
				sent, failed := bad.cards()
				_, live := good.cards()
				if len(sent) != 1 || len(failed) != tc.want || m.open["failed"] != nil || m.follow["failed"] != nil || m.tasks["failed\x00t"] != nil {
					t.Fatalf("failed card was not retired: sent=%d updates=%d", len(sent), len(failed))
				}
				if len(live) < 3 || m.open["live"] == nil {
					t.Fatalf("healthy heartbeat lost: %+v", live)
				}
			})
		})
	}
}
