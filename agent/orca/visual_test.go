package orca

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestCleanOrcaVisuals(t *testing.T) {
	const note = "（图表「周 报」请在 Orca 端查看）"
	for name, tc := range map[string][2]string{
		"file first":         {`::orca-visual{file="a.html" title="周 报"}`, note},
		"title first":        {`::orca-visual{title="周 报" file="a.html"}`, note},
		"single quotes":      {`::orca-visual{title='周 报' file='a b.html'}`, note},
		"extra attributes":   {`::orca-visual{ height=300 wide, title = "周 报" }`, note},
		"bare title":         {`::orca-visual{title=销量}`, "（图表「销量」请在 Orca 端查看）"},
		"symbols":            {`::orca-visual{title="A}{B 'x' ::<1>"}`, "（图表「A}{B 'x' ::<1>」请在 Orca 端查看）"},
		"escaped quote":      {`::orca-visual{title="a \"b\""}`, `（图表「a "b"」请在 Orca 端查看）`},
		"multiline":          {"::orca-visual{\n  file=\"a\"\n  title=\"周\n报\"\n}\n后", note + "\n后"},
		"inline titled":      {`见 ::orca-visual{title="周 报"} 吧`, "见 " + note + " 吧"},
		"two titled":         {`::orca-visual{title="周 报"}::orca-visual{title="周 报"}`, note + note},
		"inline untitled":    {`见 ::orca-visual{file="a"} 吧`, "见 吧"},
		"touching untitled":  {`图::orca-visual{file="a"}表`, "图表"},
		"line end":           {"见 ::orca-visual{file=\"a\"}\n吧", "见\n吧"},
		"own line":           {"前\n\n::orca-visual{file=\"a\"}\n\n后", "前\n\n后"},
		"own line, tight":    {"前\n::orca-visual{file=\"a\"}\n后", "前\n后"},
		"several lines":      {"前\n\n::orca-visual{file=\"a\"}\n\n::orca-visual{file=\"b\"}\n\n后", "前\n\n后"},
		"same line":          {"前\n::orca-visual{} ::orca-visual{}\n后", "前\n后"},
		"list item":          {"- a\n- ::orca-visual{file=\"a\"}\n- b", "- a\n- b"},
		"first":              {"::orca-visual{file=\"a\"}\n\n后", "后"},
		"last":               {"前\n\n::orca-visual{file=\"a\"}\n", "前"},
		"empty title":        {"前\n::orca-visual{file=\"a\" title=\"  \"}", "前"},
		"crlf":               {"前\r\n\r\n::orca-visual{file=\"a\"}\r\n\r\n后", "前\r\n\r\n后"},
		"unrelated blanks":   {"a\n\n\n\nb ::orca-visual{title=\"周 报\"}", "a\n\n\n\nb " + note},
		"unclosed":           {"前\n::orca-visual{file=\"a\n后", "前\n后"},
		"malformed":          {`前 ::orca-visual{"x" =} 后`, "前 后"},
		"name only":          {"说明 ::orca-visual 标签", "说明 ::orca-visual 标签"},
		"other directive":    {`::other{file="a"}`, `::other{file="a"}`},
		"after closed fence": {"```\n::orca-visual{}\n```\n::orca-visual{title=\"周 报\"}", "```\n::orca-visual{}\n```\n" + note},
	} {
		if got := cleanOrcaVisuals(tc[0]); got != tc[1] {
			t.Errorf("%s: got %q, want %q", name, got, tc[1])
		}
	}
	const tag = `::orca-visual{file="a" title="b"}`
	for _, code := range []string{
		"```\n" + tag + "\n```", "```md\n\n" + tag + "\n\n```\nend", "~~~\n```\n" + tag + "\n~~~",
		"````\n```\n" + tag + "\n```\n````", "- x\n\n  ```\n  " + tag + "\n  ```", "> ```\n> " + tag + "\n> ```",
		"```\n" + tag, "写法 `" + tag + "` 如此",
	} {
		if got := cleanOrcaVisuals(code); got != code {
			t.Errorf("code example changed: %q -> %q", code, got)
		}
	}
	if got := visualReplyText(`::orca-visual{file="a"}`); got != visualOnlyNotice {
		t.Errorf("visual-only reply: %q", got)
	}
	if got := visualReplyText(""); got != "" {
		t.Errorf("empty reply: %q", got)
	}
}

// Replay every byte-wise growth the way the reader accumulates drafts.
func TestVisualDraftNeverLeaksAtAnyChunkBoundary(t *testing.T) {
	const full = "前文：\n\n::orca-visual{file=\"a}.html\"}\n\n中 ::orca-visual{title='周 报' file=\"b\"} 后\n\n```\ncode\n```\n尾 ::orca-visual{file=\"c\"}"
	turn := newSteerTracker()
	s := &Session{ctx: context.Background(), events: make(chan core.Event, 1024)}
	w := &turnWindow{open: true, started: true}
	draft := ""
	for i := range full {
		if i == 0 {
			continue
		}
		if i == len("前") {
			w.apply(s, "home", turn, "", []orcaEntry{{Kind: "message", Role: "assistant", Text: full[:i]}})
		} else {
			w.apply(s, "home", turn, full[len(w.answer.Text):i], nil)
		}
		for len(s.events) > 0 {
			if ev := <-s.events; ev.Type == core.EventProgress {
				draft = ""
			} else {
				draft += ev.Content
			}
		}
		if strings.Contains(draft, "::orca") || strings.Contains(draft, "{") || strings.Contains(draft, "}") {
			t.Fatalf("leaked after %q: %q", full[:i], draft)
		}
	}
	w.apply(s, "home", turn, full[len(w.answer.Text):], nil)
	if w.answer.Text != full {
		t.Fatal("raw answer must stay intact for the reply cursor")
	}
	if want := cleanOrcaVisuals(full); strings.TrimRight(draft, " \n") != want || !strings.Contains(want, "（图表「周 报」请在 Orca 端查看）") {
		t.Fatalf("draft %q, want %q", draft, want)
	}
}

// drafts returns what a reader appending text and clearing at boundaries
// would have displayed, one element per message.
func drafts(events []core.Event) []string {
	out := []string{""}
	for _, ev := range events {
		switch ev.Type {
		case core.EventText:
			out[len(out)-1] += ev.Content
		case core.EventProgress, core.EventToolUse:
			out = append(out, "")
		}
	}
	return out
}

func TestOrdinaryTurnThenNoReplyThenAsyncWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), true)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		turn := func(prompt, id, reply string) []core.Event {
			t.Helper()
			if err := s.Send(prompt, id, nil, nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			f.addFor(prompt, id, reply)
			advance(2 * time.Second)
			return collectTurnEvents(t, s.Events(), time.Second)
		}
		first := turn("普通消息", "a1", "上一轮末尾")
		if last := first[len(first)-1]; last.Content != "上一轮末尾" {
			t.Fatalf("first turn: %+v", last)
		}
		// The card click only starts background work.
		for _, ev := range turn("【决定】继续", "a2", "NO_REPLY") {
			if ev.Content != "NO_REPLY" {
				t.Fatalf("second turn: %+v", ev)
			}
		}
		if f.attempts != 0 {
			t.Fatalf("early delivery: %q", f.sent)
		}
		f.add("a3", "最终结果\n\n::orca-visual{title=\"趋势\" file=\"x.html\"}")
		advance(3 * time.Second)
		if want := []string{"最终结果\n\n（图表「趋势」请在 Orca 端查看）"}; !slices.Equal(f.sent, want) {
			t.Fatalf("async deliveries %q, want %q", f.sent, want)
		}
		if n := len(s.Events()); n != 0 {
			t.Fatalf("%d events leaked into the idle session", n)
		}
	})
}

// The wake can also land in the same turn, without a user entry or tool call.
func TestNoReplyIsNotGluedToAnswerOfSameTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), false)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send("prompt", "m", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.addFor("prompt", "a1", "NO_REPLY")
		f.snap.State = "working"
		advance(200 * time.Millisecond)
		f.snap.Entries = append(f.snap.Entries, orcaEntry{Kind: "message", Role: "assistant", ID: json.RawMessage(`"a2"`), Text: "最终结果"})
		f.snap.State = "done"
		advance(2 * time.Second)
		events := collectTurnEvents(t, s.Events(), time.Second)
		if got := drafts(events); !slices.Equal(got, []string{"NO_REPLY", "最终结果"}) {
			t.Fatalf("drafts %q", got)
		}
		if last := events[len(events)-1]; last.Type != core.EventResult || last.Content != "最终结果" {
			t.Fatalf("final %+v", last)
		}
	})
}

// A replaced poller must not end the new turn with the old answer.
func TestSupersededTurnStaysSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &replyFixture{}
		f.add("old", "old")
		a, _ := f.start(t, t.TempDir(), false)
		s, err := a.StartSession(context.Background(), "home")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send("first", "m1", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.addFor("first", "a1", "上一轮末尾")
		f.snap.State = "working"
		advance(200 * time.Millisecond)
		for len(s.Events()) > 0 {
			<-s.Events()
		}
		if err := s.Send("second", "m2", nil, nil); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := len(s.Events()); n != 0 {
			t.Fatalf("superseded turn emitted %+v", <-s.Events())
		}
		f.addFor("second", "a2", "新一轮结果")
		advance(2 * time.Second)
		events := collectTurnEvents(t, s.Events(), time.Second)
		for _, ev := range events {
			if ev.Content != "新一轮结果" {
				t.Fatalf("cross-turn event: %+v", ev)
			}
		}
		if last := events[len(events)-1]; last.Type != core.EventResult || !last.Done {
			t.Fatalf("missing final: %+v", last)
		}
	})
}
