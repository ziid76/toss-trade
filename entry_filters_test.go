package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEntryFilterSettings(t *testing.T) {
	set := defaultTrading()
	if set.minAtrPct() != 0.5 || set.AllowFailedSignal || !set.reviewBuys() {
		t.Fatalf("defaults: %v %v %v", set.minAtrPct(), set.AllowFailedSignal, set.reviewBuys())
	}
	set.MinAtrPct = floatPtr(0)
	set.SkipBuyReview = true
	set = normalizeTrading(set)
	if set.minAtrPct() != 0 || set.reviewBuys() || !set.RequireMuse {
		t.Fatal("zero must turn the floor off and skipping buys must keep sell reviews on")
	}
	set.MinAtrPct = floatPtr(9)
	if normalizeTrading(set).minAtrPct() != 3 {
		t.Fatal("floor is capped at 3%")
	}
	q := &Indicators{Values: map[string]float64{"atr_pct": 0.31}}
	set = defaultTrading()
	if atr, low := lowVolatility(set, q); !low || atr != 0.31 {
		t.Fatal("0.31% is below the 0.5% floor")
	}
	q.Values["atr_pct"] = 0.5
	if _, low := lowVolatility(set, q); low {
		t.Fatal("the floor itself passes")
	}
	if _, low := lowVolatility(set, nil); low {
		t.Fatal("missing indicators must not block")
	}
	if !strings.Contains(set.rulesSummary(), "1분 ATR 0.5% 이상") || !strings.Contains(set.rulesSummary(), "당일 실패 신호 종목 차단") {
		t.Fatal(set.rulesSummary())
	}
}

// 하락 중 반등: 최근 12분은 올랐어도 30분 전보다 낮거나 분봉 변화율이 음수이면 신호를 내지 않습니다.
func TestReversalBlocked(t *testing.T) {
	now := int64(100000)
	falling := [][2]float64{}
	for i := int64(34); i >= 0; i-- { // 34분 전 3,000원에서 12분 전 2,855원까지 내린 뒤 2,885원으로 반등
		price := 2855.0
		if i > 12 {
			price = 2855 + float64(i-12)*6.6
		}
		falling = append(falling, [2]float64{float64(now - i*60), price})
	}
	if tr, ok := trendChange(falling, 2885, now); !ok || tr >= 0 {
		t.Fatalf("bounce inside a decline must read as down: %v %v", tr, ok)
	}
	if m, _, _ := entryMetrics(falling, 2885, now, defaultTrading()); m < 0.01 {
		t.Fatalf("the 12-minute momentum reads this bounce as a rise: %v", m)
	}
	if tr, ok := trendChange(falling[20:], 2885, now); !ok || tr <= 0 { // 장 초반: 14분 전 표본이 가장 오래된 값
		t.Fatalf("early session compares with the oldest sample: %v %v", tr, ok)
	}
	if _, ok := trendChange(falling[30:], 2885, now); ok {
		t.Fatal("under 12 minutes of history is unknown")
	}
	set := defaultTrading()
	q := &Indicators{Values: map[string]float64{"atr_pct": 1.38, "rvol5": 2, "roc15_pct": -1.04, "roc30_pct": -2.22}}
	if note, down := reversing(set, q); !down || note != "분봉 15분 -1.04% 30분 -2.22%" {
		t.Fatalf("%q %v", note, down)
	}
	q.Values["roc15_pct"], q.Values["roc30_pct"] = 0.5, 0.1
	if _, down := reversing(set, q); down {
		t.Fatal("rising on both horizons must pass")
	}
	delete(q.Values, "roc30_pct")
	if _, down := reversing(set, q); down {
		t.Fatal("a missing horizon is not judged")
	}
	q.Values["roc30_pct"] = -0.72
	e, s := testEngine(t)
	wall := time.Now().In(kst)
	q.At = wall.Unix()
	s.quant.Store("211270", q)
	st := newState()
	if best, _ := e.screenSignals(&Config{}, st, set, []entrySignal{{symbol: "211270", price: 13820, momentum: 0.0125, avg30: 13810}}, map[string]string{}, "live", 500000, wall); best != nil || st.Cooldown["211270"] == 0 {
		t.Fatal("reversal must not signal")
	}
	if rows := s.loadSignals(); len(rows) != 1 || rows[0].FinalDecision != filteredDecision || !strings.Contains(rows[0].OrderStatus, "하락 중 반등: 분봉 15분 +0.50% 30분 -0.72%") {
		t.Fatalf("%+v", rows)
	}
	set.AllowReversalSignal = true
	if best, _ := e.screenSignals(&Config{}, newState(), set, []entrySignal{{symbol: "211270", price: 13820, momentum: 0.0125, avg30: 13810}}, map[string]string{}, "live", 500000, wall); best == nil {
		t.Fatal("option off must pass")
	}
}

func TestFailedSignals(t *testing.T) {
	got := failedSignals([]*SignalRecord{
		{Symbol: "111111", Side: "BUY", Date: "2026-12-23", Outcome: "SL"},
		{Symbol: "222222", Side: "BUY", Date: "2026-12-23", Outcome: "TP"},
		{Symbol: "333333", Side: "BUY", Date: "2026-12-22", Outcome: "SL"},
		{Symbol: "444444", Side: "SELL", Date: "2026-12-23", Outcome: "SL"},
		nil,
	}, "2026-12-23")
	if len(got) != 1 || !got["111111"] {
		t.Fatal(got)
	}
}

// 모멘텀 1위가 변동성 하한에 못 미치면 기록만 남기고 다음 순위 종목을 고릅니다.
func TestScreenSignalsSkipsQuietSymbol(t *testing.T) {
	e, s := testEngine(t)
	now := time.Now().In(kst)
	s.quant.Store("111111", &Indicators{At: now.Unix(), Values: map[string]float64{"atr_pct": 0.3}})
	s.quant.Store("222222", &Indicators{At: now.Unix(), Values: map[string]float64{"atr_pct": 0.8}})
	st := newState()
	found := []entrySignal{{symbol: "222222", price: 20000, momentum: 0.01, avg30: 19900, deviation: 0.005}, {symbol: "111111", price: 10000, momentum: 0.02, avg30: 9950, deviation: 0.005}}
	best, q := e.screenSignals(&Config{}, st, defaultTrading(), found, map[string]string{}, "paper", 1000000, now)
	if best == nil || best.symbol != "222222" || q == nil || q.Values["atr_pct"] != 0.8 {
		t.Fatalf("picked %+v", best)
	}
	rows := s.loadSignals()
	if len(rows) != 1 || rows[0].Symbol != "111111" || rows[0].FinalDecision != filteredDecision || rows[0].Outcome != "PENDING" || rows[0].QtyEst != 99 || !strings.Contains(rows[0].OrderStatus, "0.30% < 0.5%") {
		t.Fatalf("filtered record: %+v", rows)
	}
	if st.Cooldown["111111"] != now.Unix()+600 || st.Cooldown["222222"] != 0 {
		t.Fatal(st.Cooldown)
	}
	// 하한을 끄면 모멘텀 1위를 그대로 고릅니다.
	off := defaultTrading()
	off.MinAtrPct = floatPtr(0)
	if best, _ := e.screenSignals(&Config{}, newState(), off, found, map[string]string{}, "paper", 1000000, now); best == nil || best.symbol != "111111" {
		t.Fatalf("floor off: %+v", best)
	}
	// 거래량 하한도 신호 시점에 걸러 모델 판단으로 넘기지 않습니다.
	s.quant.Store("555555", &Indicators{At: now.Unix(), Values: map[string]float64{"atr_pct": 0.9, "rvol5": 0.88}})
	thin := newState()
	if best, _ := e.screenSignals(&Config{}, thin, defaultTrading(), []entrySignal{{symbol: "555555", price: 1000, momentum: 0.01, avg30: 990}}, map[string]string{}, "paper", 1000000, now); best != nil || thin.Cooldown["555555"] == 0 {
		t.Fatal("thin volume must not signal")
	}
	if rows := s.loadSignals(); !strings.Contains(rows[len(rows)-1].OrderStatus, "거래량 하한 미달") || rows[len(rows)-1].FinalDecision != filteredDecision {
		t.Fatalf("%+v", rows[len(rows)-1])
	}
	// ATR을 모르는 종목은 신호를 보류합니다(기록·쿨다운 없이 다음 틱에 재확인). 하한을 끄면 통과합니다.
	unknown, before := newState(), len(s.loadSignals())
	quiet := []entrySignal{{symbol: "333333", price: 1000, momentum: 0.01, avg30: 990}}
	if best, _ := e.screenSignals(&Config{}, unknown, defaultTrading(), quiet, map[string]string{}, "paper", 1000000, now); best != nil || unknown.Cooldown["333333"] != 0 || len(s.loadSignals()) != before || !strings.Contains(unknown.LastBlock, "ATR을 확인하지 못해") {
		t.Fatalf("unknown volatility must hold: %+v %q", best, unknown.LastBlock)
	}
	if best, _ := e.screenSignals(&Config{}, newState(), off, quiet, map[string]string{}, "paper", 1000000, now); best == nil {
		t.Fatal("floor off must not need ATR")
	}
}

func TestCandidateLogAndLatestPrice(t *testing.T) {
	e, s := testEngine(t)
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, kst)
	day, at := now.Format("2006-01-02"), now.Unix()
	if s.saveCandidates(&CandidatesData{Date: day, Candidates: []Candidate{{Symbol: "111111", Market: "KOSPI"}, {Symbol: "222222", Market: "KOSPI"}, {Symbol: "333333", Market: "KOSDAQ"}, {Symbol: "444444", Market: "KOSPI"}}}) != nil {
		t.Fatal("candidates")
	}
	st := newState()
	st.Date = day
	path := func(from, to float64) [][2]float64 {
		pts := [][2]float64{}
		for i := int64(20); i >= 1; i-- {
			pts = append(pts, [2]float64{float64(at - i*60), from})
		}
		return append(pts, [2]float64{float64(at), to})
	}
	st.Snapshots["111111"] = path(10000, 10100) // +1.0%: 조건 충족
	st.Snapshots["222222"] = path(10000, 10010) // +0.1%: 모멘텀 하한 미달
	st.Snapshots["444444"] = path(10000, 10090) // +0.9%: 오늘 실패 신호가 있어 차단
	st.Cooldown["333333"] = at + 300
	st.IndexQuotes = map[string]*IndexQuote{"KOSPI": {Symbol: "KOSPI", OK: true, ChangeRate: -0.42, FetchedAt: at - 30}}
	s.saveSignals([]*SignalRecord{{ID: "x", Symbol: "444444", Side: "BUY", Date: day, Outcome: "SL", SignalPrice: 10000}})
	set := defaultTrading()
	set.Mode = "paper"
	st.DayHigh = map[string]float64{"111111": 10200}
	stamps := map[string]string{"111111": now.Add(-3 * time.Second).Format(time.RFC3339), "222222": now.Add(-2 * time.Hour).Format(time.RFC3339)}
	e.logCandidates(st, set, map[string]float64{"111111": 10100, "222222": 10010, "333333": 5000, "444444": 10090}, stamps, now)
	e.logCandidates(st, set, map[string]float64{"111111": 10100}, nil, now.Add(18*time.Hour)) // 장외 시각은 기록하지 않습니다
	srv := &server{store: s, engine: e}
	out, err := srv.candidateLog(map[string]any{"date": day}, day)
	if err != nil || out["total"] != 4 {
		t.Fatalf("%v %v", err, out)
	}
	states := map[string]string{}
	for _, row := range out["rows"].([]map[string]any) {
		states[row["symbol"].(string)] = row["state"].(string)
		if row["symbol"] == "111111" && (row["quoteTime"] != "10:29:57" || row["staleQuote"] != false || row["dayHigh"] != 10200.0 || row["fromHighPct"] != -0.98 || row["trend30Pct"] != 1.0) {
			t.Fatalf("quote time and trend: %v", row)
		}
		if row["symbol"] == "222222" && row["staleQuote"] != true {
			t.Fatalf("stale quote not flagged: %v", row)
		}
		if row["symbol"] == "111111" && (row["rank"] != 1 || row["momentumPct"] != 1.0 || row["indexChangePct"] != -0.42 || row["time"] != "10:30:00") {
			t.Fatalf("eligible row: %v", row)
		}
	}
	if states["111111"] != "eligible" || states["222222"] != "mom_low" || states["333333"] != "cooldown" || states["444444"] != "failed_signal" {
		t.Fatal(states)
	}
	one, _ := srv.candidateLog(map[string]any{"date": day, "state": "eligible", "from": "10:00", "to": "11:00"}, day)
	if one["total"] != 1 || !strings.HasPrefix(candidateCSV(one), "date,time,quoteTime,") || !strings.Contains(candidateCSV(one), day+",10:30:00,10:29:57,3,false,111111,") {
		t.Fatalf("%v\n%s", one, candidateCSV(one))
	}
	if _, err := srv.candidateLog(map[string]any{"state": "nope"}, day); err == nil {
		t.Fatal("bad state accepted")
	}
	page, _ := srv.candidateLog(map[string]any{"date": day, "limit": "2"}, day)
	if page["returned"] != 2 || page["nextOffset"] != 2 {
		t.Fatalf("paging: %v %v", page["returned"], page["nextOffset"])
	}

	// 신호 조회에 최신가와 조회 시각이 함께 나옵니다.
	st.PendingDecision = &PendingDecision{ID: "d1", Symbol: "111111", Price: 10000, Avg30: 9990, CreatedAt: at, ExpiresAt: at + 600}
	if s.saveState(st) != nil || s.saveConfig(&Config{ProxyToken: "mock"}) != nil {
		t.Fatal("save")
	}
	get := httptest.NewRequest("GET", "/state", nil)
	get.Header.Set("X-Proxy-Token", "mock")
	w := httptest.NewRecorder()
	srv.handleState(w, get)
	pd := asMap(asMap(decodeJSON(t, w.Body.String()))["pendingDecision"])
	if toString(pd["currentPrice"]) != "10100" || toString(pd["priceChangePct"]) != "1" || toString(pd["priceFetchedAt"]) != now.Format(time.RFC3339) {
		t.Fatalf("latest price: %v", pd)
	}
}
