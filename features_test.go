package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 손절선·익절선·손절 금액을 설정으로 바꿀 수 있어야 합니다.
func TestConfigurableStops(t *testing.T) {
	pos := func() *Position { return &Position{Symbol: "005930", Qty: 2, EntryPrice: 100000} }
	def := normalizeTrading(TradingSettings{}) // 구버전 설정(값 없음)은 기본 +2% / -1.2%
	if d, _ := evaluateExit(pos(), 98700, def); d.Reason != "손절" {
		t.Fatalf("default stop: %+v", d)
	}
	if d, _ := evaluateExit(pos(), 102000, def); d.Reason != "익절" {
		t.Fatalf("default take profit: %+v", d)
	}
	wide := normalizeTrading(TradingSettings{StopLossPct: 3, TakeProfitPct: 5})
	if d, _ := evaluateExit(pos(), 98000, wide); d.Qty != 0 {
		t.Fatalf("stopped before the configured line: %+v", d)
	}
	if d, _ := evaluateExit(pos(), 97000, wide); d.Reason != "손절" {
		t.Fatalf("configured stop ignored: %+v", d)
	}
	if d, _ := evaluateExit(pos(), 103000, wide); d.Qty != 0 {
		t.Fatalf("took profit before the configured line: %+v", d)
	}
	// 손절 금액 1,000원 = 투입 20만 원의 0.5%. 손절선 3%보다 먼저 닿습니다.
	amount := normalizeTrading(TradingSettings{StopLossPct: 3, StopLossAmount: 1000})
	if d, _ := evaluateExit(pos(), 99400, amount); d.Reason != "손절" {
		t.Fatalf("stop amount ignored: %+v", d)
	}
	if d, _ := evaluateExit(pos(), 99600, amount); d.Qty != 0 {
		t.Fatalf("stopped before the amount was reached: %+v", d)
	}
	// 범위를 벗어난 값은 경계로 맞춥니다.
	odd := normalizeTrading(TradingSettings{StopLossPct: 50, TakeProfitPct: 0.01, DailyLossLimit: 9e9, EntryStart: "08:00", EntryEnd: "bad", MomentumMinPct: 4, MomentumMaxPct: 1})
	if odd.StopLossPct != 10 || odd.TakeProfitPct != 0.3 || odd.DailyLossLimit != hardDailyLossLimit || odd.EntryStart != "09:00" || odd.EntryEnd != entryEnd || odd.MomentumMaxPct <= odd.MomentumMinPct {
		t.Fatalf("%+v", odd)
	}
	// 손절선을 넓히면 자동 종목당 투입 상한이 줄어듭니다.
	base, wider := defaultTrading(), defaultTrading()
	wider.StopLossPct = 3
	if positionLimit(wider) >= positionLimit(base) {
		t.Fatal("position size ignores the stop width")
	}
}

// 신호 조건(모멘텀 하한, 신호 시간)을 설정으로 바꿀 수 있어야 합니다.
func TestConfigurableSignalRules(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, kst).Unix()
	var pts [][2]float64
	for ts := now - 1500; ts <= now; ts += 120 {
		pts = append(pts, [2]float64{float64(ts), 100})
	}
	def := defaultTrading()
	if _, _, ok := entryMetrics(pts, 100.2, now, def); ok {
		t.Fatal("0.2% momentum passed the default 0.3% floor")
	}
	loose := normalizeTrading(TradingSettings{MomentumMinPct: 0.1})
	if m, _, ok := entryMetrics(pts, 100.2, now, loose); !ok || m < 0.0019 {
		t.Fatal("lowered momentum floor not applied")
	}
	tight := normalizeTrading(TradingSettings{MomentumMaxPct: 1})
	if _, _, ok := entryMetrics(pts, 102, now, tight); ok {
		t.Fatal("2% momentum passed a 1% ceiling")
	}
	late := time.Date(2026, 12, 18, 14, 45, 0, 0, kst)
	if def.entryWindow(late, 0) || !normalizeTrading(TradingSettings{EntryEnd: "15:00"}).entryWindow(late, 0) {
		t.Fatal("entry end time not applied")
	}
	early := time.Date(2026, 12, 18, 9, 5, 0, 0, kst)
	if def.entryWindow(early, 0) || !normalizeTrading(TradingSettings{EntryStart: "09:00"}).entryWindow(early, 0) {
		t.Fatal("entry start time not applied")
	}
	q := &IndexQuote{OK: true, Symbol: "KOSPI", ChangeRate: -2.5, RecoveryPP: 0.1}
	if ok, _ := evaluateIndexFilter(q, def); ok {
		t.Fatal("crash not blocked by default")
	}
	if ok, _ := evaluateIndexFilter(q, normalizeTrading(TradingSettings{IndexCrashPct: 4})); !ok {
		t.Fatal("index crash threshold not applied")
	}
}

// 모델이 후보 줄을 꾸미거나 머리말을 붙여도 읽고, 한 줄이 틀려도 나머지는 살립니다.
func TestParsePicksTolerant(t *testing.T) {
	raw := "오늘의 후보입니다.\n\n- **PICK|005930|삼성전자|KOSPI**\n2. PICK| 000660 | SK하이닉스 | KOSDAQ ([출처](https://example.org))\nPICK|12345|틀린코드|KOSPI\nPICK|035420|NAVER|NYSE\n\n## 근거\nPICK|373220|LG에너지솔루션|KOSPI"
	got := parsePicks(raw)
	if len(got) != 2 || got[0] != (pick{"005930", "삼성전자", "KOSPI"}) || got[1] != (pick{"000660", "SK하이닉스", "KOSDAQ"}) {
		t.Fatalf("%+v", got)
	}
	if parsePicks("후보 없음") != nil {
		t.Fatal("picks from nothing")
	}
}

func waitMorning(t *testing.T, s *store, done func(morningReport) bool) morningReport {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var r morningReport
		s.mu.Lock()
		ok := readJSON(s.path("morning.json"), &r)
		s.mu.Unlock()
		if ok && done(r) {
			return r
		}
	}
	t.Fatal("morning report did not finish")
	return morningReport{}
}

// 한 번 실패해도 08시대 안에서 다시 시도하고, 실패 원인을 남깁니다.
func TestMorningRetriesAndRecordsCause(t *testing.T) {
	_, s := testEngine(t)
	if writeJSONAtomic(s.path("gpt.json"), gptSettings{MorningModel: "gpt-6-luna", Key: "sk-example", Revision: "a"}) != nil {
		t.Fatal("setup")
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	var calls atomic.Int32
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Unsupported parameter: max_tool_calls"}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[{"type":"web_search_call","status":"completed"},{"type":"message","content":[{"type":"output_text","text":"후보\n- PICK|005930|삼성전자|KOSPI","annotations":[{"type":"url_citation","url":"https://example.org/a"}]}]}]}`))}, nil
	})}
	tm := time.Date(2026, 12, 17, 8, 0, 2, 0, kst)
	s.mu.Lock()
	s.scheduleMorning(defaultTrading(), tm)
	s.mu.Unlock()
	r := waitMorning(t, s, func(r morningReport) bool { return r.Status != morningRunning })
	if r.Status != "조회 실패 HTTP 400" || !strings.Contains(r.Detail, "max_tool_calls") || r.Attempts != 1 {
		t.Fatalf("%+v", r)
	}
	s.mu.Lock()
	s.scheduleMorning(defaultTrading(), tm.Add(time.Minute)) // 2분 안에는 다시 시도하지 않음
	s.mu.Unlock()
	if calls.Load() != 1 {
		t.Fatal("retried too soon")
	}
	s.mu.Lock()
	s.scheduleMorning(defaultTrading(), tm.Add(3*time.Minute))
	s.mu.Unlock()
	r = waitMorning(t, s, func(r morningReport) bool { return r.Attempts == 2 && r.Status != morningRunning })
	if r.Status != morningDone || len(r.Picks) != 1 || len(s.dailyPicks("2026-12-17")) != 1 {
		t.Fatalf("%+v", r)
	}
	s.mu.Lock()
	s.scheduleMorning(defaultTrading(), tm.Add(10*time.Minute)) // 완료 후에는 다시 실행하지 않음
	msg := s.runMorningNow(tm.Add(11 * time.Minute))            // 수동 실행은 가능
	s.mu.Unlock()
	waitMorning(t, s, func(r morningReport) bool { return r.Attempts == 3 && r.Status != morningRunning })
	if calls.Load() != 3 || !strings.Contains(msg, "시작") {
		t.Fatal(calls.Load(), msg)
	}
}

func apiServer(t *testing.T) (*server, *store) {
	t.Helper()
	_, s := testEngine(t)
	cfg := &Config{ProxyToken: "proxy-token-secret", CommandToken: "command-token-secret", AnalysisToken: "analysis-token-secret",
		ClientSecret: "toss-client-secret", Trading: defaultTrading(), TradingSet: true}
	cfg.Trading.Mode = "paper"
	cfg.Trading.StopLossPct = 1.5
	if s.saveConfig(cfg) != nil {
		t.Fatal("config")
	}
	now := time.Now().In(kst)
	day := now.Format("2006-01-02")
	s.saveTrades([]*TradeRecord{
		{ID: "t1", Date: day, Symbol: "005930", Name: "삼성전자", Mode: "paper", Qty: 2, BuyPrice: 100000, BuyTime: now.Unix() - 3600, Status: "CLOSED", SellPrice: 102000, SellTime: now.Unix() - 1800, SellReason: "익절 (모의)", PnL: 3300, ReturnRate: 0.0165},
		{ID: "t2", Date: day, Symbol: "000660", Name: "SK하이닉스", Mode: "paper", Qty: 1, BuyPrice: 200000, BuyTime: now.Unix() - 3000, Status: "CLOSED", SellPrice: 197600, SellTime: now.Unix() - 600, SellReason: "손절 (모의)", PnL: -3060, ReturnRate: -0.0153},
	})
	s.saveSignals([]*SignalRecord{{ID: "sig1", Date: day, Symbol: "005930", Name: "삼성전자", Side: "BUY", SignalPrice: 100000, CreatedAt: now.Unix() - 3700, Outcome: "TP", OutcomeRate: 0.02, FinalDecision: "approve"}})
	s.saveModelJudgments([]*ModelJudgment{{ID: "j1", DecisionID: "sig1", Model: "muse", Action: "approve", Reason: "추세 양호", ReceivedAt: now.Unix() - 3650}})
	s.engineLog("경고: 테스트 경보")
	return &server{store: s, engine: &engine{store: s}}, s
}

func apiGet(srv *server, path, token string) (*httptest.ResponseRecorder, map[string]any) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	srv.handleLLMAPI(w, req)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// 조회 API: 분석 토큰으로 읽고, 토큰·키는 응답에 나오지 않습니다.
func TestLLMReadAPI(t *testing.T) {
	srv, _ := apiServer(t)
	if w, _ := apiGet(srv, "/toss-proxy/api/status", ""); w.Code != 401 {
		t.Fatal("unauthenticated read", w.Code)
	}
	if w, _ := apiGet(srv, "/toss-proxy/api/status", "wrong"); w.Code != 401 {
		t.Fatal("wrong token", w.Code)
	}
	for _, path := range []string{"", "/status", "/daily", "/trades", "/signals", "/performance?days=7", "/logs", "/settings", "/morning"} {
		w, out := apiGet(srv, "/toss-proxy/api"+path, "analysis-token-secret")
		if w.Code != 200 || out == nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if body := w.Body.String(); strings.Contains(body, "token-secret") || strings.Contains(body, "toss-client-secret") {
			t.Fatalf("%s leaks a secret", path)
		}
	}
	_, status := apiGet(srv, "/toss-proxy/api/status", "analysis-token-secret")
	if status["mode"] != "paper" || status["rules"].(map[string]any)["stopLossPct"].(float64) != 1.5 {
		t.Fatalf("%v", status)
	}
	_, daily := apiGet(srv, "/toss-proxy/api/daily", "analysis-token-secret")
	if len(daily["trades"].([]any)) != 2 || len(daily["signals"].([]any)) != 1 || len(daily["warnings"].([]any)) != 1 {
		t.Fatalf("%v", daily)
	}
	sig := daily["signals"].([]any)[0].(map[string]any)
	if len(sig["judgments"].([]any)) != 1 || sig["outcome"] != "TP" {
		t.Fatalf("%v", sig)
	}
	_, perf := apiGet(srv, "/toss-proxy/api/performance", "analysis-token-secret")
	total := perf["total"].(map[string]any)
	if total["trades"].(float64) != 2 || total["pnl"].(float64) != 240 || total["wins"].(float64) != 1 {
		t.Fatalf("%v", total)
	}
	if w, _ := apiGet(srv, "/toss-proxy/api/daily?date=20261218", "analysis-token-secret"); w.Code != 400 {
		t.Fatal("bad date accepted")
	}
	if w, _ := apiGet(srv, "/toss-proxy/api/nope", "analysis-token-secret"); w.Code != 404 {
		t.Fatal("unknown endpoint")
	}
	// 헤더를 넣지 못하는 도구는 ?token= 으로도 읽을 수 있습니다.
	if w, _ := apiGet(srv, "/toss-proxy/api/status?token=analysis-token-secret", ""); w.Code != 200 {
		t.Fatal("query token")
	}
}

func mcpCall(srv *server, token, body string) (*httptest.ResponseRecorder, map[string]any) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/toss-proxy/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	srv.handleMCP(w, req)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func toolNames(out map[string]any) string {
	var names []string
	for _, v := range out["result"].(map[string]any)["tools"].([]any) {
		names = append(names, v.(map[string]any)["name"].(string))
	}
	return strings.Join(names, ",")
}

// MCP: 초기화, 도구 목록, 도구 호출. 판단 제출은 명령 토큰에서만 보입니다.
func TestMCPServer(t *testing.T) {
	srv, s := apiServer(t)
	if w, _ := mcpCall(srv, "wrong", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); w.Code != 401 {
		t.Fatal("unauthenticated mcp")
	}
	_, out := mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{}}}`)
	if out["result"].(map[string]any)["protocolVersion"] != "2025-03-26" || out["id"].(float64) != 1 {
		t.Fatalf("%v", out)
	}
	if w, _ := mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); w.Code != 202 || w.Body.Len() != 0 {
		t.Fatal("notification", w.Code)
	}
	_, out = mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if names := toolNames(out); !strings.Contains(names, "get_status") || !strings.Contains(names, "get_daily") || strings.Contains(names, "submit_judgment") {
		t.Fatal(names)
	}
	_, out = mcpCall(srv, "command-token-secret", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if !strings.Contains(toolNames(out), "submit_judgment") {
		t.Fatal("command token cannot submit")
	}
	_, out = mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"get_performance","arguments":{"days":7}}}`)
	res := out["result"].(map[string]any)
	var perf map[string]any
	if res["isError"] != nil || json.Unmarshal([]byte(res["content"].([]any)[0].(map[string]any)["text"].(string)), &perf) != nil || perf["total"].(map[string]any)["trades"].(float64) != 2 {
		t.Fatalf("%v", out)
	}
	// 조회 전용 토큰으로는 판단을 제출할 수 없습니다.
	_, out = mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"submit_judgment","arguments":{"decisionId":"sig1","action":"approve","model":"claude"}}}`)
	if out["result"].(map[string]any)["isError"] != true || len(s.loadModelJudgments()) != 1 {
		t.Fatalf("%v", out)
	}
	// 명령 토큰: 주모델이 아닌 모델의 판단은 참고 기록으로만 남습니다.
	_, out = mcpCall(srv, "command-token-secret", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"submit_judgment","arguments":{"decisionId":"sig1","action":"reject","model":"claude","reason":"과열"}}}`)
	if out["result"].(map[string]any)["isError"] != nil || s.loadDecision() != nil {
		t.Fatalf("%v %v", out, s.loadDecision())
	}
	found := false
	for _, j := range s.loadModelJudgments() {
		found = found || j.Model == "claude" && j.Action == "reject" && !j.Applied
	}
	if !found {
		t.Fatalf("reference judgment not recorded: %v", out)
	}
	_, out = mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":6,"method":"nope"}`)
	if out["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatalf("%v", out)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/toss-proxy/mcp", nil)
	req.Header.Set("Authorization", "Bearer analysis-token-secret")
	srv.handleMCP(w, req)
	if w.Code != 405 {
		t.Fatal("GET accepted")
	}
}

// 주도 모델만 승인하고 다른 모델이 유보·거절하면 진입하지 않습니다.
func TestBuyApprovalNeedsConsensus(t *testing.T) {
	c := gptSettings{Mode: "internal", Key: "sk-x", Revision: "r", Model: "lead", BackupModel: "b", Wait: 60}
	row := func(lead string, others ...string) *comparison {
		r := &comparison{ID: "x", Side: "BUY", Model: "lead", Revision: "r", Created: 100, PrimaryAt: 110, BackupModel: "b", opinion: opinion{Verdict: lead}}
		for i, v := range others {
			r.Observers = append(r.Observers, modelReview{Model: []string{"b", "c"}[i], opinion: opinion{Verdict: v}})
		}
		return r
	}
	for name, tc := range map[string]struct {
		r    *comparison
		now  int64
		want string
	}{
		"모두 승인":         {row("approve", "approve", "approve"), 120, "approve"},
		"2대1 승인":        {row("approve", "approve", "abstain"), 120, "approve"},
		"주도만 승인(유보 2)":  {row("approve", "abstain", "abstain"), 120, "reject"},
		"주도만 승인(거절 1)":  {row("approve", "reject"), 120, "reject"},
		"다른 모델 응답 대기":   {row("approve", "pending", "pending"), 120, ""},
		"기한까지 무응답":      {row("approve", "pending", "pending"), 200, "reject"},
		"주도 거절은 그대로":    {row("reject", "approve", "approve"), 120, "reject"},
		"모델 하나면 단독 승인":  {row("approve"), 120, "approve"},
		"응답 대기 중 이미 과반": {row("approve", "approve", "pending"), 120, "approve"},
	} {
		if got := c.pick(tc.r, tc.now).Verdict; got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
	solo := c
	solo.SoloApprove = true
	if solo.pick(row("approve", "abstain", "abstain"), 120).Verdict != "approve" {
		t.Error("solo approval setting ignored")
	}
	sell := row("sell", "hold", "hold")
	sell.Side = "SELL"
	if c.pick(sell, 120).Verdict != "sell" {
		t.Error("consensus must not apply to sells")
	}
}

// 보유 중 하루 손실 한도에 닿으면 남은 포지션을 청산하고, 새 진입 금액은 남은 손실 여유 안으로 줄입니다.
func TestDailyLossLimitWhileHolding(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 15, 0, 0, kst)
	e, s, m := liveExitEngine(t, now)
	m.holdings = map[string]int{"005930": 2}
	m.prices = map[string]string{"005930": "99500"} // -0.5%: 손절선(-1.2%)에는 닿지 않음
	st := heldState(now, 100000, "005930")
	st.RealizedToday = -29500
	s.saveState(st)
	e.tickLocked("test")
	if len(m.sells) != 1 || m.sells[0] != "SELL 005930 2" {
		t.Fatalf("sells=%v logs=%v", m.sells, s.recentLogLines(5))
	}
	if p := s.loadState().Pending; p == nil || p.Reason != lossLimitReason {
		t.Fatalf("%+v", p)
	}

	set := defaultTrading() // 한도 3만 원, 종목당 자동 상한 약 196만 원
	empty := newState()
	full := entryBudget(set, empty)
	empty.RealizedToday = -21000
	if got := entryBudget(set, empty); got >= full/2 || got <= 0 {
		t.Fatalf("entry size ignores realized loss: %v of %v", got, full)
	}
	held := newState()
	held.Positions = []*Position{{Symbol: "000660", Qty: 10, EntryPrice: 190000}} // 190만 원 보유: 손절 시 약 2.9만 원
	if got := entryBudget(set, held); got > 100000 {
		t.Fatalf("entry size ignores open risk: %v", got)
	}
}
