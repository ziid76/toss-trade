package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func postDecision(s *store, token, body string) *httptest.ResponseRecorder {
	srv := server{store: s}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/toss-proxy/decision", strings.NewReader(body))
	req.Header.Set("X-Proxy-Token", token)
	srv.handleDecision(w, req)
	return w
}

// 틀린 decisionId가 붙은 sell은 전량 청산이 되면 안 되고, id 없는 sell·scope=all만 전량 청산입니다.
func TestSellCommandScope(t *testing.T) {
	e, s := testEngine(t)
	cfg := &Config{ProxyToken: "tok", Trading: defaultTrading(), TradingSet: true}
	cfg.Trading.Mode = "paper"
	if s.saveConfig(cfg) != nil {
		t.Fatal("config")
	}
	st := newState()
	st.Positions = []*Position{{Symbol: "005930", Qty: 2, EntryPrice: 100, Mode: "paper"}}
	s.saveState(st)

	if w := postDecision(s, "tok", `{"decisionId":"stale-id","action":"sell","model":"muse"}`); w.Code != 409 || s.loadDecision() != nil {
		t.Fatalf("stale id accepted: %d %s", w.Code, w.Body.String())
	}
	// 예전에 저장된(범위 표시 없는) 명령이 남아 있어도 엔진은 전량 청산하지 않습니다.
	s.saveDecision(&DecisionData{DecisionID: "stale-id", Action: "sell", Model: "muse", ReceivedAt: time.Now().Unix()})
	e.processDecisionFile(st)
	if st.ForceClose {
		t.Fatal("unmatched sell liquidated everything")
	}
	s.clearDecision()

	if w := postDecision(s, "tok", `{"action":"sell","model":"muse","reason":"전량 정리"}`); w.Code != 200 {
		t.Fatalf("id-less sell rejected: %d %s", w.Code, w.Body.String())
	}
	if d := s.loadDecision(); d == nil || d.Scope != "all" {
		t.Fatalf("scope not recorded: %+v", d)
	}
	e.processDecisionFile(st)
	if !st.ForceClose {
		t.Fatal("explicit liquidation ignored")
	}
}

// 명령 전용 토큰을 만들면 조회용 프록시 토큰으로는 명령을 보낼 수 없습니다.
func TestCommandTokenSeparatesCommands(t *testing.T) {
	_, s := testEngine(t)
	cfg := &Config{ProxyToken: "read", CommandToken: "write", Trading: defaultTrading(), TradingSet: true}
	if s.saveConfig(cfg) != nil {
		t.Fatal("config")
	}
	if w := postDecision(s, "read", `{"action":"sell","model":"muse"}`); w.Code != 401 || s.loadDecision() != nil {
		t.Fatalf("proxy token sent a command: %d", w.Code)
	}
	if w := postDecision(s, "write", `{"action":"sell","model":"muse"}`); w.Code != 200 {
		t.Fatalf("command token rejected: %d %s", w.Code, w.Body.String())
	}
	// 조회는 계속 프록시 토큰으로 됩니다.
	if museRequest(t, s, "read", "", "") == nil {
		t.Fatal("state read")
	}
	srv := server{store: s, engine: &engine{store: s}}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/toss-proxy/engine", nil)
	req.Header.Set("X-Proxy-Token", "write")
	srv.handleEngineRun(w, req)
	if w.Code != 405 {
		t.Fatalf("engine run accepted GET: %d", w.Code)
	}
}

// 5번 틀리면 올바른 비밀번호도 잠금 동안 거절하고, 다른 접속지는 영향받지 않습니다.
func TestLoginLockout(t *testing.T) {
	_, s := testEngine(t)
	srv := &server{store: s}
	hash := hashPassword("correct-password")
	loginMu.Lock()
	loginRecords = map[string]*loginRecord{}
	loginMu.Unlock()
	from := func(addr string) *http.Request {
		r := httptest.NewRequest("POST", "/toss-proxy/admin", nil)
		r.RemoteAddr = addr
		return r
	}
	for i := 0; i < loginFreeTries; i++ {
		if srv.checkLogin(from("203.0.113.9:1000"), "wrong", hash) {
			t.Fatal("wrong password accepted")
		}
	}
	if srv.checkLogin(from("203.0.113.9:1001"), "correct-password", hash) {
		t.Fatal("locked client logged in")
	}
	if !srv.checkLogin(from("198.51.100.7:1000"), "correct-password", hash) {
		t.Fatal("other client was locked out")
	}
	// Caddy 뒤에서는 전달된 실제 접속지로 구분하고, 직접 접속이면 헤더를 믿지 않습니다.
	r := from("127.0.0.1:5000")
	r.Header.Set("X-Forwarded-For", "10.0.0.1, 203.0.113.9")
	if loginClient(r) != "203.0.113.9" {
		t.Fatal(loginClient(r))
	}
	r = from("203.0.113.50:5000")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if loginClient(r) != "203.0.113.50" {
		t.Fatal(loginClient(r))
	}
}

// 경로 재생: 먼저 닿은 기준으로 끝나고, 손절선을 뚫은 폭도 반영합니다.
func TestReplayExit(t *testing.T) {
	path := [][2]float64{{50, 130}, {100, 100.5}, {160, 98.0}, {220, 103}}
	if rate, label, ok := replayExit(path, 100, 100, 0.02, -0.012); !ok || label != "손절" || rate > -0.0199 || rate < -0.0201 {
		t.Fatalf("%v %s %v", rate, label, ok)
	}
	// 손절을 넓히면 같은 경로에서 익절이 됩니다(신호 이전 표본은 무시).
	if rate, label, _ := replayExit(path, 100, 100, 0.02, -0.03); label != "익절" || rate < 0.0299 {
		t.Fatalf("%v %s", rate, label)
	}
	if _, label, ok := replayExit(path[:2], 100, 100, 0.02, -0.012); !ok || label != "장마감" {
		t.Fatal(label)
	}
	if _, _, ok := replayExit(nil, 100, 0, 0.02, -0.012); ok {
		t.Fatal("empty path produced a result")
	}
}

// 기록된 경로는 백테스트가 다시 읽을 수 있어야 합니다.
func TestSignalPathsRecorded(t *testing.T) {
	_, s := testEngine(t)
	sigs := []*SignalRecord{{ID: "a", Date: "2026-12-18", Symbol: "005930", Side: "BUY", SignalPrice: 100, CreatedAt: 10}, {ID: "b", Date: "2026-12-18", Symbol: "000660", Side: "SELL", SignalPrice: 100, CreatedAt: 10}}
	s.recordSignalPaths(sigs, map[string]float64{"005930": 101, "000660": 99}, "2026-12-18", "10:00", 60)
	s.recordSignalPaths(sigs, map[string]float64{"005930": 102}, "2026-12-18", "10:01", 120)
	s.recordSignalPaths(sigs, map[string]float64{"005930": 150}, "2026-12-18", "15:20", 999)
	p := s.loadPaths("2026-12-18")
	if len(p) != 1 || len(p["a"]) != 2 || p["a"][1] != [2]float64{120, 102} {
		t.Fatalf("%v", p)
	}
}
