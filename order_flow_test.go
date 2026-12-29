package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	br "toss-aws-server/buyreview"
)

func TestAutomaticBrokerFlow(t *testing.T) {
	for _, tc := range []struct{ side, scenario string }{{"BUY", "lastJump"}, {"BUY", "missingReview"}, {"BUY", "panelReject"}, {"BUY", "filled"}, {"SELL", "filled"}, {"BUY", "cancel"}, {"SELL", "brokerReject"}, {"BUY", "reject"}, {"SELL", "unknown"}, {"BUY", "stale"}, {"BUY", "drift"}, {"BUY", "cash"}, {"BUY", "badOrders"}, {"BUY", "badHoldings"}, {"BUY", "otherHeld"}, {"BUY", "sameHeld"}, {"BUY", "heldAfterCheck"}} {
		t.Run(tc.side+tc.scenario, func(t *testing.T) {
			e, s, c := setupRoles(t)
			e.toss = &tossClient{store: s}
			cfg := s.loadConfig()
			cfg.ClientID = "mock"
			cfg.ClientSecret = "mock"
			cfg.Trading.Mode = "live"
			cfg.Trading.Budget = 210000
			cfg.Trading.PerPositionLimit = 210000 // 이 테스트는 한 종목에 한도 전액(2주)을 씁니다.
			s.saveConfig(cfg)
			now := time.Date(2026, 12, 18, 10, 15, 0, 0, kst)
			e.clock = func() time.Time { return now }
			day := now.Format("2006-01-02")
			at := now.Unix()
			r := roleRow(c, tc.side, "live", at-60)
			st := newState()
			st.AccountSeq = "mock-acct"
			st.Date = day
			price := "100000"
			if tc.scenario == "drift" {
				price = "103000"
			}
			if tc.side == "BUY" {
				st.PendingDecision = &PendingDecision{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, QtyEst: 2, CreatedAt: r.Created, ExpiresAt: at + 600, ReviewRevision: c.Revision, TwoStage: true, Price: 100000, Market: "KOSPI", V2: true, Indicators: &Indicators{Values: map[string]float64{"atr_pct": .8, "rvol5": 2}}}
				if tc.scenario != "missingReview" {
					pair := br.Pair{Config: br.Defaults(), Data: br.Context{Signal: keyFor(*st.PendingDecision), High: 110000}, Panel: br.Decision{Action: br.Buy, Reason: "테스트 승인"}}
					pair.Data.Signal.StopPct = 2
					if tc.scenario == "panelReject" {
						pair.Panel.Action = br.Reject
					}
					if err := s.buys().Save(pair); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				r.Verdict = "sell"
				p := &Position{Symbol: r.Symbol, Mode: r.Mode, Qty: 2, EntryTime: at - 600, Date: day, EntryPrice: 95000, HighPrice: 100000}
				st.Positions = []*Position{p}
				dec, _ := evaluateExit(p, 100000, cfg.Trading)
				st.PendingSell = &PendingSell{ID: r.ID, Symbol: p.Symbol, Mode: p.Mode, Qty: 2, CreatedAt: r.Created, ExpiresAt: at + 500, Reason: dec.Reason}
			}
			s.saveCandidates(&CandidatesData{Date: day, Candidates: []Candidate{{Symbol: r.Symbol, Market: "KOSPI"}, {Symbol: "006400", Market: "KOSPI"}}})
			s.saveState(st)
			s.saveComparisons(comparisons{r})
			s.saveSignals([]*SignalRecord{{ID: r.ID, Side: tc.side, Symbol: r.Symbol, Date: day, Mode: "live", SignalPrice: 100000}})
			s.saveToken(&tokenCache{AccessToken: "mock", ExpiresAt: time.Now().Unix() + 3600})
			old := httpClient
			defer func() { httpClient = old }()
			posts := 0
			checks := 0
			httpClient = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
				code := 200
				body := ""
				stamp := now.Format(time.RFC3339)
				switch req.URL.Path {
				case "/api/v1/prices":
					if tc.scenario == "lastJump" && checks >= 2 {
						price = "100600"
					}
					if tc.scenario == "stale" {
						stamp = now.Add(-5 * time.Minute).Format(time.RFC3339)
					}
					body = fmt.Sprintf(`{"result":[{"symbol":"005930","lastPrice":%q,"timestamp":%q}]}`, price, stamp)
				case "/api/v1/market-indicators/prices":
					body = fmt.Sprintf(`{"result":[{"symbol":"KOSPI","lastPrice":"1000","timestamp":%q}]}`, stamp)
				case "/api/v1/market-indicators/KOSPI/candles":
					body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"lowPrice":"999","closePrice":"1000"},{"timestamp":%q,"closePrice":"1000"}]}}`, stamp, now.AddDate(0, 0, -1).Format(time.RFC3339))
				case "/api/v1/stocks":
					body = `{"result":[{"symbol":"005930","name":"삼성전자","market":"KOSPI","securityType":"STOCK","isCommonShare":true,"status":"ACTIVE","koreanMarketDetail":{"krxTradingSuspended":false,"liquidationTrading":false}}]}`
				case "/api/v1/holdings":
					body = `{"result":{"items":[]}}`
					if tc.side == "SELL" {
						body = `{"result":{"items":[{"symbol":"005930","quantity":"2"}]}}`
					}
					checks++
					if tc.scenario == "otherHeld" {
						body = `{"result":{"items":[{"symbol":"006400","quantity":"1"}]}}`
					}
					if tc.scenario == "sameHeld" || tc.scenario == "heldAfterCheck" && checks > 1 {
						body = `{"result":{"items":[{"symbol":"005930","quantity":"1"}]}}`
					}
					if tc.scenario == "badHoldings" {
						body = "{}"
					}
				case "/api/v1/buying-power":
					body = `{"result":{"cashBuyingPower":"500000"}}`
					if tc.scenario == "cash" {
						body = `{"result":{"cashBuyingPower":"500"}}`
					}
				case "/api/v1/orders":
					if req.Method == "GET" {
						body = `{"result":{"orders":[]}}`
						if tc.scenario == "badOrders" {
							body = "{}"
						}
						break
					}
					posts++
					var d map[string]string
					if req.Method != "POST" || req.Header.Get("X-Tossinvest-Account") != "mock-acct" || req.Header.Get("Authorization") != "Bearer mock" || json.NewDecoder(req.Body).Decode(&d) != nil || d["side"] != tc.side || d["symbol"] != "005930" || d["quantity"] != "2" || d["orderType"] != "MARKET" || d["timeInForce"] != "DAY" || d["clientOrderId"] == "" {
						t.Fatalf("order: %v", d)
					}
					// 주문이 나가는 시점에 이미 같은 clientOrderId의 의도가 디스크에 있어야 합니다.
					if u := s.loadState().Unknown; u == nil || u.ClientOrderID != d["clientOrderId"] || u.Side != tc.side || u.Qty != 2 {
						t.Fatalf("order sent before intent was saved: %+v", u)
					}
					body = `{"result":{"orderId":"test-order"}}`
					if tc.scenario == "reject" {
						code = 400
						body = "{}"
					}
					if tc.scenario == "unknown" {
						code = 503
						body = "{}"
					}
				case "/api/v1/orders/test-order":
					body = `{"result":{"status":"FILLED","execution":{"filledQuantity":"2","averageFilledPrice":"100000"}}}`
					if tc.scenario == "cancel" {
						body = `{"result":{"status":"CANCELED","execution":{"filledQuantity":"0"}}}`
					}
					if tc.scenario == "brokerReject" {
						body = `{"result":{"status":"REJECTED","execution":{"filledQuantity":"0"}}}`
					}
				default:
					t.Fatal(req.URL)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			msg := e.tickLocked("test")
			st = s.loadState()
			switch tc.scenario {
			case "sameHeld", "heldAfterCheck":
				if posts != 0 || st.Pending != nil || st.PendingDecision != nil || !strings.Contains(s.loadSignals()[0].OrderStatus, "005930") {
					t.Fatalf("unexpected held order: %s checks=%d posts=%d", msg, checks, posts)
				}
			case "cancel", "brokerReject", "filled", "otherHeld":
				if tc.scenario == "otherHeld" && (len(st.ExcludedHoldings) != 1 || st.ExcludedHoldings[0] != "006400" || checks < 2) {
					t.Fatal(st.ExcludedHoldings, checks)
				}
				if posts != 1 || st.Pending == nil || st.Pending.OrderID != "test-order" || st.Pending.Side != tc.side {
					t.Fatalf("%s posts=%d %v", msg, posts, s.recentLogLines(6))
				}
				e.reconcilePending(cfg, st, "mock-acct")
				status := s.loadSignals()[0].OrderStatus
				if tc.scenario != "filled" && tc.scenario != "otherHeld" {
					if st.Pending != nil || !strings.Contains(status, "0/2주") || (st.findPosition(r.Symbol) != nil) != (tc.side == "SELL") {
						t.Fatal(status)
					}
					return
				}
				if !strings.Contains(status, "FILLED") {
					t.Fatal(status)
				}
				if st.Pending != nil || (st.findPosition(r.Symbol) != nil) != (tc.side == "BUY") {
					t.Fatal("fill not reflected")
				}
			case "unknown":
				if posts != 1 || st.Unknown == nil || st.Pending != nil {
					t.Fatal(msg)
				}
			case "reject":
				if posts != 1 || st.Pending != nil || st.Unknown != nil || !strings.Contains(msg, "거절") {
					t.Fatal(msg)
				}
			default:
				if posts != 0 || st.Pending != nil {
					t.Fatal(msg)
				}
				if tc.scenario == "stale" && (st.PendingDecision == nil || s.comparisons().find(r.ID).Used != "") {
					t.Fatal("lost approval")
				}
			}
		})
	}
}
