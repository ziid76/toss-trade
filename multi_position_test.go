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

	e.finalizeBuy(st, "012330", "paper", "", 1, 500000, 0) // 고가 종목 1주, 절반 남음
	e.finalizeBuy(st, "005930", "paper", "", 2, 180000, 0) // 잔여 한도로 추가 진입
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
	e.finalizeSell(reloaded, "005930", "부분 체결", 1, 180000, 0, 0)
	if pos := reloaded.findPosition("005930"); pos == nil || pos.Qty != 1 {
		t.Fatal("partial fill lost remaining position")
	}
	reloaded.ForceClose = true
	e.finalizeSell(reloaded, "005930", "잔량 체결", 1, 180000, 0, 0)
	if reloaded.ForceClose || len(reloaded.positions()) != 0 {
		t.Fatal("last sold position restored")
	}
}

func TestManualSaleAcrossTicks(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := newState()
	st.Positions = []*Position{{Symbol: "012330", Qty: 1, Mode: "live", Date: "2026-12-14", EntryPrice: 381000}}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	cleanups := 0
	for i := 0; i < 3; i++ {
		st = s.loadState()
		if st.findPosition("012330") != nil {
			cleanups++
			st.removePosition("012330")
			if len(st.positions()) != 0 {
				t.Fatal("removed position restored")
			}
		}
		if err := s.saveState(st); err != nil {
			t.Fatal(err)
		}
	}
	if cleanups != 1 || st.Position != nil || st.investedAmount() != 0 {
		t.Fatalf("cleanups=%d, legacy=%+v", cleanups, st.Position)
	}
	if err := os.WriteFile(s.path("state.json"), []byte(`{"positions":[],"position":{"symbol":"012330","qty":1}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if st = s.loadState(); st.Position != nil || len(st.positions()) != 0 {
		t.Fatal("stale legacy copy overrode empty list")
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
	e.finalizeBuy(st, "005930", "paper", "", 2, 100000, 0)
	e.finalizeBuy(st, "000660", "paper", "", 1, 200000, 0)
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

// engine.log의 과거 매수/매도 로그를 trades.json으로 복구하고 중복 실행 시 건너뛰는지 검증합니다.
func TestImportTradesFromLog(t *testing.T) {
	dir := t.TempDir()
	logContent := `[2026-12-10 09:20:03] 매수 체결: 005930(삼성전자) 2주 @ 180,000원 (오늘 1번째 진입, 보유 1종목, 투입 합계 360,000원)
[2026-12-10 09:20:03] 모의 매수: 005930(삼성전자) 2주 (실제 주문 없음)
[2026-12-10 10:15:10] 매도 체결(익절 (모의)): 005930(삼성전자) 2주 @ 183,600원, 실현손익 6,593원, 오늘 누적 6,593원
[2026-12-11 09:30:00] 매수 체결: 000660(SK하이닉스) 1주 @ 200,000원 (오늘 1번째 진입, 보유 1종목, 투입 합계 200,000원)
`
	if err := os.WriteFile(filepath.Join(dir, "engine.log"), []byte(logContent), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	added, updated, skipped, err := importTradesFromLog(s)
	if err != nil {
		t.Fatal(err)
	}
	if added != 2 || updated != 0 || skipped != 0 {
		t.Fatalf("unexpected import counts: added=%d updated=%d skipped=%d", added, updated, skipped)
	}
	trades := s.loadTrades()
	if len(trades) != 2 {
		t.Fatalf("expected 2 trades, got %d", len(trades))
	}
	if trades[0].Status != "CLOSED" || trades[0].Mode != "paper" || trades[0].PnL != 6593 {
		t.Fatalf("unexpected first trade: %+v", trades[0])
	}
	if trades[1].Status != "OPEN" || trades[1].Mode != "live" || trades[1].Symbol != "000660" {
		t.Fatalf("unexpected second trade: %+v", trades[1])
	}

	// 재실행 시 중복 추가되지 않아야 합니다.
	added2, _, skipped2, err := importTradesFromLog(s)
	if err != nil {
		t.Fatal(err)
	}
	if added2 != 0 || skipped2 != 2 {
		t.Fatalf("expected idempotent skip, got added=%d skipped=%d", added2, skipped2)
	}
}

// 다중 모델(muse, gpt, luna, terra) 판정 백테스트 시뮬레이션과 주모델 지정 기능을 검증합니다.
func TestBacktestAndPrimaryModel(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		AdminPasswordHash: hashPassword("testpassword123"),
		ProxyToken:        "tok-bt",
		Trading: TradingSettings{
			Mode:         "paper",
			Budget:       1000000,
			MaxTrades:    20,
			PrimaryModel: "muse",
		},
		TradingSet: true,
	}
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// 시그널 2건: sig1=익절(+2%), sig2=손절(-1.2%)
	s.saveSignals([]*SignalRecord{
		{ID: "sig1", Date: "2026-12-15", Symbol: "005930", Name: "삼성전자", Side: "BUY", SignalPrice: 100000, CreatedAt: 1000, Outcome: "TP", OutcomeRate: 0.02, MaxFavRate: 0.021, MaxAdvRate: -0.002},
		{ID: "sig2", Date: "2026-12-15", Symbol: "000660", Name: "SK하이닉스", Side: "BUY", SignalPrice: 200000, CreatedAt: 2000, Outcome: "SL", OutcomeRate: -0.012, MaxFavRate: 0.003, MaxAdvRate: -0.013},
	})
	// gpt: sig1 approve(승), sig2 reject(손실방어) -> 승률 100%, 정확도 100%
	// muse: sig1 approve(승), sig2 approve(패) -> 승률 50%, 정확도 50%
	// luna: sig1 reject(놓침), sig2 approve(패) -> 승률 0%, 정확도 0%
	s.saveModelJudgments([]*ModelJudgment{
		{ID: "j1", DecisionID: "sig1", Model: "gpt", Action: "approve", Symbol: "005930", ReceivedAt: 1001},
		{ID: "j2", DecisionID: "sig2", Model: "gpt", Action: "reject", Symbol: "000660", ReceivedAt: 2001},
		{ID: "j3", DecisionID: "sig1", Model: "muse", Action: "approve", Symbol: "005930", ReceivedAt: 1002},
		{ID: "j4", DecisionID: "sig2", Model: "muse", Action: "approve", Symbol: "000660", ReceivedAt: 2002},
		{ID: "j5", DecisionID: "sig1", Model: "luna", Action: "reject", Symbol: "005930", ReceivedAt: 1003},
		{ID: "j6", DecisionID: "sig2", Model: "luna", Action: "approve", Symbol: "000660", ReceivedAt: 2003},
	})

	srv := &server{store: s, engine: &engine{store: s}}
	report := srv.runBacktestSimulation(2.0, -1.2)
	// 승인 1~2건으로는 추천하지 않습니다(표본 30건 이상 + 신뢰구간 하한 > 0일 때만 추천).
	if report.RecommendedModel != "" || report.Models[0].EnoughSample {
		t.Fatalf("recommended on a tiny sample: %q %+v", report.RecommendedModel, report.Models[0])
	}
	// 가상 결과에는 왕복 비용이 빠집니다: +2% 익절은 +2%보다 작아야 합니다.
	if got := report.Models[0].AvgReturnPct; got >= 2.0 || got <= 2.0-roundTripCostRate*100-0.01 {
		t.Fatalf("costs not applied to hypothetical outcome: %v", got)
	}
	if len(report.Models) != 3 || report.Models[0].Model != "gpt" || report.Models[0].WinRate != 100 {
		t.Fatalf("unexpected model ranking: %+v", report.Models)
	}
	if report.Models[1].Model != "muse" || report.Models[1].WinRate != 50 {
		t.Fatalf("unexpected second model: %+v", report.Models[1])
	}

	// 주모델을 gpt로 변경
	req := httptest.NewRequest(http.MethodPost, "/toss-proxy/backtest", nil)
	req.Header.Set("X-Proxy-Token", "tok-bt")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.PostForm = map[string][]string{
		"set_primary":   {"1"},
		"primary_model": {"gpt"},
	}
	rec := httptest.NewRecorder()
	srv.handleBacktest(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 from handleBacktest, got %d", rec.Code)
	}
	if got := s.loadConfig().settings().PrimaryModel; got != "gpt" {
		t.Fatalf("expected primary model gpt, got %s", got)
	}
}
