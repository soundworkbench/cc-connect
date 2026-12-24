package orca

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestDiffEntriesOverflowNeverReplaysHistory(t *testing.T) {
	var prev, cur []orcaEntry
	for i := 0; i < defaultReadLimit; i++ {
		prev = append(prev, orcaEntry{Kind: "tool", Name: "Read", ID: json.RawMessage(fmt.Sprint(i))})
		cur = append(cur, orcaEntry{Kind: "tool", Name: "Read", ID: json.RawMessage(fmt.Sprint(100 + i))})
	}
	cur[1] = orcaEntry{Kind: "message", Role: "assistant", Text: "48 minutes ago"}
	cur[len(cur)-1] = orcaEntry{Kind: "message", Role: "assistant", Text: "new"}
	if delta, full, added := diffEntries(prev, cur); delta != "" || full != "" || len(added) != 0 {
		t.Fatalf("disjoint window classified as append: %q %q %+v", delta, full, added)
	}
	earlier := orcaEntry{Kind: "message", Role: "assistant", Text: "answer", TurnID: json.RawMessage("1")}
	next := orcaEntry{Kind: "message", Role: "assistant", Text: "answer 2", TurnID: json.RawMessage("2")}
	if delta, _, added := diffEntries([]orcaEntry{earlier}, []orcaEntry{next}); delta != "" || len(added) != 0 {
		t.Fatal("different turn classified as growing message")
	}
}

func TestPollTurnOverflowAnchorsPromptAndPreservesFinal(t *testing.T) {
	for _, mode := range []string{"prompt", "turnID", "wider"} {
		t.Run(mode, func(t *testing.T) {
			const final = "**result**\n\n- one\n- two\n\n`ok`"
			user := orcaEntry{Kind: "message", Role: "user", Text: "check"}
			if mode == "turnID" {
				user.TurnID = json.RawMessage("42")
			}
			old := orcaEntry{Kind: "message", Role: "assistant", Text: "old historical reply"}
			entries := []orcaEntry{old, user, {Kind: "message", Role: "assistant", Text: strings.Repeat("draft\n", 100)}}
			for i := 0; i < 80; i++ {
				entries = append(entries, orcaEntry{Kind: "tool", Name: "Read", ID: json.RawMessage(fmt.Sprint(i)), TurnID: user.TurnID})
			}
			entries = append(entries, orcaEntry{Kind: "message", Role: "assistant", Text: final, TurnID: user.TurnID})
			if mode == "prompt" {
				entries = append(entries, old, user, orcaEntry{Kind: "message", Role: "assistant", Text: final})
			}
			reads := 0
			runner := &mockRunner{handler: func(args []string, _ []byte) ([]byte, error) {
				switch strings.Join(args[:2], " ") {
				case "bot chats":
					return []byte(`{"chats":[{"id":"home","home":true}]}`), nil
				case "agent read":
					reads++
					if reads == 1 {
						return json.Marshal(orcaReadResult{State: "done", Entries: []orcaEntry{{Kind: "message", Role: "assistant", Text: "baseline"}}})
					}
					if mode == "turnID" && reads == 2 {
						return json.Marshal(orcaReadResult{State: "working", Entries: entries[1:4]})
					}
					visible := entries
					if args[4] == "50" {
						visible = entries[len(entries)-defaultReadLimit:]
					}
					return json.Marshal(orcaReadResult{State: "done", Entries: visible, Limited: len(visible) < len(entries)})
				}
				return []byte("{}"), nil
			}}
			a := newTestAgent(t, runner, map[string]any{"sync_needs_you": false})
			s, err := a.StartSession(context.Background(), "home")
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Send("check", "m", nil, nil); err != nil {
				t.Fatal(err)
			}
			events := collectTurnEvents(t, s.Events(), time.Second)
			for _, ev := range events {
				if ev.Type == core.EventText && (!ev.PreviewOnly || strings.Contains(ev.Content, "historical")) {
					t.Fatalf("unexpected text: %+v", ev)
				}
			}
			if got := events[len(events)-1]; got.Type != core.EventResult || !got.Done || got.Content != final {
				t.Fatalf("wrong final: %+v", got)
			}
		})
	}
}
