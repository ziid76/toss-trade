package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIndependentUniverseAndReturns(t *testing.T) {
	_, s := testEngine(t)
	day := "2026-12-18"
	raw := "PICK|005930|삼성전자|KOSPI\nPICK|000660|SK하이닉스|KOSPI"
	r := morningReport{Date: day, Status: "검토 완료", Text: raw, Picks: parsePicks(raw), Links: []string{"https://example.org"}}
	cfg := &Config{TradingSet: true, Trading: defaultTrading()}
	cfg.Trading.Mode = "paper"
	c := gptSettings{MorningInclude: true, Key: "test", MorningModel: "model"}
	if s.saveConfig(cfg) != nil || writeJSONAtomic(s.path("morning.json"), r) != nil || writeJSONAtomic(s.path("gpt.json"), c) != nil {
		t.Fatal("setup")
	}
	// 종목 정보로 확인되기 전에는 GPT 후보를 편입하지 않습니다.
	if len(s.effectiveUniverse(day)) != 0 {
		t.Fatal("unverified picks included")
	}
	ok := stockInfo{Market: "KOSPI", Type: "STOCK", Common: true, Active: true, Turnover: 5e9, TurnoverSet: true}
	rows := map[string]stockInfo{"005930": ok, "000660": ok}
	for sym, name := range map[string]string{"005930": "삼성전자", "000660": "SK하이닉스"} {
		info := rows[sym]
		info.Name = name
		rows[sym] = info
	}
	if writeJSONAtomic(s.path("stock-info.json"), stockInfoFile{Day: day, Rows: rows}) != nil {
		t.Fatal("stock info")
	}
	for name, bad := range map[string]stockInfo{
		"이름 불일치": {Name: "삼성전자우", Market: "KOSPI", Type: "STOCK", Common: true, Active: true, Turnover: 5e9, TurnoverSet: true},
		"ETF":    {Name: "삼성전자", Market: "KOSPI", Type: "ETF", Active: true, Turnover: 5e9, TurnoverSet: true},
		"거래정지":   {Name: "삼성전자", Market: "KOSPI", Type: "STOCK", Common: true, Active: true, Suspended: true, Turnover: 5e9, TurnoverSet: true},
		"시장 불일치": {Name: "삼성전자", Market: "KOSDAQ", Type: "STOCK", Common: true, Active: true, Turnover: 5e9, TurnoverSet: true},
		"거래대금":   {Name: "삼성전자", Market: "KOSPI", Type: "STOCK", Common: true, Active: true, Turnover: 1e8, TurnoverSet: true},
	} {
		if pickProblem(pick{"005930", "삼성전자", "KOSPI"}, bad, true) == "" {
			t.Fatal("accepted bad pick: " + name)
		}
	}
	if got := parsePicks("PICK|005930|삼성전자|KOSPI\n본문\nPICK|000660|SK하이닉스|KOSPI"); len(got) != 1 {
		t.Fatal("PICK line in the body was accepted")
	}
	if !slices.Equal(s.effectiveUniverse(day), []string{"005930", "000660"}) || len(s.effectiveUniverse("2026-12-19")) > 0 {
		t.Fatal("independence or expiry")
	}
	cfg.Trading.Mode = "live"
	s.saveConfig(cfg)
	if len(s.effectiveUniverse(day)) != 0 {
		t.Fatal("no live opt in")
	}
	c.MorningLive = true
	writeJSONAtomic(s.path("gpt.json"), c)
	s.saveCandidates(&CandidatesData{Date: day, Candidates: []Candidate{{Symbol: "005930"}, {Symbol: "035420"}}})
	if len(s.effectiveUniverse(day)) != 3 || s.origins(day)["005930"] != "공동" {
		t.Fatal("overlap")
	}
	for _, hr := range []int{9, 15} {
		min := 10
		if hr == 15 {
			min = 15
		}
		now := time.Date(2026, 12, 18, hr, min, 0, 0, kst)
		s.sampleDay(now, map[string]float64{"005930": 100 + float64(hr-9)}, map[string]string{"005930": now.Format(time.RFC3339)})
	}
	if !strings.Contains(s.performancePanel(), "+6.00%") {
		t.Fatal(s.performancePanel())
	}
	if parsePicks("PICK|00593x|삼성") != nil || parsePicks("005930 삼성") != nil {
		t.Fatal("unsafe pick")
	}
}
func TestMultiSellAPI(t *testing.T) {
	e, s := testEngine(t)
	s.saveConfig(&Config{ProxyToken: "test"})
	now := time.Now().In(kst)
	now = time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, kst)
	st := newState()
	set := defaultTrading()
	set.Mode = "paper"
	set.RequireMuse = true
	prices := map[string]float64{"005930": 100, "000660": 100}
	for sym := range prices {
		st.Positions = append(st.Positions, &Position{Symbol: sym, EntryPrice: 100, Mode: "paper", EntryTime: now.Unix() - 901, Date: now.Format("2006-01-02"), Qty: 2})
	}
	e.periodicExit(st, set, prices, now)
	if len(st.sells()) != 2 || len(s.loadSignals()) != 2 {
		t.Fatal(st.sells())
	}
	a, b := st.sells()[0], st.sells()[1]
	a.ExpiresAt = time.Now().Unix() + 86400
	b.ExpiresAt = a.ExpiresAt
	if s.saveState(st) != nil {
		t.Fatal("state")
	}
	if len(museRequest(t, s, "test", "", "")["pendingSells"].([]any)) != 2 {
		t.Fatal("api")
	}
	museRequest(t, s, "test", b.ID, "sell")
	museRequest(t, s, "test", a.ID, "hold")
	st = s.loadState()
	if st.sellByID(a.ID).MuseAction != "hold" || st.sellByID(b.ID).MuseAction != "sell" {
		t.Fatal("decision collision")
	}
	st.findPosition(b.Symbol).PeriodicSell = b.CreatedAt - 1 // 직전 검토에서 이미 매도 판정을 받은 상태
	p := e.periodicExit(st, set, prices, now.Add(time.Minute))
	if p == nil || p.Symbol != b.Symbol {
		t.Fatal("wrong sell")
	}
	st.removePosition(p.Symbol)
	if st.sellByID(b.ID) != nil {
		t.Fatal("stale")
	}
}
func TestAfterPartial(t *testing.T) {
	e, s := testEngine(t)
	now := time.Now().In(kst)
	s.saveTrades([]*TradeRecord{{Status: "OPEN", Symbol: "005930", Mode: "paper", Origin: "GPT", Qty: 3, BuyPrice: 90, Date: now.Format("2006-01-02")}})
	e.closeOpenTrades("005930", "부분 익절", 1, 100, 0, 0)
	rows := s.loadTrades()
	if len(rows) != 2 || rows[0].Follow != nil || rows[1].Origin != "GPT" || rows[1].Follow.Base != 100 {
		t.Fatal(rows)
	}
	f := rows[1].Follow
	// 관측 시점 밖의 시세는 시점별 가격을 채우지 않고 최고·최저가만 갱신합니다.
	if !f.observe(f.At+299, 99) || f.observe(f.At+420, 99) || f.Prices != [4]float64{} || f.Low != 99 || f.High != 99 {
		t.Fatal("out of window", f)
	}
	for i, d := range horizons {
		if !f.observe(f.At+d, 101+float64(i)) || f.observe(f.At+d+1, 100) {
			t.Fatal("first only")
		}
	}
	if f.Prices != [4]float64{101, 102, 103, 104} || f.High != 104 || f.Low != 99 {
		t.Fatal(f)
	}
	if f.observe(f.At+followWindow, 200) || f.High != 104 {
		t.Fatal("after window", f)
	}
}
