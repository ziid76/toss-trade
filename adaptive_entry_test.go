package main

import (
	"testing"
	"time"
)

func adaptiveFixture() (*SignalRecord, map[int]minutePoint) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, kst).Unix()
	x := &SignalRecord{ID: "a", Mode: "live", Side: "BUY", Symbol: "A", Date: "2026-12-18", CreatedAt: at, SignalPrice: 100,
		Indicators: &Indicators{At: at, Values: map[string]float64{"vwap": 99, "ema5": 99, "rs15_pp": 0.8, "roc15_pct": 1, "spread_pct": 0.1, "rvol5": 1.4}}}
	b := map[int]minutePoint{}
	for m := 0; m <= 60; m++ {
		price := 100 + float64(min(m, 6))/10
		b[m] = minutePoint{Price: price, Seconds: int64(m * 60)}
	}
	return x, b
}

func TestAdaptiveTiming(t *testing.T) {
	x, b := adaptiveFixture()
	row := map[string]any{}
	r := &riskWindow{}
	if g := gradeEntry(x, b, 3, r); g.Score != 100 || g.Reason != "" {
		t.Fatal(g)
	}
	b[19] = minutePoint{Price: 100.1, Seconds: 19 * 60}
	b[20] = minutePoint{Price: 100.2, Seconds: 20 * 60}
	trade, status := adaptiveEntry(x, b, 3, 30, .02, -.012, r, row)
	if status != "entered" || trade.Entry != 4 || trade.Exit != 20 || trade.Reason != "STALE" || trade.Sell != 100.2 {
		t.Fatal(trade, row)
	}
	b[20] = minutePoint{Price: 98, Seconds: 20 * 60}
	trade, _ = adaptiveEntry(x, b, 3, 30, .02, -.012, r, row)
	if trade.Reason != "SL" {
		t.Fatal(trade)
	}
	x.Indicators.At = x.CreatedAt + 240
	trade, status = adaptiveEntry(x, b, 3, 30, .02, -.012, r, row)
	if status != "entered" || trade.Entry != 6 || row["initialGrade"].(entryGrade).Reason != "noTimelyIndicators" {
		t.Fatal(trade, row)
	}
	delete(x.Indicators.Values, "rs15_pp")
	if _, reason := adaptiveEntry(x, b, 3, 30, .02, -.012, r, row); reason != "missingCore" {
		t.Fatal(row)
	}
}

func TestAdaptiveScoreAndReview(t *testing.T) {
	x, b := adaptiveFixture()
	b[3] = minutePoint{Price: 99.98, Seconds: 180}
	row := map[string]any{}
	trade, status := adaptiveEntry(x, b, 3, 30, .02, -.012, &riskWindow{}, row)
	if status != "entered" || trade.Entry != 6 || row["initialGrade"].(entryGrade).Score != 75 {
		t.Fatal(row)
	}
	x.Indicators.Values["spread_pct"] = .21
	if g := gradeEntry(x, b, 5, &riskWindow{}); g.Reason != "wideSpread" {
		t.Fatal(g)
	}
	x.Indicators.Values["spread_pct"] = .1
	x.Indicators.Values["rs15_pp"] = -.1
	x.Indicators.Values["roc15_pct"] = -1
	if g := gradeEntry(x, b, 5, &riskWindow{}); g.Reason != "weakMarketAndStock" {
		t.Fatal(g)
	}
}

func TestAdaptiveRiskWindow(t *testing.T) {
	r := riskWindow{events: []riskEvent{{1, "A", "down"}, {2, "A", "down"}, {3, "B", "up"}, {4, "B", "down"}, {5, "B", "down"}, {6, "A", "stop"}, {7, "A", "stop"}, {2000, "B", "stop"}}}
	for _, tc := range []struct {
		at      int64
		s, want string
		n       int
	}{
		{5, "A", "", 85}, {6, "B", "", 95}, {7, "A", "", 95}, {8, "B", "stopCooldown", 85}, {1807, "A", "repeatFailure", 85}, {1807, "B", "", 95}, {2001, "B", "dailyStop", 85}, {2, "B", "", 85},
	} {
		if got, n := r.check(tc.at, tc.s); got != tc.want || n != tc.n {
			t.Fatal(tc, got, n)
		}
	}
}

func TestAdaptiveQuery(t *testing.T) {
	srv, _ := apiServer(t)
	x, b := adaptiveFixture()
	paths := signalPaths{}
	for i := 1; i <= 30; i++ {
		paths[x.ID] = append(paths[x.ID], [2]float64{float64(x.CreatedAt) + float64(i*60), b[i].Price})
	}
	if err := srv.store.saveSignals([]*SignalRecord{x}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(srv.store.pathFile(x.Date), paths); err != nil {
		t.Fatal(err)
	}
	_, out := apiGet(srv, "/toss-proxy/api/entry_shadow?date="+x.Date+"&filter=adaptive", "analysis-token-secret")
	if out["byScore"] == nil || out["byScore"].(map[string]any)["95-100"] == nil {
		t.Fatal(out)
	}
	rows, ok := out["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatal(out)
	}
	row := rows[0].(map[string]any)
	if row["status"] != "entered" || row["grade"].(map[string]any)["score"] != float64(100) {
		t.Fatal(row)
	}
}
