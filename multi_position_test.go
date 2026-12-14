package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 구버전 단일 포지션 상태 파일(position 필드만)이 목록으로 마이그레이션되는지 확인합니다.
func TestLegacyStateMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"date":"2026-12-14","position":{"symbol":"012330","qty":1,"entry_price":381000,"entry_time":1,"date":"2026-12-14","mode":"live"}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := s.loadState()
	if len(st.positions()) != 1 || st.positions()[0].Symbol != "012330" {
		t.Fatalf("migration failed: %+v", st.positions())
	}
	if st.investedAmount() != 381000 {
		t.Fatalf("invested = %v", st.investedAmount())
	}
}

// 잔여 한도 안에서 두 번째 종목을 추가 보유하고, 하나만 청산해도 나머지가 남는지 확인합니다.
func TestMultiPositionBuySell(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()

	e.finalizeBuy(st, "012330", "paper", "", 1, 500000) // 고가 종목 1주, 절반 남음
	e.finalizeBuy(st, "005930", "paper", "", 2, 180000) // 잔여 한도로 추가 진입
	if len(st.positions()) != 2 {
		t.Fatalf("positions = %d", len(st.positions()))
	}
	if st.investedAmount() != 860000 {
		t.Fatalf("invested = %v", st.investedAmount())
	}
	if st.TradesToday != 2 {
		t.Fatalf("trades = %d", st.TradesToday)
	}

	e.finalizeSell(st, "012330", "익절 (모의)", 1, 510000, 0, 0)
	if len(st.positions()) != 1 || st.findPosition("005930") == nil {
		t.Fatalf("after sell: %+v", st.positions())
	}
	if st.investedAmount() != 360000 {
		t.Fatalf("invested after sell = %v", st.investedAmount())
	}

	// 저장 후 다시 읽어도 목록이 유지되고, 구버전 position 필드에는 첫 포지션이 복사됩니다.
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	reloaded := s.loadState()
	if len(reloaded.positions()) != 1 || reloaded.Position == nil || reloaded.Position.Symbol != "005930" {
		t.Fatalf("reload: %+v / %+v", reloaded.positions(), reloaded.Position)
	}
}

// 매수·매도 시 trades.json 기록과 today.php 대시보드 집계(보유 중/매도 완료/누적수익률)를 검증합니다.
func TestTodayDashboardAndTradeRecords(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		AdminPasswordHash: hashPassword("testpassword123"),
		ProxyToken:        "tok-123",
		Trading: TradingSettings{
			Mode:      "paper",
			Budget:    1000000,
			MaxTrades: 6,
		},
		TradingSet: true,
	}
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	e := &engine{store: s}
	st := newState()
	e.finalizeBuy(st, "005930", "paper", "", 2, 100000)
	e.finalizeBuy(st, "000660", "paper", "", 1, 200000)
	e.finalizeSell(st, "005930", "익절 (모의)", 2, 102000, 0, 0)
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}

	trades := s.loadTrades()
	if len(trades) != 2 {
		t.Fatalf("expected 2 trade records, got %d", len(trades))
	}
	if trades[0].Status != "CLOSED" || trades[0].PnL != 4000 {
		t.Fatalf("unexpected closed trade: %+v", trades[0])
	}
	if trades[1].Status != "OPEN" || trades[1].Symbol != "000660" {
		t.Fatalf("unexpected open trade: %+v", trades[1])
	}

	srv := &server{store: s, engine: e}
	// 미인증 HTML 요청 시 로그인 페이지 반환
	req := httptest.NewRequest(http.MethodGet, "/toss-proxy/today.php", nil)
	rec := httptest.NewRecorder()
	srv.handleToday(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 login page, got %d", rec.Code)
	}

	// X-Proxy-Token으로 JSON 조회 시 누적 손익 및 보유/청산 내역 반환
	reqJSON := httptest.NewRequest(http.MethodGet, "/toss-proxy/today.php?format=json", nil)
	reqJSON.Header.Set("X-Proxy-Token", "tok-123")
	recJSON := httptest.NewRecorder()
	srv.handleToday(recJSON, reqJSON)
	if recJSON.Code != 200 {
		t.Fatalf("expected 200 json, got %d", recJSON.Code)
	}
	var dash todayDashboardData
	if err := json.Unmarshal(recJSON.Body.Bytes(), &dash); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if dash.CumRealizedPnL != 4000 || dash.ClosedCount != 1 || dash.WinCount != 1 {
		t.Fatalf("unexpected dashboard metrics: %+v", dash)
	}
	if len(dash.Positions) != 1 || dash.Positions[0].Symbol != "000660" {
		t.Fatalf("unexpected positions: %+v", dash.Positions)
	}
	if len(dash.Trades) != 2 {
		t.Fatalf("unexpected trades: %+v", dash.Trades)
	}

	// 확장자 없는 /toss-proxy/today 경로 및 MaxTrades 상한(20) 검증
	reqNoExt := httptest.NewRequest(http.MethodGet, "/toss-proxy/today?format=json", nil)
	reqNoExt.Header.Set("X-Proxy-Token", "tok-123")
	recNoExt := httptest.NewRecorder()
	srv.handleToday(recNoExt, reqNoExt)
	if recNoExt.Code != 200 {
		t.Fatalf("expected 200 on extensionless route, got %d", recNoExt.Code)
	}

	normHigh := normalizeTrading(TradingSettings{Mode: "paper", Budget: hardBudgetCap, MaxTrades: 50})
	if normHigh.MaxTrades != hardMaxTrades {
		t.Fatalf("expected MaxTrades clamped to %d, got %d", hardMaxTrades, normHigh.MaxTrades)
	}
	normLow := normalizeTrading(TradingSettings{Mode: "paper", Budget: hardBudgetCap, MaxTrades: 8})
	if normLow.MaxTrades != 8 {
		t.Fatalf("expected MaxTrades 8, got %d", normLow.MaxTrades)
	}
}
