package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStockTimeline(t *testing.T) {
	_, s := testEngine(t)
	day := "2026-12-29"
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, kst).Unix()
	data := fmt.Sprintf("{\"t\":%d,\"qt\":%d,\"s\":\"X\",\"p\":108}\n{\"t\":%d,\"s\":\"X\",\"p\":99}\n", at+301, at+300, at-86400)
	if err := os.WriteFile(s.candLogFile(day), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	s.saveModelJudgments([]*ModelJudgment{{DecisionID: "a", Model: "muse", Action: "approve", ReceivedAt: at + 2}, {DecisionID: "a", Model: "b", Action: "hold", ReceivedAt: at + 2}})
	trades := []todayTradeView{{Symbol: "X", BuyTimeUnix: at + 5, BuyPrice: 100, Status: "CLOSED", SellUnix: at + 100, SellPrice: 110}}
	signals := []*SignalRecord{
		{Symbol: "X", Date: day, CreatedAt: at + 90, Side: "SELL", FinalDecision: "sell", DecisionAt: at + 95},
		{Symbol: "X", Date: day, CreatedAt: at, ID: "a", FinalDecision: "approve"},
		{Symbol: "X", Date: day, CreatedAt: at + 60, Side: "SELL", FinalDecision: "hold", DecisionAt: at + 61},
	}
	c := s.stockTimelines(day, trades, signals)["X"]
	if len(c.Prices) != 1 || c.Prices[0] != [2]float64{32700, 108} {
		t.Fatal(c.Prices)
	}
	want := []string{"최초 매수 신호", "AI · muse", "AI · b", "매수 체결", "매도 신호", "매도 판단 · 보유", "매도 신호", "매도 판단 · 매도", "매도 체결", "매수 판단"}
	if len(c.Events) != len(want) {
		t.Fatal(c.Events)
	}
	for i, p := range want {
		if !strings.HasPrefix(c.Events[i].Label, p) {
			t.Fatal(c.Events)
		}
	}
	if c.Events[9].At != -1 || c.Events[5].At != 32461 {
		t.Fatal(c.Events)
	}
}
