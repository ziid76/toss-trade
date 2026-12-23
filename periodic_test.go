package main

import (
	"strings"
	"testing"
	"time"
)

func TestPeriodicFlatAndExpiry(t *testing.T) {
	e, s := testEngine(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, kst)
	settings := defaultTrading()
	settings.Mode = "paper"
	p := &Position{Mode: "paper", Symbol: "005930", EntryPrice: 100, HighPrice: 100, Qty: 3, Date: "2026-12-17", EntryTime: now.Unix() - 900}
	st := newState()
	st.Positions = []*Position{p}
	prices := map[string]float64{p.Symbol: 100}
	st.Snapshots[p.Symbol] = [][2]float64{{float64(now.Unix() - 300), 100}, {float64(now.Unix()), 100}}
	run := func(m int) *Position {
		return e.periodicExit(st, settings, prices, now.Add(time.Duration(m)*time.Minute))
	}
	if run(-1) != nil || st.PendingSell != nil {
		t.Fatal("early")
	}
	if run(0) != nil || st.PendingSell == nil || !strings.Contains(st.PendingSell.Detail, "보유 15분") {
		t.Fatal("flat review")
	}
	id := st.PendingSell.ID
	prices["000660"] = 102
	st.Snapshots["000660"] = [][2]float64{{float64(now.Unix() - 300), 100}}
	if detail := periodicContext(st, p, prices, now.Unix(), []string{p.Symbol, "000660"}); !strings.Contains(detail, "최고 +2.00%") {
		t.Fatal(detail)
	}
	if run(3) != nil || st.PendingSell.ID != id || len(s.loadSignals()) != 1 {
		t.Fatal("duplicate")
	}
	if run(10) != nil || st.PendingSell != nil {
		t.Fatal("timeout sold")
	}
	if err := s.saveDecision(&DecisionData{DecisionID: id, Action: "sell"}); err != nil {
		t.Fatal(err)
	}
	e.processDecisionFile(st)
	if st.ForceClose {
		t.Fatal("stale sell forced liquidation")
	}
	run(15)
	st.PendingSell.MuseAction = "hold"
	if run(16) != nil || st.PendingSell != nil || p.SellHoldUntil != 0 || p.TrailingReviewDone {
		t.Fatal("hold should not suppress normal exits")
	}
	run(30)
	st.PendingSell.MuseAction = "sell"
	if run(31) != nil || st.PendingSell != nil || p.PeriodicSell == 0 {
		t.Fatal("first sell verdict must wait for confirmation")
	}
	if run(33) != nil || st.PendingSell != nil {
		t.Fatal("confirmation too early")
	}
	if run(34) != nil || st.PendingSell == nil {
		t.Fatal("missing confirmation review")
	}
	st.PendingSell.MuseAction = "hold"
	if run(35) != nil || st.PendingSell != nil || p.PeriodicSell != 0 {
		t.Fatal("hold must reset the sell streak")
	}
	if run(48) != nil || st.PendingSell != nil {
		t.Fatal("regular interval after reset")
	}
	run(49)
	st.PendingSell.MuseAction = "sell"
	if run(50) != nil || p.PeriodicSell == 0 {
		t.Fatal("streak restart")
	}
	run(53)
	st.PendingSell.MuseAction = "sell"
	if run(54) != p {
		t.Fatal("missing exit after two consecutive sell verdicts")
	}
	if !e.gateSell(st, p, 98, 3, "손절", "", settings, now.Unix()+3300) || st.PendingSell.Reason != "손절" {
		t.Fatal("stop delayed")
	}
}

func TestPeriodicPriority(t *testing.T) {
	e, _ := testEngine(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, kst)
	settings := defaultTrading()
	settings.Mode = "live"
	p := &Position{Mode: "live", Symbol: "005930", EntryPrice: 100, Qty: 3, Date: "2026-12-17", EntryTime: now.Unix() - 900}
	q := *p
	q.Symbol = "000660"
	q.EntryTime -= 60
	st := newState()
	st.Positions = []*Position{p, &q}
	prices := map[string]float64{p.Symbol: 100, q.Symbol: 100}
	e.periodicExit(st, settings, prices, now)
	if st.PendingSell != nil {
		t.Fatal("live default")
	}
	settings.PeriodicLive = true
	e.periodicExit(st, settings, prices, now)
	if st.PendingSell == nil || st.PendingSell.Symbol != q.Symbol {
		t.Fatal("oldest due first")
	}
	st.PendingSell.MuseAction = "sell"
	if e.gateSell(st, p, 102, 1, "부분 익절", "", settings, now.Unix()+60) || st.PendingSell.Symbol != p.Symbol || st.PendingSell.Qty != 1 {
		t.Fatal("periodic decision leaked into partial sale")
	}
}
