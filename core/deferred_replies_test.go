package core

import (
	"context"
	"errors"
	"testing"
)

type deferredTestSource struct {
	stubAgent
	deliver func(sessionKey, quote, text string) error
}

func (s *deferredTestSource) StartDeferredReplies(deliver func(sessionKey, quote, text string) error) {
	s.deliver = deliver
}

type deferredTestPlatform struct {
	stubPlatformEngine
	recipient any
	fail      bool
}

func (p *deferredTestPlatform) ReconstructReplyCtx(key string) (any, error) { return "ctx:" + key, nil }
func (p *deferredTestPlatform) Send(ctx context.Context, rc any, text string) error {
	if p.fail {
		return errors.New("send failed")
	}
	p.recipient = rc
	return p.stubPlatformEngine.Send(ctx, rc, text)
}

func TestDeferredReplyGoesToItsOwnConversation(t *testing.T) {
	a := &deferredTestSource{}
	p := &deferredTestPlatform{stubPlatformEngine: stubPlatformEngine{n: "dm"}}
	e := NewEngine("demo", a, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	e.interactiveStates["dm:other:user"] = &interactiveState{platform: p, replyCtx: "other"}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	if a.deliver == nil {
		t.Fatal("source not started")
	}
	if err := a.deliver("dm:chat:user", "question", "NO_REPLY"); err != nil || len(p.getSent()) != 0 {
		t.Fatalf("silent reply: %v, sent %q", err, p.getSent())
	}
	if err := a.deliver("elsewhere:chat:user", "question", "answer"); err == nil {
		t.Fatal("unknown platform accepted")
	}
	p.fail = true
	if err := a.deliver("dm:chat:user", "question", "answer"); err == nil {
		t.Fatal("failed send not reported")
	}
	p.fail = false
	if err := a.deliver("dm:chat:user", "question", "answer"); err != nil {
		t.Fatal(err)
	}
	if got := p.getSent(); len(got) != 1 || got[0] != "> question\n\nanswer" || p.recipient != "ctx:dm:chat:user" {
		t.Fatalf("sent %q to %v", got, p.recipient)
	}
}

func TestSessionOriginNamesTheConversation(t *testing.T) {
	e := NewEngine("demo", &stubAgent{}, []Platform{&stubPlatformEngine{n: "dm"}}, "", LangEnglish)
	defer e.Stop()
	msg := &Message{SessionKey: "dm:chat:user", Platform: "dm", UserID: "user", ChatID: "chat", ChatType: ChatTypePrivate}
	if got := e.messageOrigin(msg).SessionKey; got != msg.SessionKey {
		t.Fatalf("session key %q", got)
	}
}
