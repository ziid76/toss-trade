package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSignalDashboard(t *testing.T) {
	_, s, c := setupRoles(t)
	srv := &server{store: s}
	now := time.Now().In(kst)
	date := now.Format("2006-01-02")
	at := now.Unix()
	sym := "005930"
	a := &SignalRecord{Date: date, ID: "one", Symbol: sym, CreatedAt: at - 60, Side: "BUY", Mode: "paper", SignalPrice: 100, Avg30: 99, FinalDecision: "approve"}
	b := &SignalRecord{Date: date, ID: "two", Symbol: sym, CreatedAt: at - 30, Side: "BUY", Mode: "paper", SignalPrice: 105, Reason: "<test>"}
	z := &SignalRecord{Date: date, ID: "sell", Symbol: sym, CreatedAt: at - 40, Side: "SELL", SignalPrice: 109, FinalDecision: "sell", HasResult: true, Reason: "부분 익절"}
	if err := s.saveSignals([]*SignalRecord{a, b, z, {ID: "old", Date: "2000-01-01"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveTrades([]*TradeRecord{{EntryID: a.ID, Symbol: sym, Qty: 2, BuyTime: at - 55, BuyPrice: 101, Status: "OPEN", Date: date}}); err != nil {
		t.Fatal(err)
	}
	st := s.loadState()
	st.Date = date
	st.Rechecks = []*PendingDecision{{ID: b.ID, Symbol: sym, ExpiresAt: at + 400}}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	r := roleRow(c, "BUY", "paper", at-30)
	r.ID = b.ID
	r.Verdict = "abstain"
	r.Observers[0].Verdict = "abstain"
	r.Rounds = []entryRound{{At: at - 30, Price: 105, Votes: r.reviews()}, {At: at - 10, Price: 107, Votes: r.reviews()}}
	s.saveComparisons(comparisons{r})
	s.upsertModelJudgment(b.ID, "muse", "approve", "참고 의견", sym, "BUY", 105, 1, false)
	s.screenQuotes.record(map[string]float64{sym: 110}, map[string]string{sym: now.Format(time.RFC3339)}, at)
	d := srv.buildTodayDataForDate(date)
	x := d.Signals
	if len(x) != 3 || x[0].ID != "two" || x[0].Filled || !x[0].Waiting || x[0].Current != 110 || x[0].Change < 4.7 || x[0].Change > 4.8 || len(x[0].Votes) != 7 || !strings.Contains(x[0].Votes[0].Round, "2차") || x[0].Votes[6].Reason != "참고 의견" {
		t.Fatalf("%+v", x)
	}
	if !x[1].Filled || x[1].Reason != "부분 익절" || x[2].Fill != "2주 매수 체결" || !strings.Contains(x[2].Reason, "30분") {
		t.Fatal(x)
	}
	raw, _ := json.Marshal(d)
	html := renderTodayHTML(string(raw))
	if !strings.Contains(html, "signalFeed") || strings.Contains(html, "<test>") {
		t.Fatal("feed missing or unescaped")
	}
	old := srv.buildTodayDataForDate("2000-01-01")
	if len(old.Signals) != 1 || old.Signals[0].Current != 0 {
		t.Fatal(old.Signals)
	}
}
func TestSignalPriceFreshness(t *testing.T) {
	_, s := testEngine(t)
	srv := &server{store: s}
	now := time.Date(2026, 12, 18, 10, 30, 0, 0, kst)
	sig := &SignalRecord{ID: "no-fill", Symbol: "x", Date: "2026-12-18", SignalPrice: 100, FinalDecision: "reject", Side: "BUY"}
	read := func() dashboardSignal {
		return srv.dashboardSignals(&Config{}, s.loadState(), []*SignalRecord{sig}, nil, sig.Date, now)[0]
	}
	if read().Current != 0 {
		t.Fatal("missing price")
	}
	for _, age := range []time.Duration{24 * time.Hour, 5 * time.Minute, 30 * time.Second} {
		s.screenQuotes.record(map[string]float64{"x": 95}, map[string]string{"x": now.Add(-age).Format(time.RFC3339)}, now.Unix())
		x := read()
		if age == 24*time.Hour {
			if x.Current != 0 {
				t.Fatal("prior date leaked")
			}
			continue
		}
		if x.Stale != (age > 2*time.Minute) || x.Filled || x.Current != 95 || x.Change >= 0 || x.Decision != "거절" {
			t.Fatal(x)
		}
	}
}
