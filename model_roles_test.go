package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestInternalResponsesWithoutMuse(t *testing.T) {
	_, s, c := setupRoles(t)
	old := gptHTTP
	defer func() { gptHTTP = old }()
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		var body struct{ Model, Input string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		v := "approve"
		if strings.Contains(body.Input, "return_pct") {
			v = "sell"
		}
		if body.Model != c.Model {
			if v == "approve" {
				v = "reject"
			} else {
				v = "hold"
			}
		}
		data, _ := json.Marshal(opinion{v, "mock"})
		raw, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(data)}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})}
	now := time.Now().Unix()
	buy := PendingDecision{ID: "b", Symbol: "005930", Mode: "paper", QtyEst: 3, Price: 101, Avg30: 100, CreatedAt: now, ExpiresAt: now + 1200, TwoStage: true, ReviewRevision: c.Revision}
	sell := PendingSell{ID: "s", Symbol: buy.Symbol, Mode: buy.Mode, Qty: 3, Price: 105, EntryPrice: 101, CreatedAt: now, ExpiresAt: now + 600, Reason: periodicReason}
	s.mu.Lock()
	s.startReview(buy, now)
	s.startSellReview(sell)
	s.mu.Unlock()
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); {
		s.mu.Lock()
		if len(s.loadModelJudgments()) == 6 {
			defer s.mu.Unlock()
			if s.reviewAction(&buy, now+5) != "approve" || s.internalSell(c, &sell, now+5) != "sell" {
				t.Fatal(s.comparisons())
			}
			for _, j := range s.loadModelJudgments() {
				if j.Applied != (j.Model == c.Model) {
					t.Fatal(j)
				}
			}
			return
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("missing model judgments")
}

func setupRoles(t *testing.T) (*engine, *store, gptSettings) {
	t.Helper()
	e, s := testEngine(t)
	cfg := &Config{ProxyToken: "observer", Trading: defaultTrading(), TradingSet: true}
	cfg.Trading.Mode = "paper"
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	msg := s.gptAdmin(url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-example"}, "gpt_mode": {"internal"}, "gpt_model": {modelPresets[0]}, "backup_model": {modelPresets[1]}, "compare_model": {modelPresets[2]}, "gpt_wait": {"60"}, "solo_approve": {"1"}})
	c := s.gptSettings()
	if c.Mode != "internal" || len(c.reviewModels()) != 3 || c.reviewModels()[0] != c.Model {
		t.Fatal(msg)
	}
	return e, s, c
}
func roleRow(c gptSettings, side, mode string, now int64) comparison {
	return comparison{Side: side, Mode: mode, ID: "signal", Created: now, Model: c.Model, BackupModel: c.BackupModel, Revision: c.Revision, Symbol: "005930", QtyEst: 2, opinion: opinion{"approve", "primary"}, Observers: []modelReview{{Model: c.BackupModel, opinion: opinion{"reject", "backup"}}, {Model: c.CompareModels[0], opinion: opinion{"approve", "observer"}}}}
}
func TestRolePriorityAndBackup(t *testing.T) {
	_, s, c := setupRoles(t)
	r := roleRow(c, "BUY", "paper", 100)
	p := &PendingDecision{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, CreatedAt: 100, ExpiresAt: 900, QtyEst: 2, ReviewRevision: c.Revision}
	for _, tc := range []struct {
		main string
		sec  int64
		want string
	}{
		{"pending", 159, ""}, {"pending", 160, "reject"}, {"error", 101, "reject"}, {"abstain", 102, ""}, {"abstain", 200, ""}, {"approve", 102, "approve"}, {"reject", 103, "reject"},
	} {
		r.Verdict = tc.main
		s.saveComparisons(comparisons{r})
		if got := s.reviewAction(p, tc.sec); got != tc.want {
			t.Errorf("%v got %s", tc, got)
		}
		if tc.want != "" && s.reviewAction(p, tc.sec) != "cancel" {
			t.Fatal("reused")
		}
	}
	r.PrimaryAt = 170
	r.Verdict = "approve"
	if c.pick(&r, 180).Model != c.BackupModel {
		t.Fatal("late response")
	}
	r.Observers[0].Verdict = "error"
	if c.pick(&r, 190).Model != "" {
		t.Fatal("observer promoted")
	}
	s.changePrimary(modelPresets[1], true)
	if s.reviewAction(p, 200) != "cancel" || s.gptSettings().Model != modelPresets[1] {
		t.Fatal("revision")
	}
}
func TestObserverCannotTrade(t *testing.T) {
	_, s, c := setupRoles(t)
	srv := server{store: s}
	for _, model := range []string{"muse", c.Model} {
		for _, action := range []string{"approve", "reject", "sell", "hold"} {
			// Independent signals: a final decision now suppresses follow-ups on the same ID.
			req := httptest.NewRequest("POST", "/toss-proxy/decision", strings.NewReader(`{"action":"`+action+`","decisionId":"sig-`+action+`","model":"`+model+`"}`))
			req.Header.Set("X-Proxy-Token", "observer")
			w := httptest.NewRecorder()
			srv.handleDecision(w, req)
			if w.Code != 200 || s.loadDecision() != nil || !strings.Contains(w.Body.String(), `"applied":false`) {
				t.Fatal(w.Body.String())
			}
		}
	}
	rows := s.loadModelJudgments()
	if len(rows) != 8 || rows[0].Model != "muse" || rows[4].Model == c.Model {
		t.Fatal(rows)
	}
}
func TestInternalExitPaths(t *testing.T) {
	e, s, c := setupRoles(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, kst)
	sec := now.Unix()
	for _, reason := range []string{"익절", periodicReason} {
		for _, v := range []string{"hold", "sell"} {
			r := roleRow(c, "SELL", "paper", sec-1)
			r.Verdict = v
			st := newState()
			p := &Position{Symbol: r.Symbol, Qty: 2, EntryPrice: 100, Mode: r.Mode, Date: "2026-12-17", EntryTime: sec - 1000, LastPeriodicAt: sec - 1, PeriodicSell: sec - 200}
			st.Positions = []*Position{p}
			st.PendingSell = &PendingSell{ID: r.ID, Symbol: p.Symbol, Mode: r.Mode, CreatedAt: r.Created, Qty: 2, Reason: reason, ExpiresAt: sec + 300, MuseAction: "sell"}
			s.saveComparisons(comparisons{r})
			set := s.loadConfig().settings()
			var sell bool
			if reason == periodicReason {
				sell = e.periodicExit(st, set, map[string]float64{p.Symbol: 105}, now) != nil
			} else {
				sell = e.gateSell(st, p, 105, 2, reason, "", set, sec)
			}
			if sell != (v == "sell") {
				t.Fatal(reason, v)
			}
		}
	}
}
func TestInternalLiveAutomaticOnce(t *testing.T) {
	_, s, c := setupRoles(t)
	cfg := s.loadConfig()
	cfg.Trading.Mode = "live"
	s.saveConfig(cfg)
	now := time.Now().Unix()
	for _, side := range []string{"BUY", "SELL"} {
		r := roleRow(c, side, "live", now-1)
		st := newState()
		if side == "BUY" {
			st.PendingDecision = &PendingDecision{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, QtyEst: 2, CreatedAt: r.Created, ExpiresAt: now + 600, ReviewRevision: c.Revision}
		} else {
			r.Verdict = "sell"
			st.Positions = []*Position{{Symbol: r.Symbol, Mode: r.Mode, Qty: 2, EntryTime: now - 100}}
			st.PendingSell = &PendingSell{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, Qty: 2, CreatedAt: r.Created, ExpiresAt: now + 600, Reason: "익절"}
		}
		s.saveState(st)
		s.saveComparisons(comparisons{r})
		var p roleSignal
		if side == "BUY" {
			p = buyRole(st.PendingDecision)
		} else {
			p = sellRole(st.PendingSell)
		}
		if got := s.resolveInternal(c, p, now); got != r.Verdict {
			t.Fatal(side, got)
		}
		// 매수 승인은 한 번만 반영합니다. 매도 판단은 주문이 실제로 나갈 때까지 유지합니다
		// (첫 틱에 주문이 실패해도 '매도'가 '보유'로 바뀌지 않도록). 중복 매도는 엔진의
		// 미체결·보유 수량 확인이 막습니다.
		want := "cancel"
		if side == "SELL" {
			want = "sell"
		}
		if got := s.resolveInternal(c, p, now); got != want {
			t.Fatal("duplicate", side, got)
		}
	}
}
