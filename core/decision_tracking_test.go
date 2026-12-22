package core

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type receiptAgent struct {
	stubAgent
	submits atomic.Int32
	checks  atomic.Int32
}

func (a *receiptAgent) LegacyDecisionSource(Decision) string { return "" }
func (a *receiptAgent) SubmitDecision(context.Context, Decision) (string, MsgKey) {
	a.submits.Add(1)
	return "receipt", MsgDecisionAccepted
}
func (a *receiptAgent) DecisionStatus(context.Context, Decision) MsgKey {
	a.checks.Add(1)
	return MsgDecisionCompleted
}

type unreliableDecisionPlatform struct {
	decisionPlatform
	attempts atomic.Int32
}

func (p *unreliableDecisionPlatform) PatchCard(ctx context.Context, id, key string, c *Card) error {
	if c.Header.Title == "Item completed" && p.attempts.Add(1) == 1 {
		return errors.New("temporary outage")
	}
	return p.decisionPlatform.PatchCard(ctx, id, key, c)
}

func TestDecisionTrackingRestartRetriesOnlyOriginalPatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		a := &receiptAgent{}
		p := &unreliableDecisionPlatform{}
		p.n = "test"
		start := func() *Engine {
			ds, err := NewDecisionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			e := NewEngine("example", a, []Platform{p}, filepath.Join(dir, "sessions.json"), LangEnglish)
			e.SetDecisionStore(ds, 12)
			synctest.Wait()
			return e
		}
		e := start()
		req := DecisionRequest{SessionKey: decKey, Question: "Proceed?", Options: []string{"Yes", "No"}, NoDefault: true, source: "fixture"}
		id, err := e.SendDecisionCard(req)
		if err != nil {
			t.Fatal(err)
		}
		req.SessionKey = "test:other:user"
		if _, err := e.SendDecisionCard(req); err != nil || len(p.idCards) != 1 {
			t.Fatal("duplicate card in another session")
		}
		e.handleCardNav(decisionActionValue(id, 1), decKey)
		synctest.Wait()
		if p.attempts.Load() != 1 || a.submits.Load() != 1 {
			t.Fatal("expected one failed terminal patch")
		}
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		e = start()
		defer e.Stop()
		time.Sleep(time.Minute)
		synctest.Wait()
		if p.attempts.Load() != 2 || a.submits.Load() != 1 || p.patchedCard("om_test").Header.Title != "Item completed" {
			t.Fatal("did not retry only the original patch")
		}
	})
}

func TestDecisionTrackingWriteFailureAndUnconfirmedRestart(t *testing.T) {
	a := &receiptAgent{}
	p := &decisionPlatform{}
	p.n = "test"
	e := NewEngine("example", a, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	ds, err := NewDecisionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.decisions = ds
	d := &Decision{ID: "one", State: decisionAnswered, MessageID: "om_test", SessionKey: decKey, Project: "example", Tracking: &DecisionTracking{Source: "fixture"}, ResolvedAt: time.Now()}
	if err := ds.Add(d); err != nil {
		t.Fatal(err)
	}
	path := ds.path
	ds.path = filepath.Join(t.TempDir(), "missing", "store")
	e.advanceDecision(a, ds.Get("one"), "")
	if a.submits.Load() != 0 {
		t.Fatal("mutation after failed intent write")
	}
	ds.path = path
	if !ds.checkpoint(ds.Get("one"), DecisionTracking{Source: "fixture", Status: MsgDecisionUnconfirmed}) {
		t.Fatal("intent not saved")
	}
	ds, err = NewDecisionStore(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		t.Fatal(err)
	}
	e.decisions = ds
	e.advanceDecision(a, ds.Get("one"), "")
	if a.submits.Load() != 0 || p.patchedCard("om_test").Header.Title != e.i18n.T(MsgDecisionUnconfirmed) {
		t.Fatal("ambiguous submit replayed or hidden")
	}
}

func TestDecisionTrackingIdleAndFinishedDoNotPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &receiptAgent{}
		p := &decisionPlatform{}
		p.n = "test"
		e := NewEngine("example", a, []Platform{p}, "", LangEnglish)
		defer e.Stop()
		ds, err := NewDecisionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		e.SetDecisionStore(ds, 12)
		idle := func(want int32) {
			t.Helper()
			synctest.Wait()
			if e.nextDecisionWake() != nil {
				t.Fatal("idle decision timer armed")
			}
			time.Sleep(time.Hour)
			synctest.Wait()
			if a.submits.Load() != want || a.checks.Load() != want {
				t.Fatalf("submissions=%d status queries=%d want %d", a.submits.Load(), a.checks.Load(), want)
			}
		}
		idle(0)
		id, err := e.SendDecisionCard(DecisionRequest{SessionKey: decKey, Question: "Continue?", Options: []string{"Yes", "No"}, NoDefault: true, source: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		idle(0)
		e.handleCardNav(decisionActionValue(id, 1), decKey)
		idle(1)
	})
}
