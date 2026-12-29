package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	br "toss-aws-server/buyreview"
)

func TestSessionReviewIntegration(t *testing.T) {
	e, s, c := setupRoles(t)
	now := time.Date(2026, 12, 18, 10, 15, 2, 0, kst)
	at := now.Unix()
	e.clock = func() time.Time { return now }
	st := newState()
	st.Date = now.Format(time.DateOnly)
	set := defaultTrading()
	sym := "005930"
	pd := PendingDecision{ID: "session", Mode: "live", Symbol: sym, CreatedAt: at, Price: 10100, Avg30: 10000, Momentum: .012, V2: true}
	q := &Indicators{At: at, Bar: at - 62, bars: quantBars{}, Values: map[string]float64{"atr_pct": .8, "rvol5": 1.8, "roc5_pct": 1}}
	for k := krxDay(now).open.Unix(); k <= q.Bar; k += 60 {
		q.bars[k] = quantBar{10000, 9900, 9950, 100}
	}
	q.bars[q.Bar] = quantBar{10100, 10000, 10080, 150}
	q.bars[q.Bar-60] = q.bars[q.Bar]
	q.bars[q.Bar+60] = quantBar{99999, 99999, 99999, 1}
	candidate := entrySignal{id: pd.ID, symbol: sym, price: pd.Price, at: at}
	pair := e.buyPair(st, set, candidate, q, "삼성전자", pd.Mode, &IndexQuote{ChangeRate: 1}, "")
	if pair.Improved.Action != "" || !pair.Data.Breakout || pair.Data.High != 10100 || pair.Data.ROC[60] <= 0 {
		t.Fatal(pair)
	}
	if err := s.buys().Save(pair); err != nil {
		t.Fatal(err)
	}
	if err := s.buys().Save(pair); err != br.ErrDuplicate {
		t.Fatal(err)
	}
	delete(q.bars, q.Bar-120)
	if d := e.buyPair(st, set, candidate, q, "", pd.Mode, nil, "").Improved; d.Action != br.Recheck {
		t.Fatal(d)
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	prompts := make(chan string, 6)
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		prompt := fmt.Sprint(body["instructions"], body["input"])
		prompts <- prompt
		v := "approve"
		if strings.Contains(prompt, "위험 담당") {
			v = "reject"
		}
		result, _ := json.Marshal(opinion{v, "근거"})
		data, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(result)}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}
	e.panelBuy(c, pd, pair.Data)
	for range 3 {
		prompt := <-prompts
		if !strings.Contains(prompt, "담당") || !strings.Contains(prompt, "PreviousHigh") {
			t.Fatal(prompt)
		}
	}
	if err := e.finishBuyReview(st, &pd, "approve", "기존 승인", at+2); err != nil {
		t.Fatal(err)
	}
	j := br.Journal{Dir: s.path("buy-review")}
	saved, err := j.Lookup(keyFor(pd))
	if err != nil || saved.Improved.Action != br.Reject || saved.Shadow.Action != br.Buy || len(saved.Votes) != 3 {
		t.Fatal(saved, err)
	}
	// Independent comparison of a blocked candidate cannot reserve an order.
	pd.ID = "blocked"
	pair.Data.Signal.ID = pd.ID
	pair.Improved = br.Decision{Action: br.Wait, Reason: "횡보"}
	if err := j.Save(pair); err != nil {
		t.Fatal(err)
	}
	s.shadowBuy(c, pd)
	select {
	case s.shadowSlot <- struct{}{}:
		<-s.shadowSlot
	case <-time.After(3 * time.Second):
		t.Fatal("shadow timeout")
	}
	for range 3 {
		if strings.Contains(<-prompts, "PreviousHigh") {
			t.Fatal("legacy input changed")
		}
	}
	saved, err = j.Lookup(keyFor(pd))
	if err != nil || saved.Shadow.Action != br.Buy || saved.Improved.Action != br.Wait || saved.Claimed || len(s.comparisons()) != 0 || s.loadState().Unknown != nil {
		t.Fatal(saved, err)
	}
	if rows, err := s.buyComparisons(st.Date, st.Date, "paper"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := s.buyComparisons("2026-12-17", "2026-12-17", "live"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	srv := server{store: s}
	token := adminSessions.create()
	defer adminSessions.destroy(token)
	for _, auth := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/admin?format=entry_shadow&from="+st.Date+"&to="+st.Date+"&mode=live", nil)
		if auth {
			req.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
		}
		w := httptest.NewRecorder()
		srv.handleAdmin(w, req)
		if !auth {
			if w.Code != 401 {
				t.Fatal(w.Code)
			}
			continue
		}
		var out struct{ BuyReviews []buyComparison }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.BuyReviews) != 2 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
func TestBuyHistoryAndRecovery(t *testing.T) {
	e, s, _ := setupRoles(t)
	at := time.Date(2026, 12, 18, 11, 0, 2, 0, kst).Unix()
	st := newState()
	st.Date = "2026-12-18"
	p := PendingDecision{Symbol: "005930", Mode: "paper", Price: 10100}
	st.revisit(&p, at-180, "위험")
	st.Cooldown[p.Symbol] = at + 1600
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	st = s.loadState()
	s.quant.Store(p.Symbol, &Indicators{At: at, Bar: at - 62, Values: map[string]float64{"roc5_pct": 1, "rvol5": 2}})
	for range 2 {
		e.observeDenied(s.loadConfig(), st, map[string]float64{p.Symbol: 10200}, map[string]string{p.Symbol: time.Unix(at, 0).Format(time.RFC3339)}, at)
	}
	if st.BuyRetry[p.Symbol].Step != 1 || st.Cooldown[p.Symbol] != at+1600 || st.PendingDecision != nil {
		t.Fatal(st.BuyRetry)
	}
	s.saveTrades([]*TradeRecord{{Date: st.Date, Symbol: p.Symbol, Mode: "paper", SellTime: at - 2100, SellPrice: 9900, SellReason: "손절"}, {Date: st.Date, Symbol: p.Symbol, Mode: "paper", BuyTime: at - 500, SellTime: at + 30, SellPrice: 11000, SellReason: "손절"}})
	h := s.buyHistory(st, "paper", p.Symbol, at, 10200)
	if h.Reentries != 1 || h.Stop.Price != 9900 || h.Denied.Price != 10100 || !strings.Contains(h.DenialReason, "회복 true") {
		t.Fatal(h)
	}
	if h := s.buyHistory(st, "live", p.Symbol, at, 10200); h.Denied.At != 0 || h.Stop.At != 0 {
		t.Fatal(h)
	}
}

func TestSessionCandidateFallback(t *testing.T) {
	e, s, _ := setupRoles(t)
	e.toss = &tossClient{store: s}
	now := time.Date(2026, 12, 18, 10, 15, 2, 0, kst)
	e.clock = func() time.Time { return now }
	cfg := s.loadConfig()
	cfg.ClientID = "mock"
	cfg.ClientSecret = "mock"
	cfg.Trading.SkipBuyReview = true
	st := newState()
	st.Date = now.Format(time.DateOnly)
	s.saveCandidates(&CandidatesData{Date: st.Date, Candidates: []Candidate{{Symbol: "005930", Market: "KOSPI"}, {Symbol: "006400", Market: "KOSPI"}}})
	s.saveToken(&tokenCache{AccessToken: "mock", ExpiresAt: time.Now().Unix() + 3600})
	old := httpClient
	defer func() { httpClient = old }()
	httpClient = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		stamp := now.Format(time.RFC3339)
		var body string
		switch req.URL.Path {
		case "/api/v1/market-indicators/prices":
			body = fmt.Sprintf(`{"result":[{"symbol":%q,"lastPrice":"1000","timestamp":%q}]}`, req.URL.Query().Get("symbols"), stamp)
		case "/api/v1/market-indicators/KOSPI/candles", "/api/v1/market-indicators/KOSDAQ/candles":
			body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"lowPrice":"999","closePrice":"1000"},{"timestamp":%q,"closePrice":"1000"}]}}`, stamp, now.AddDate(0, 0, -1).Format(time.RFC3339))
		default:
			t.Fatal(req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	var found []entrySignal
	for i, sym := range []string{"005930", "006400"} {
		q := &Indicators{At: time.Now().Unix(), Bar: now.Unix() - 62, bars: quantBars{}, Values: map[string]float64{"atr_pct": .8, "rvol5": 2}}
		for k := krxDay(now).open.Unix(); k <= q.Bar; k += 60 {
			q.bars[k] = quantBar{10000, 9900, 9950, 100}
		}
		if i == 1 {
			q.bars[q.Bar] = quantBar{10100, 10000, 10080, 150}
			q.bars[q.Bar-60] = q.bars[q.Bar]
		}
		s.quant.Store(sym, q)
		found = append(found, entrySignal{id: sym, symbol: sym, price: 10100, at: now.Unix(), avg30: 10000, momentum: .02 - .005*float64(i)})
	}
	best, _, _, pair := e.screenBuys(cfg, st, cfg.settings(), found, nil, "paper", 500000, now)
	if best == nil || best.symbol != "006400" || pair.Improved.Action != br.Buy {
		t.Fatal(best, pair)
	}
	rows, err := s.buyComparisons(st.Date, st.Date, "paper")
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.ID == "005930" && (row.Improved.Action != br.Wait || row.Shadow.Action != br.Buy) {
			t.Fatal(row)
		}
	}
}
