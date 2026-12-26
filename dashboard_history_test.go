package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDashboardRecentHistory(t *testing.T) {
	// UTC 1월 1일, 한국 시간 1월 2일. 첫 집계일은 12월 4일이다.
	now := time.Date(2027, 1, 1, 15, 1, 0, 0, time.UTC)
	days := dashboardDays{}
	add := func(date string, pnl float64) {
		days.addTrade(todayTradeView{Date: date, Qty: 1, BuyPrice: 100, SellPrice: 100 + pnl, PnL: pnl, Status: "CLOSED"}, date)
	}
	add("2026-12-03", 50)
	add("2026-12-04", -10)
	add("2026-12-05", 30)
	add("2026-12-10", -25)
	add("2026-12-10", 5)
	add("2026-12-11", -10)
	add("2027-01-02", 0)
	add("2027-01-03", 90)
	days.day("2026-12-20").SellSignals++
	days.day("2026-12-21") // 기록 없는 조회일
	h := days.history(now)
	if len(h.Days) != 7 || h.Days[0].Date != "2027-01-02" || h.Days[1].SellSignals != 1 || h.Days[6].Date != "2026-12-03" {
		t.Fatalf("일자별 통계 오류: %+v", h.Days)
	}
	if len(h.Recent) != 30 || h.Recent[0].Date != "2026-12-04" || h.Recent[29].Date != "2027-01-02" ||
		h.Recent[0].CumulativePnL != -10 || h.Recent[2].CumulativePnL != 20 || h.Recent[2].SellCount != 0 ||
		h.Recent[6].RealizedPnL != -20 || h.Recent[29].CumulativePnL != -10 || h.Recent[29].SellCount != 1 {
		t.Fatalf("30일 추이 오류: %+v", h.Recent)
	}
	if h.SellCount != 6 || h.WinCount != 2 || h.LossCount != 3 || h.RealizedPnL != -10 || h.SoldCost != 600 || h.MaxDrawdown != 30 {
		t.Fatalf("기간 집계 오류: %+v", h)
	}
}

func TestDashboardHistoryMatchesDay(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	now := time.Now().In(kst)
	yesterday := now.AddDate(0, 0, -1)
	sold := time.Date(now.Year(), now.Month(), now.Day(), 0, 1, 0, 0, kst)
	buyDate, sellDate := yesterday.Format(time.DateOnly), now.Format(time.DateOnly)
	if err := st.saveTrades([]*TradeRecord{
		{ID: "overnight", Date: buyDate, Mode: "live", Qty: 2, BuyPrice: 100, Status: "CLOSED", SellTime: sold.Unix(), SellPrice: 110, PnL: 20},
		{ID: "legacy", Date: sellDate, Mode: "paper", Qty: 1, BuyPrice: 300, Status: "CLOSED", SellPrice: 295, PnL: -5},
		{ID: "open", Date: sellDate, Mode: "paper", Qty: 1, BuyPrice: 50, Status: "OPEN"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.saveSignals([]*SignalRecord{{Date: buyDate, Side: "BUY"}, {Date: sellDate, Side: "SELL"}}); err != nil {
		t.Fatal(err)
	}
	before, after := srv.buildTodayDataForDate(buyDate), srv.buildTodayDataForDate(sellDate)
	h := before.History
	if !reflect.DeepEqual(h, after.History) || len(h.Days) != 2 || *h.Days[0] != after.DaySummary || *h.Days[1] != before.DaySummary {
		t.Fatal("날짜를 바꿔도 누적 상세는 동일하고 일자별 통계는 조회일 요약과 일치해야 합니다")
	}
	buy, sell := h.Days[1], h.Days[0]
	if buy.BuyCount != 1 || buy.OpenCount != 1 || buy.SellCount != 0 || buy.BuySignals != 1 ||
		sell.TradeCount != 3 || sell.OpenCount != 1 || sell.BuyAmount != 350 || sell.SellAmount != 515 || sell.SellSignals != 1 ||
		sell.ReturnRate != 3 || h.RealizedPnL != 15 || h.SoldCost != 500 || h.SellCount != 2 || h.WinCount != 1 || h.LossCount != 1 {
		t.Fatal(buy, sell, h)
	}
}

func TestDashboardHistoryEmpty(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	h := srv.buildTodayData().History
	if h.Days == nil || len(h.Days) != 0 || len(h.Recent) != 30 || h.SellCount != 0 || h.MaxDrawdown != 0 {
		t.Fatal(h)
	}
	html := renderTodayHTML("{}")
	for _, id := range []string{"historyBtn", "historyDialog", "trendSummary", "trendPlot", "historyRows", "historyRecent", "daySection"} {
		if strings.Count(html, `id="`+id+`"`) != 1 {
			t.Fatal(id)
		}
	}
}
