package main

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func replayFixture(t *testing.T, prices []float64, signalIndex int, high float64) (*store, todayTradeView, *SignalRecord, []candRow) {
	t.Helper()
	_, s := testEngine(t)
	day := "2026-12-29"
	start := time.Date(2026, 12, 29, 9, 11, 2, 0, kst).Unix()
	var rows []candRow
	for i, p := range prices {
		at := start + int64(i)*60
		high = math.Max(high, p)
		rows = append(rows, candRow{Symbol: "X", T: at, Quote: at - 1, High: high, Price: p})
	}
	sig := &SignalRecord{ID: "entry", Side: "BUY", Mode: "live", Symbol: "X", Date: day, CreatedAt: rows[signalIndex].T, SignalPrice: prices[signalIndex]}
	tr := todayTradeView{ID: "trade", EntryID: sig.ID, Date: day, Mode: "live", Symbol: sig.Symbol, Qty: 1, BuyPrice: sig.SignalPrice, BuyTimeUnix: sig.CreatedAt + 120, Status: "OPEN"}
	return s, tr, sig, rows
}

func replayRows(t *testing.T, s *store, tr todayTradeView, sig *SignalRecord, rows []candRow, extra ...*SignalRecord) tradeComparison {
	t.Helper()
	f, err := os.Create(s.candLogFile(tr.Date))
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	timeline := s.stockTimelines(tr.Date, []todayTradeView{tr}, append([]*SignalRecord{sig}, extra...))[tr.Symbol]
	if len(timeline.Comparisons) != 1 {
		t.Fatal(timeline)
	}
	return timeline.Comparisons[0]
}

func TestReplayPeakAndRebound(t *testing.T) {
	s, tr, sig, rows := replayFixture(t, []float64{162700, 163000, 163400, 163700, 163600, 163000, 162400}, 3, 163100)
	tr.Status, tr.SellUnix, tr.PnL = "CLOSED", tr.BuyTimeUnix+2400, -123
	c := replayRows(t, s, tr, sig, rows)
	if c.Status != "미진입" || c.SimPnL == nil || *c.SimPnL != 0 || c.ActualPnL == nil || *c.ActualPnL != -123 || len(c.Events) != 2 || c.Events[1].At != 9*3600+17*60+2 {
		t.Fatal(c)
	}
	rows[5].Quote -= 120
	if c := replayRows(t, s, tr, sig, rows); c.SimPnL != nil || !strings.Contains(c.Status, "부족") {
		t.Fatal(c)
	}

	s, tr, sig, rows = replayFixture(t, []float64{99, 99.4, 99.8, 100, 99.5, 99.9, 100.2, 100.5, 100.6, 96}, 3, 99)
	c = replayRows(t, s, tr, sig, rows)
	if c.ActualPnL != nil || c.SimPnL == nil || c.Events[2].Price != paperBuyPrice(100.5) || c.Events[3].Detail != "손절" {
		t.Fatal(c)
	}
	rows[3].Ind = map[string]float64{"rvol5": 1.5}
	rows[6].Ind = map[string]float64{"rvol5": 0.8}
	if c := replayRows(t, s, tr, sig, rows); c.Status != "미진입" || !strings.Contains(c.Events[1].Detail, "거래량") {
		t.Fatal(c)
	}
}

func TestReplayTrailingRecovery(t *testing.T) {
	s, tr, sig, rows := replayFixture(t, []float64{201500, 200500, 201500, 202000, 202000, 202000, 203000, 208000, 211500, 209750, 208500, 210000, 212500, 213000, 213000, 211500, 210000, 209500}, 0, 204000)
	tr.Status, tr.SellUnix, tr.SellReason, tr.SellPrice = "CLOSED", rows[12].T, "트레일링 매도", 209500
	c := replayRows(t, s, tr, sig, rows)
	if c.SimPnL == nil || len(c.Stops) < 8 || len(c.Events) != 5 || !strings.Contains(c.Events[3].Label, "1회 유예") || c.Events[4].Price != paperSellPrice(210000) {
		t.Fatal(c)
	}
	if c.Stops[1][1] >= 211500*0.99 {
		t.Fatal("did not expand trailing width")
	}
	for i := 1; i < len(c.Stops); i++ {
		if c.Stops[i][1] < c.Stops[i-1][1] {
			t.Fatal("lowered floor")
		}
	}
	want := math.Round(paperSellPrice(210000)*(1-sellTaxRate-commissionRate) - 201500*(1+commissionRate))
	if *c.SimPnL != want {
		t.Fatal(c)
	}
	rows[11].Price = 190000
	c = replayRows(t, s, tr, sig, rows)
	if c.Events[len(c.Events)-1].Kind != "simSell" || c.Events[len(c.Events)-1].Price != paperSellPrice(190000) {
		t.Fatal(c)
	}
	rows[11].Quote = rows[10].Quote
	if c := replayRows(t, s, tr, sig, rows); c.SimPnL != nil {
		t.Fatal(c)
	}
}

func TestReplayVotesAndCausality(t *testing.T) {
	s, tr, sig, rows := replayFixture(t, []float64{100, 100, 100, 100, 100, 100, 103, 101.9, 102.01, 100}, 0, 105)
	sell := &SignalRecord{Side: "SELL", ID: "exit", EntryID: sig.ID, Symbol: tr.Symbol, Date: tr.Date, CreatedAt: rows[7].T}
	put := func(v map[string]flowVote) {
		if err := writeJSONAtomic(s.flowFile(tr.Date), v); err != nil {
			t.Fatal(err)
		}
	}
	buyVote := flowVote{At: sig.CreatedAt + 1, Done: sig.CreatedAt + 5, Action: "reject"}
	put(map[string]flowVote{sig.ID: buyVote})
	if c := replayRows(t, s, tr, sig, rows, sell); c.Status != "미진입" || c.Events[0].Kind != "simAI" {
		t.Fatal(c)
	}
	buyVote.Done = tr.BuyTimeUnix + 1
	for i := range rows {
		rows[i].Price *= 100
		rows[i].High *= 100
	}
	tr.BuyPrice, sig.SignalPrice = 10000, 10000
	rows[7].Price = 10140
	rows[8].Price = 10182
	vote := flowVote{At: sell.CreatedAt + 1, Done: sell.CreatedAt + 7, Action: "hold"}
	put(map[string]flowVote{sig.ID: buyVote, sell.ID: vote})
	c := replayRows(t, s, tr, sig, rows, sell)
	if c.SimPnL == nil || c.Events[len(c.Events)-1].Price != paperSellPrice(10000) {
		t.Fatal(c)
	}
	vote.Done = rows[8].T + 1
	put(map[string]flowVote{sell.ID: vote})
	c = replayRows(t, s, tr, sig, rows, sell)
	if c.SimPnL == nil || c.Events[len(c.Events)-1].Price != paperSellPrice(10182) {
		t.Fatal(c)
	}
}
