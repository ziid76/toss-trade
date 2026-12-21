package main

import (
	"math"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestSampleAtTossPages(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := engine{store: s}
	now := time.Date(2026, 12, 17, 14, 1, 3, 0, kst)
	historyCalls := 0
	get := func(path string, q url.Values) any {
		if path == "orderbook" {
			return map[string]any{"result": map[string]any{"timestamp": now.Format(time.RFC3339), "bids": []any{map[string]any{"price": "99"}}, "asks": []any{map[string]any{"price": "101"}}}}
		}
		var rows []any
		if q.Get("interval") == "1d" {
			for _, k := range []int{0, 1, 2, 3, 6, 7} {
				rows = append(rows, map[string]any{"timestamp": now.AddDate(0, 0, -k).Format("2006-01-02")})
			}
			return map[string]any{"result": map[string]any{"candles": rows}}
		}
		ts, err := time.Parse(time.RFC3339, q.Get("before"))
		if err != nil {
			t.Fatal(err)
		}
		if !ts.Before(now.Truncate(time.Minute)) {
			t.Fatal("unfinished bar", ts)
		}
		n := 200
		if path == "market-indicators/KOSPI/candles" {
			n = 16
		} else if path != "candles" || q.Get("symbol") != "005930" {
			t.Fatal(path, q)
		}
		vol := "20"
		if ts.Day() != now.Day() {
			vol = "10"
			historyCalls++
		}
		for i := 0; i < n; i++ {
			rows = append(rows, map[string]any{"timestamp": ts.Format(time.RFC3339), "highPrice": "101", "lowPrice": "99", "closePrice": "100", "volume": vol})
			ts = ts.Add(-time.Minute)
		}
		return map[string]any{"result": map[string]any{"candles": rows, "nextBefore": ts.Format(time.RFC3339)}}
	}
	for i := 0; i < 2; i++ {
		q := e.sampleAt("005930", now, get)
		if q == nil || q.Values["vwap"] != 100 || q.Values["rvol5"] != 2 || q.Values["rvol_days"] != 5 || q.Values["spread_pct"] != 2 || historyCalls != 5 {
			t.Fatal(q, historyCalls)
		}
		if _, ok := q.Values["rs15_pp"]; !ok {
			t.Fatal(q)
		}
	}
}

func TestQuantIndicators(t *testing.T) {
	base := time.Date(2026, 12, 17, 9, 0, 0, 0, kst)
	bars := quantBars{}
	for i := 0; i <= 30; i++ {
		p := float64(100 + i)
		bars[base.Unix()+int64(i)*60] = quantBar{p + 1, p - 1, p, 10}
	}
	now := base.Add(30 * time.Minute)
	at := func(d time.Time, p string) any {
		return map[string]any{"timestamp": d.Format(time.RFC3339), "closePrice": p}
	}
	index := map[string]any{"result": map[string]any{"candles": []any{at(now, "101"), at(now.Add(-15*time.Minute), "100")}}}
	q := &Indicators{Values: map[string]float64{}}
	q.calculate(bars, base.Unix(), now.Unix(), []float64{20, 25, 30}, index)
	price := func(p string) any { return map[string]any{"price": p} }
	book := map[string]any{"timestamp": now.Format(time.RFC3339), "asks": []any{price("104"), price("101")}, "bids": []any{price("98"), price("99")}}
	q.book(book, now)
	for key, want := range map[string]float64{
		"atr14": 2, "rvol5": 2, "vwap": 115, "rs15_pp": 1500.0/115 - 1,
		"roc30_pct": 30, "roc15_pct": 1500.0 / 115, "roc1_pct": 100.0 / 129, "roc5_pct": 4,
		"ema5": 128 + 2*math.Pow(2.0/3, 30), "ema20": 120.5 + 9.5*math.Pow(19.0/21, 30), "spread_pct": 2,
	} {
		if got, ok := q.Values[key]; !ok || math.Abs(got-want) > 1e-7 {
			t.Errorf("%s got %v want %v", key, got, want)
		}
	}
	ratios := map[string]string{}
	q.addRatios(ratios)
	if ratios["rvol5"] != "2.00x" || ratios["spread_pct"] != "+2.00%" || ratios["vwap"] != "" {
		t.Fatal(ratios)
	}
	delete(bars, now.Unix()-60)
	q.Values = map[string]float64{}
	q.calculate(bars, base.Unix(), now.Unix(), []float64{10}, nil)
	q.book(book, now.Add(2*time.Minute))
	for _, key := range []string{"ema5", "ema20", "atr14", "roc1_pct", "rvol5", "vwap", "rs15_pp", "spread_pct"} {
		if _, ok := q.Values[key]; ok {
			t.Error(key)
		}
	}
}

func TestQuantCandleDecode(t *testing.T) {
	b := quantBars{}
	m := map[string]any{"timestamp": "2026-12-17T09:11:00+09:00", "closePrice": "100", "highPrice": "102", "lowPrice": "98", "volume": "123"}
	readBars(map[string]any{"result": map[string]any{"candles": []any{m, m, nil}}}, b)
	if len(b) != 1 || b[indexTime(m).Unix()].v != 123 {
		t.Fatal(b)
	}
}

func TestQuantPartialCloseAndReport(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := engine{store: s}
	st := newState()
	now := time.Now().In(kst)
	sig := &SignalRecord{ID: "a", Date: now.Format("2006-01-02"), Mode: "paper", EntryID: "a", Side: "BUY", Symbol: "005930", SignalPrice: 100, Outcome: "PENDING"}
	e.recordSignal(sig)
	e.finalizeBuy(st, sig.Symbol, "paper", "", 10, 100, 0)
	s.observeTrades(map[string]float64{sig.Symbol: 96})
	e.finalizeSell(st, sig.Symbol, "partial", 4, 110, 1, 1)
	if len(closedEntries(s.loadTrades())) != 0 {
		t.Fatal("partial counted")
	}
	e.finalizeSell(st, sig.Symbol, "exit", 6, 95, 1, 1)
	a := closedEntries(s.loadTrades())["a"]
	if a == nil || a.cost != 1000 || a.pnl != 6 || math.Abs(a.mfe-.1) > 1e-7 || math.Abs(a.mae+.05) > 1e-7 {
		t.Fatal(a)
	}
	q := &Indicators{At: now.Unix(), Values: map[string]float64{"vwap": 150}}
	s.quant.Store(sig.Symbol, q)
	s.upsertModelJudgment("a", "muse", "approve", "", sig.Symbol, "BUY", 100, 10, true)
	s.quant.Store(sig.Symbol, &Indicators{At: now.Unix(), Values: map[string]float64{"vwap": 200}})
	s.syncJudgmentsFromComparison(&comparison{ID: "a", Symbol: sig.Symbol, Model: "gpt", Muse: "approve", opinion: opinion{"reject", ""}})
	rows := s.loadModelJudgments()
	if len(rows) != 2 || rows[0].Indicators.Values["vwap"] != 150 || rows[1].Indicators.Values["vwap"] != 200 {
		t.Fatal(rows)
	}
	e.updatePendingSignals(map[string]float64{sig.Symbol: 103}, sig.Date, "11:00", now.Unix()+120)
	html := s.quantPanel()
	for _, want := range []string{"+0.60%", "6원", "-5.00%", "+10.00%", "gpt · 거절", "+3.00%", "150.00", "200.00"} {
		if !strings.Contains(html, want) {
			t.Error(want)
		}
	}
	if s.latestIndicators(sig.Symbol, now.Unix()+121) != nil {
		t.Fatal("stale")
	}
}
