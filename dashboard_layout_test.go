package main

import (
	"strings"
	"testing"
	"time"
)

func TestDashboardRecommendationsByDate(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	now := time.Now().In(kst)
	day, prev := now.Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
	cand := &CandidatesData{Date: day, Candidates: []Candidate{
		{Symbol: "005930", Name: "삼성전자", Reason: "거래량 증가"},
		{Symbol: "005930", Name: "삼성전자"},
		{Symbol: "000660", Name: "SK하이닉스"},
	}}
	if err := st.saveCandidates(cand); err != nil {
		t.Fatal(err)
	}
	save := func(name string, data any) {
		t.Helper()
		if err := writeJSONAtomic(st.path(name), data); err != nil {
			t.Fatal(err)
		}
	}
	report := morningReport{Date: day, Status: morningDone, Picks: []pick{{"005930", "삼성전자", "KOSPI"}, {"005380", "현대차", "KOSPI"}}}
	save("morning.json", report)
	d := srv.buildTodayData()
	if len(d.Recommendations) != 3 || d.Recommendations[0].Source != "공동" || d.Recommendations[0].Reason != "거래량 증가" ||
		d.Recommendations[1].Source != "Muse" || d.Recommendations[2].Source != "GPT" || d.Recommendations[2].SignalLabel != "미편입" ||
		!strings.Contains(d.Recommendations[2].Verification, "검증 대기") || strings.Contains(d.MorningHTML, "morning-list") {
		t.Fatalf("%+v", d.Recommendations)
	}
	report.Date = prev
	report.Picks = report.Picks[:1]
	save("morning-"+prev+".json", report)
	save("baskets.json", []basket{{Day: prev, Rows: map[string]*sample{"005930": {Source: "Muse"}, "035420": {Source: "Muse"}}}})
	past := srv.buildTodayDataForDate(prev)
	if len(past.Recommendations) != 2 || past.Recommendations[0].Source != "공동" || past.Recommendations[1].Symbol != "035420" {
		t.Fatal(past.Recommendations)
	}
	for _, row := range past.Recommendations {
		if row.Price != 0 || row.HasMetrics || row.SignalLabel != "" || row.Verification != "" {
			t.Fatal(row)
		}
	}
	if len(srv.buildTodayDataForDate(now.AddDate(0, 0, -2).Format(time.DateOnly)).Recommendations) != 0 {
		t.Fatal("current recommendations leaked into history")
	}
}

func TestDashboardSeparatesDailyFromLifetime(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	buy := krxTime(t, "2026-12-17 10:15")
	sell := krxTime(t, "2026-12-18 11:15")
	if err := st.saveTrades([]*TradeRecord{
		{ID: "overnight", Date: buy.Format(time.DateOnly), Symbol: "005930", Qty: 2, BuyTime: buy.Unix(), BuyPrice: 100, SellTime: sell.Unix(), SellPrice: 110, Status: "CLOSED", PnL: 20, ReturnRate: .1},
		{ID: "other", Date: "2026-12-16", Symbol: "000660", Qty: 1, BuyTime: buy.AddDate(0, 0, -1).Unix(), BuyPrice: 100, SellTime: buy.AddDate(0, 0, -1).Unix() + 600, SellPrice: 95, Status: "CLOSED", PnL: -5},
	}); err != nil {
		t.Fatal(err)
	}
	before := srv.buildTodayDataForDate("2026-12-17")
	after := srv.buildTodayDataForDate("2026-12-18")
	for _, d := range []todayDashboardData{before, after} {
		if d.CumRealizedPnL != 15 || d.ClosedCount != 2 || len(d.Trades) != 2 || len(d.DayTrades) != 1 {
			t.Fatal(d)
		}
	}
	if before.DaySummary.BuyAmount != 200 || before.DaySummary.OpenCount != 1 || before.DaySummary.RealizedPnL != 0 || before.DayTrades[0].Status != "OPEN" || before.DayTrades[0].SellTime != "" || before.DayTrades[0].PnL != 0 {
		t.Fatal(before.DaySummary, before.DayTrades)
	}
	if after.DaySummary.BuyCount != 0 || after.DaySummary.SellAmount != 220 || after.DaySummary.RealizedPnL != 20 || after.DaySummary.ReturnRate != 10 || after.DayTrades[0].Status != "CLOSED" {
		t.Fatal(after.DaySummary, after.DayTrades)
	}
	html := renderTodayHTML("{}")
	for _, id := range []string{"allTitle", "dayTitle", "positionsPanel", "tradeScope", "tradeContainer", "picksView", "signalsView", "morningDashboard"} {
		if strings.Count(html, `id="`+id+`"`) != 1 {
			t.Fatal(id)
		}
	}
	for _, old := range []string{"dayTradeContainer", "trade-cards", "Muse 후보 목록", "오늘 실현 "} {
		if strings.Contains(html, old) {
			t.Fatal(old)
		}
	}
}
