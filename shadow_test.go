package main

import (
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSameDayEntryGate(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	st.Date = "2026-12-21"
	set := defaultTrading()
	if err := s.saveTrades([]*TradeRecord{{Symbol: "A", Mode: "live", Qty: 2, Date: st.Date, Status: "CLOSED", SellReason: "익절"}}); err != nil {
		t.Fatal(err)
	}
	if e.reentryBlocked(st, set, "paper", "A") || !e.reentryBlocked(st, set, "live", "A") {
		t.Fatal("mode or migration")
	}
	if !strings.Contains(e.executeEntry(nil, st, set, "", nil, "A", 100, "live", 0), "재진입 제한") {
		t.Fatal("order gate")
	}
	e.finalizeBuy(st, "B", "paper", "", 0, 100, 0)
	if e.reentryBlocked(st, set, "paper", "B") {
		t.Fatal("unfilled")
	}
	e.finalizeBuy(st, "B", "paper", "", 1, 100, 0)
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	st = s.loadState()
	if !e.reentryBlocked(st, set, "paper", "B") {
		t.Fatal("restart")
	}
	set.AllowSameDayReentry = true
	if e.reentryBlocked(st, set, "live", "A") {
		t.Fatal("opt out")
	}
	st.Date = "2026-12-22"
	st.Entered = nil
	if e.reentryBlocked(st, defaultTrading(), "live", "A") {
		t.Fatal("next day")
	}
}

func TestShadowExitAndComparison(t *testing.T) {
	tr := &TradeRecord{BuyTime: 600, BuyPrice: 10000, Qty: 10, Mode: "live", Status: "OPEN", Shadow: &shadowReview{}}
	r := tr.Shadow
	for i, p := range []float64{10100, 10095, 10085, 10080, 10070, 10065, 10055} {
		at := int64(900 + i*60)
		detail := r.sample(tr, shadowQuote{at, p}, at, .02)
		if (detail != "") != (i >= 5) {
			t.Fatalf("review %d %s", i, detail)
		}
		if detail != "" {
			r.Votes = append(r.Votes, shadowVote{At: at})
			r.resolve(opinion{"sell", "weak"}, nil, at+3)
		}
		if r.Fill != nil {
			t.Fatal("lookahead")
		}
	}
	r.sample(tr, shadowQuote{1265, 10060}, 1265, .02)
	if r.Fill != nil {
		t.Fatal("same minute")
	}
	r.sample(tr, shadowQuote{1320, 10050}, 1320, .02)
	if r.Fill == nil || r.Fill.Price != paperSellPrice(10050) {
		t.Fatal("missing next quote")
	}
	rows := []*TradeRecord{tr, {Mode: "live", Status: "CLOSED", PnL: 55, Shadow: &shadowReview{}}, {Mode: "paper", Status: "CLOSED", PnL: 12, Shadow: &shadowReview{}}, {Mode: "live", Status: "CLOSED", PnL: 1000}}
	if compareShadow(rows, "live").Closed != 1 {
		t.Fatal("open or legacy counted")
	}
	tr.Status = "CLOSED"
	tr.PnL = -100
	x := compareShadow(rows, "live")
	expected := (10050*(1-slippageRate)*(1-commissionRate-sellTaxRate) - 10000*(1+commissionRate)) * 10
	if x.Fills != 1 || x.Better != 1 || x.BasePnL != -45 || math.Abs(x.Delta-expected-100) > 1e-6 {
		t.Fatalf("%+v", x)
	}
	tr.PnL = 900
	if y := compareShadow(rows, "live"); y.Worse != 1 || y.Missed <= 0 {
		t.Fatal(y)
	}
	if tradeJSON(tr)["shadowReview"] == nil {
		t.Fatal("MCP")
	}
}

func TestShadowInvalidation(t *testing.T) {
	for _, a := range []string{"hold", "abstain", "error"} {
		r := shadowReview{Streak: 1, Votes: []shadowVote{{At: 600}}}
		r.resolve(opinion{a, "test"}, nil, 605)
		if r.Streak != 0 {
			t.Fatal(a)
		}
	}
	for _, q := range []shadowQuote{{660, 10110}, {780, 10050}} {
		r := shadowReview{High: 10100, Streak: 2, Quotes: []shadowQuote{{600, 10055}}, Votes: []shadowVote{{At: 600, Done: 605, Action: "sell"}}}
		r.sample(&TradeRecord{BuyPrice: 10000}, q, q.At, .02)
		if r.Fill != nil || r.Streak != 0 {
			t.Fatal(q)
		}
	}
}

func TestShadowIsolationAndSplit(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, kst)
	st := newState()
	st.Date = "2026-12-21"
	set := defaultTrading()
	set.Mode = "live"
	p := &Position{Symbol: "ABC", EntryTime: now.Unix() - 900, EntryPrice: 10000, Qty: 10, Mode: "live"}
	st.Positions = []*Position{p}
	tr := &TradeRecord{ID: "t", Status: "OPEN", Mode: "live", Date: st.Date, Symbol: p.Symbol, BuyTime: p.EntryTime, BuyPrice: p.EntryPrice, Qty: p.Qty}
	if err := s.saveTrades([]*TradeRecord{tr}); err != nil {
		t.Fatal(err)
	}
	sample := func(at time.Time) {
		s.reviewShadow(st, set, map[string]float64{"ABC": 10050}, map[string]string{"ABC": at.Format(time.RFC3339)}, now)
	}
	sample(now.Add(-3 * time.Minute))
	if s.loadTrades()[0].Shadow != nil {
		t.Fatal("stale")
	}
	sample(now)
	tr = s.loadTrades()[0]
	if tr.Shadow == nil || len(tr.Shadow.Votes) != 0 || st.PendingSell != nil || p.Qty != 10 {
		t.Fatal("shadow changed real state")
	}
	tr.Shadow.Fill = &shadowQuote{now.Unix(), 10045}
	if err := s.saveTrades([]*TradeRecord{tr}); err != nil {
		t.Fatal(err)
	}
	e := engine{store: s}
	e.closeOpenTrades("ABC", "partial", 4, 10100, 1, 2)
	e.closeOpenTrades("ABC", "close", 6, 9900, 1, 2)
	got := compareShadow(s.loadTrades(), "live")
	if math.Abs(got.SimPnL-tr.Shadow.pnl(tr)) > 1e-6 || got.Closed != 2 {
		t.Fatal(got)
	}
	if !strings.Contains(s.shadowPanel(), "가상 매도 2건") {
		t.Fatal("dashboard")
	}
}

func TestShadowModelDoesNotIssueOrders(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	c := gptSettings{Key: "mock", Mode: "internal", Model: "test", Revision: "rev"}
	if err := writeJSONAtomic(s.path("gpt.json"), c); err != nil {
		t.Fatal(err)
	}
	tr := &TradeRecord{ID: "shadow-only", Symbol: "ABC", Status: "OPEN", Qty: 10, Shadow: &shadowReview{High: 10100, Votes: []shadowVote{{At: now, Action: "pending"}}}}
	if err := s.saveTrades([]*TradeRecord{tr}); err != nil {
		t.Fatal(err)
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(data), "holding_context") || strings.Contains(string(data), "ABC") {
			t.Error("unexpected prompt")
		}
		body := `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"verdict\":\"sell\",\"reason\":\"weak\"}"}]}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	s.runShadow(c, PendingSell{ID: tr.ID, Symbol: tr.Symbol, Reason: shadowReason, CreatedAt: now, HighPrice: 10100, EntryPrice: 10000, Price: 10055, Detail: "test"})
	got := s.loadTrades()[0]
	if got.Shadow.Streak != 1 || got.Status != "OPEN" || got.Qty != 10 || got.Shadow.Fill != nil || len(s.loadSignals()) != 0 || s.loadState().PendingSell != nil {
		t.Fatalf("unexpected result %+v", got.Shadow)
	}
}
