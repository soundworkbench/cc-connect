package core

import (
	"context"
	"testing"
)

type asyncTestSource struct {
	stubAgent
	deliver func(string) error
}

func (*asyncTestSource) AsyncRepliesEnabled() bool                      { return true }
func (s *asyncTestSource) StartAsyncReplies(deliver func(string) error) { s.deliver = deliver }

type asyncTestPlatform struct {
	stubPlatformEngine
	recipient any
}

func (*asyncTestPlatform) OwnerReplyContext(admin string) (any, bool) {
	return admin, admin == "owner"
}

func (p *asyncTestPlatform) Send(ctx context.Context, rc any, text string) error {
	p.recipient = rc
	return p.stubPlatformEngine.Send(ctx, rc, text)
}

func TestAsyncRepliesNeverUseActiveGroup(t *testing.T) {
	a := &asyncTestSource{}
	p := &asyncTestPlatform{stubPlatformEngine: stubPlatformEngine{n: "dm"}}
	e := NewEngine("demo", a, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	e.interactiveStates["dm:group:user"] = &interactiveState{platform: p, replyCtx: "group"}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	if a.deliver == nil {
		t.Fatal("watcher did not start")
	}
	if err := a.deliver("private"); err == nil || len(p.getSent()) != 0 {
		t.Fatal("delivery without an owner")
	}
	e.SetAdminFrom("owner")
	if err := a.deliver("private"); err != nil {
		t.Fatal(err)
	}
	if got := p.getSent(); len(got) != 1 || got[0] != "private" || p.recipient != "owner" {
		t.Fatalf("sent %q to %v", got, p.recipient)
	}
}

func TestAsyncRepliesAmbiguousPlatform(t *testing.T) {
	a := &asyncTestSource{}
	e := NewEngine("demo", a, []Platform{&asyncTestPlatform{}, &asyncTestPlatform{}}, "", LangEnglish)
	defer e.Stop()
	e.startAsyncReplies()
	if a.deliver != nil {
		t.Fatal("selected an arbitrary bot")
	}
}
