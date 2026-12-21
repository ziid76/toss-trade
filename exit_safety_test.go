package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 청산 경로 테스트용 모의 증권사. 필드를 바꿔 장애 상황을 만듭니다.
type mockBroker struct {
	now          time.Time
	prices       map[string]string // 비어 있으면 /prices가 500
	holdings     map[string]int
	openOrders   []map[string]string
	orderStatus  int // GET /orders/{id} 응답 코드
	sells        []string
	lookedUp     int
	unexpectedTo string
}

func (m *mockBroker) client() *http.Client {
	return &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		reply := func(code int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		switch {
		case req.URL.Path == "/api/v1/prices":
			if len(m.prices) == 0 {
				return reply(500, "{}")
			}
			var rows []string
			for sym, p := range m.prices {
				rows = append(rows, fmt.Sprintf(`{"symbol":%q,"lastPrice":%q,"timestamp":%q}`, sym, p, m.now.Format(time.RFC3339)))
			}
			return reply(200, `{"result":[`+strings.Join(rows, ",")+`]}`)
		case req.URL.Path == "/api/v1/holdings":
			var rows []string
			for sym, q := range m.holdings {
				rows = append(rows, fmt.Sprintf(`{"symbol":%q,"quantity":"%d"}`, sym, q))
			}
			return reply(200, `{"result":{"items":[`+strings.Join(rows, ",")+`]}}`)
		case req.URL.Path == "/api/v1/orders" && req.Method == "GET":
			data, _ := json.Marshal(map[string]any{"result": map[string]any{"orders": append([]map[string]string{}, m.openOrders...)}})
			return reply(200, string(data))
		case req.URL.Path == "/api/v1/orders" && req.Method == "POST":
			var d map[string]string
			json.NewDecoder(req.Body).Decode(&d)
			m.sells = append(m.sells, d["side"]+" "+d["symbol"]+" "+d["quantity"])
			return reply(200, `{"result":{"orderId":"new-order"}}`)
		case strings.HasPrefix(req.URL.Path, "/api/v1/orders/") && req.Method == "GET":
			m.lookedUp++
			return reply(m.orderStatus, "{}")
		case strings.HasSuffix(req.URL.Path, "/cancel"):
			return reply(200, "{}")
		}
		m.unexpectedTo = req.Method + " " + req.URL.Path
		return reply(404, "{}")
	})}
}

func liveExitEngine(t *testing.T, now time.Time) (*engine, *store, *mockBroker) {
	t.Helper()
	e, s := testEngine(t)
	cfg := &Config{ClientID: "mock", ClientSecret: "mock", Trading: defaultTrading(), TradingSet: true}
	cfg.Trading.Mode = "live"
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.saveToken(&tokenCache{AccessToken: "mock", ExpiresAt: time.Now().Unix() + 3600})
	e.toss = &tossClient{store: s}
	e.clock = func() time.Time { return now }
	m := &mockBroker{now: now, orderStatus: 200}
	old := httpClient
	httpClient = m.client()
	t.Cleanup(func() { httpClient = old })
	return e, s, m
}

func heldState(now time.Time, entry float64, symbols ...string) *State {
	st := newState()
	st.AccountSeq = "mock-acct"
	st.Date = now.Format("2006-01-02")
	for _, sym := range symbols {
		st.Positions = append(st.Positions, &Position{Symbol: sym, Mode: "live", Qty: 2, EntryPrice: entry, HighPrice: entry, EntryTime: now.Unix() - 600, Date: st.Date})
	}
	return st
}

// 15:15 이후 시세 조회가 실패해도 강제 청산 주문은 나가야 합니다.
func TestForcedCloseWithoutQuote(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 16, 0, 0, kst)
	e, s, m := liveExitEngine(t, now)
	m.holdings = map[string]int{"005930": 2}
	s.saveState(heldState(now, 100000, "005930"))
	msg := e.tickLocked("test")
	if len(m.sells) != 1 || m.sells[0] != "SELL 005930 2" {
		t.Fatalf("%s sells=%v logs=%v", msg, m.sells, s.recentLogLines(5))
	}
	if st := s.loadState(); st.Pending == nil || st.Pending.Reason != "장 마감 전 강제 청산" {
		t.Fatalf("pending not recorded: %+v", st.Pending)
	}
}

// 장중 시세가 없으면 손절·익절 판단은 보류하되 주문은 내지 않습니다.
func TestNoQuoteHoldsOrdinaryExit(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 15, 0, 0, kst)
	e, s, m := liveExitEngine(t, now)
	m.holdings = map[string]int{"005930": 2}
	s.saveState(heldState(now, 100000, "005930"))
	if msg := e.tickLocked("test"); len(m.sells) != 0 || msg != "시세 조회 실패" {
		t.Fatalf("%s sells=%v", msg, m.sells)
	}
}

// 계좌에 걸려 있는 다른 종목 주문이 손절을 막으면 안 됩니다.
func TestUnrelatedOpenOrderDoesNotBlockStopLoss(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 15, 0, 0, kst)
	e, s, m := liveExitEngine(t, now)
	m.prices = map[string]string{"005930": "98000"}
	m.holdings = map[string]int{"005930": 2}
	m.openOrders = []map[string]string{{"orderId": "manual-1", "symbol": "000660", "side": "BUY"}}
	s.saveState(heldState(now, 100000, "005930"))
	if msg := e.tickLocked("test"); len(m.sells) != 1 {
		t.Fatalf("%s sells=%v logs=%v", msg, m.sells, s.recentLogLines(5))
	}

	// 같은 종목의 미체결 주문이 있으면 중복 주문을 내지 않습니다.
	e, s, m = liveExitEngine(t, now)
	m.prices = map[string]string{"005930": "98000"}
	m.holdings = map[string]int{"005930": 2}
	m.openOrders = []map[string]string{{"orderId": "manual-2", "symbol": "005930", "side": "SELL"}}
	s.saveState(heldState(now, 100000, "005930"))
	if msg := e.tickLocked("test"); len(m.sells) != 0 || msg != "미체결 주문 존재" {
		t.Fatalf("%s sells=%v", msg, m.sells)
	}
}

// 한 종목의 주문이 정리되지 않아도 다른 보유 종목의 손절은 진행합니다.
func TestStuckOrderDoesNotBlockOtherStopLoss(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 15, 0, 0, kst)
	e, s, m := liveExitEngine(t, now)
	m.orderStatus = 500 // 주문 상태 조회가 계속 실패
	m.prices = map[string]string{"005930": "98000", "000660": "200000"}
	m.holdings = map[string]int{"005930": 2, "000660": 2}
	st := heldState(now, 100000, "005930")
	st.Positions = append(st.Positions, &Position{Symbol: "000660", Mode: "live", Qty: 2, EntryPrice: 200000, HighPrice: 200000, EntryTime: now.Unix() - 600, Date: st.Date})
	st.Pending = &PendingOrder{OrderID: "stuck", Symbol: "000660", Side: "SELL", Qty: 2, Mode: "live", PlacedAt: time.Now().Unix() - 30, Reason: "익절", RefPrice: 200000, ClientOrderID: "eng-stuck"}
	s.saveState(st)

	msg := e.tickLocked("test")
	if len(m.sells) != 1 || m.sells[0] != "SELL 005930 2" {
		t.Fatalf("%s sells=%v logs=%v", msg, m.sells, s.recentLogLines(6))
	}
	st = s.loadState()
	if st.Pending == nil || st.Pending.Symbol != "005930" || len(st.Parked) != 1 || st.Parked[0].symbol() != "000660" {
		t.Fatalf("orders not tracked separately: pending=%+v parked=%d", st.Pending, len(st.Parked))
	}

	// 다음 틱: 두 주문 모두 미해결이면 새 주문 없이 대기하고, 어느 것도 잃지 않습니다.
	msg = e.tickLocked("test")
	st = s.loadState()
	tracked := len(st.Parked)
	if st.Pending != nil || st.Unknown != nil {
		tracked++
	}
	if len(m.sells) != 1 || tracked != 2 {
		t.Fatalf("%s sells=%v tracked=%d", msg, m.sells, tracked)
	}
}

// 트레일링이 활성화된 뒤에도 손절선은 판단 대기 없이 동작해야 합니다.
func TestTrailingKeepsHardStop(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	pos := &Position{Symbol: "005930", Qty: 2, EntryPrice: 100, HighPrice: 103, TrailingActive: true, TrailingReviewDone: true}
	dec, _ := evaluateExit(pos, 98.7, set)
	if dec.Reason != "손절" || !mechanicalSellReason(dec.Reason) || dec.Qty != 2 {
		t.Fatalf("%+v", dec)
	}
	if dec, _ := evaluateExit(pos, 101.5, set); dec.Reason != "트레일링 매도" {
		t.Fatalf("%+v", dec)
	}
}

// 내부 GPT 모드에서 판단을 받을 수 없으면 '보유'로 치지 않고 이익 보호 매도를 실행합니다.
func TestInternalSellWithoutVerdictIsNotHold(t *testing.T) {
	e, s, _ := setupRoles(t)
	set := s.loadConfig().settings()
	now := time.Now().Unix()
	for _, tc := range []struct {
		reason string
		sell   bool
	}{{"익절", true}, {"트레일링 매도", true}, {trailingActivationReason, false}} {
		pos := &Position{Symbol: "005930", Mode: "paper", Qty: 2, EntryPrice: 100, HighPrice: 105, EntryTime: now - 600}
		st := newState()
		st.Positions = []*Position{pos}
		// 비교 행이 없는 신호: GPT가 일시 중지됐거나 호출을 시작하지 못한 경우와 같습니다.
		st.PendingSell = &PendingSell{ID: "sell-none", Symbol: pos.Symbol, Mode: pos.Mode, Qty: 2, CreatedAt: now - 30, ExpiresAt: now + 500, Reason: tc.reason}
		if got := e.gateSell(st, pos, 105, 2, tc.reason, "", set, now); got != tc.sell {
			t.Fatalf("%s: sell=%v", tc.reason, got)
		}
		if pos.SellHoldUntil != 0 {
			t.Fatalf("%s: missing verdict was treated as a hold", tc.reason)
		}
	}
}
