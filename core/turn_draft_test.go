package core

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type draftBodyPlatform struct {
	stepListPlatform
	bodies []string
}

func (p *draftBodyPlatform) SetPreviewBody(ctx context.Context, id any, text string) error {
	p.mu2.Lock()
	if text != "" {
		p.bodies = append(p.bodies, text)
	}
	p.mu2.Unlock()
	return p.stepListPlatform.SetPreviewBody(ctx, id, text)
}

// An ordinary turn, a silent card-triggered turn and the turn with the late
// result share a session. No draft or final may carry over between them, nor
// may an intermediate NO_REPLY stick to the message that follows it.
func TestTurnDraftsNeverCarryOver(t *testing.T) {
	p := &draftBodyPlatform{stepListPlatform: stepListPlatform{cujSegmentedPlatform: cujSegmentedPlatform{stubPlatformEngine{n: "segmented"}}}}
	s := &queuedLifecycleSession{cujAgentSession: newCUJAgentSession(), sent: make(chan string, 3)}
	e := NewEngine("segmented", &controllableAgent{nextSession: s}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangChinese)
	t.Cleanup(func() { _ = e.Stop() })
	cfg := DefaultStreamPreviewCfg()
	cfg.Segmented, cfg.StepList = true, true
	e.SetStreamPreviewCfg(cfg)
	draft := func(text string) Event { return Event{Type: EventText, PreviewOnly: true, Content: text} }
	boundary := func(text string) Event { return Event{Type: EventProgress, PreviewOnly: true, Content: text} }
	key := "segmented:user"
	for i, events := range [][]Event{
		{draft("上一轮末尾"), {Type: EventResult, Done: true, Content: "上一轮末尾"}},
		{draft("NO_REPLY"), {Type: EventResult, Done: true, Content: "NO_REPLY"}},
		{draft("NO_REPLY"), boundary("NO_REPLY"), draft("最终结果"), {Type: EventResult, Done: true, Content: "最终结果"}},
	} {
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "user", MessageID: fmt.Sprint(i), Content: fmt.Sprintf("请求 %d", i), ReplyCtx: "ctx"})
		select {
		case <-s.sent:
		case <-time.After(3 * time.Second):
			t.Fatal("prompt missing")
		}
		for _, ev := range events {
			s.events <- ev
		}
		deadline := time.Now().Add(3 * time.Second)
		for e.sessions.GetOrCreateActive(key).Busy() {
			if time.Now().After(deadline) {
				t.Fatal("turn hung")
			}
			time.Sleep(time.Millisecond)
		}
	}
	want := []string{"上一轮末尾", "最终结果"}
	if got := p.getSent(); !slices.Equal(got, want) {
		t.Fatalf("messages %q, want %q", got, want)
	}
	p.mu2.Lock()
	defer p.mu2.Unlock()
	for _, body := range p.bodies {
		if !slices.Contains(want, body) {
			t.Fatalf("glued card body %q in %q", body, p.bodies)
		}
	}
	if len(p.progress) != 0 {
		t.Fatalf("silent marker shown as progress: %q", p.progress)
	}
}
