package core

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type pinnedSessionAgent struct {
	stubAgent
	mu          sync.Mutex
	startedIDs  []string
	channelPins map[string]string
}

func (a *pinnedSessionAgent) ResolveInitialSessionID(sessionKey string) string {
	return a.channelPins[ExtractChannelID(sessionKey)]
}

func (a *pinnedSessionAgent) StartSession(_ context.Context, sessionID string) (AgentSession, error) {
	a.mu.Lock()
	a.startedIDs = append(a.startedIDs, sessionID)
	a.mu.Unlock()
	return &pinnedStubSession{id: sessionID}, nil
}

type pinnedStubSession struct {
	stubAgentSession
	id string
}

func (s *pinnedStubSession) CurrentSessionID() string { return s.id }

func TestInitialSessionResolver_BindsEmptySessionBeforeStart(t *testing.T) {
	ag := &pinnedSessionAgent{
		channelPins: map[string]string{
			"oc_group": "group-chat-test",
		},
	}
	p := &stubPlatformEngine{n: "feishu"}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)

	sess := e.sessions.GetOrCreateActive("feishu:oc_group")
	state := e.getOrCreateInteractiveStateWith("feishu:oc_group", p, "rc", sess, e.sessions, ag, "feishu:oc_group")
	if state == nil || state.agentSession == nil {
		t.Fatal("expected live agentSession")
	}

	ag.mu.Lock()
	ids := append([]string(nil), ag.startedIDs...)
	ag.mu.Unlock()
	if len(ids) != 1 || ids[0] != "group-chat-test" {
		t.Fatalf("StartSession received IDs %v, want [group-chat-test]", ids)
	}
	if got := sess.GetAgentSessionID(); got != "group-chat-test" {
		t.Fatalf("session.GetAgentSessionID() = %q, want pinned ID", got)
	}

	// Unmapped P2P session still starts with empty ID (Home Chat).
	p2pSess := e.sessions.GetOrCreateActive("feishu:oc_p2p")
	_ = e.getOrCreateInteractiveStateWith("feishu:oc_p2p", p, "rc2", p2pSess, e.sessions, ag, "feishu:oc_p2p")
	ag.mu.Lock()
	ids = append([]string(nil), ag.startedIDs...)
	ag.mu.Unlock()
	if len(ids) != 2 || ids[1] != "" {
		t.Fatalf("unmapped P2P StartSession IDs = %v, want second ID empty", ids)
	}
}

func TestInitialSessionResolver_ExistingBindingAndSwitchIsolation(t *testing.T) {
	const key = "test:oc_group:user"
	ag := &pinnedSessionAgent{channelPins: map[string]string{"oc_group": "group"}}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("home", ag.Name())
	state := e.getOrCreateInteractiveStateWith(key, p, "rc", session, e.sessions, ag, key)
	if state.agentSession.CurrentSessionID() != "group" || session.GetAgentSessionID() != "group" {
		t.Fatal("resumed a stale default chat in a bound channel")
	}
	all := []AgentSessionInfo{{ID: "home"}, {ID: "other"}, {ID: "group"}}
	allowed := e.applySessionFilter(all, e.sessions, key)
	if len(allowed) != 1 || allowed[0].ID != "group" || e.matchSession(allowed, e.sessions, "home") != nil {
		t.Fatalf("unexpected switch candidates: %v", allowed)
	}
	if len(e.applySessionFilter(all, e.sessions, "test:oc_private:user")) != len(all) {
		t.Fatal("unmapped chat was restricted")
	}
}

type unavailablePinnedAgent struct{ pinnedSessionAgent }

func (a *unavailablePinnedAgent) StartSession(_ context.Context, id string) (AgentSession, error) {
	a.startedIDs = append(a.startedIDs, id)
	return nil, errors.New("bound chat unavailable")
}

func TestInitialSessionResolver_NoDefaultFallback(t *testing.T) {
	ag := &unavailablePinnedAgent{}
	ag.channelPins = map[string]string{"oc_group": "bound"}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", ag, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	const key = "test:oc_group:user"
	session := e.sessions.GetOrCreateActive(key)
	e.getOrCreateInteractiveStateWith(key, p, "rc", session, e.sessions, ag, key)
	if _, err := e.HandleRelay(t.Context(), "source", key, "hello"); err == nil {
		t.Fatal("relay unexpectedly succeeded")
	}
	if len(ag.startedIDs) != 2 || ag.startedIDs[0] != "bound" || ag.startedIDs[1] != "bound" {
		t.Fatalf("interactive and relay starts: %q", ag.startedIDs)
	}
}
