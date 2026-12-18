package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func museRequest(t *testing.T, s *store, token, id, action string) map[string]any {
	t.Helper()
	srv := server{store: s}
	w := httptest.NewRecorder()
	var req *http.Request
	if action == "" {
		req = httptest.NewRequest("GET", "/toss-proxy/state", nil)
		req.Header.Set("X-Proxy-Token", token)
		srv.handleState(w, req)
	} else {
		body, _ := json.Marshal(map[string]string{"decisionId": id, "action": action, "model": "Muse", "reason": "판단 근거"})
		req = httptest.NewRequest("POST", "/toss-proxy/decision", strings.NewReader(string(body)))
		req.Header.Set("X-Proxy-Token", token)
		srv.handleDecision(w, req)
	}
	var result map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	return result
}

func TestMuseObserverHistoryAndDisplay(t *testing.T) {
	_, s, c := setupRoles(t)
	now := time.Now().Unix()
	r := roleRow(c, "BUY", "paper", now)
	r.Verdict = "reject"
	s.saveComparisons(comparisons{r})
	st := newState()
	st.PendingDecision = &PendingDecision{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, CreatedAt: now, ExpiresAt: now + 1200, QtyEst: r.QtyEst, ReviewRevision: c.Revision, TwoStage: true}
	st.PendingSell = &PendingSell{ID: "exit", Symbol: "000660", Mode: "paper", CreatedAt: now, ExpiresAt: now + 600}
	s.saveState(st)
	if out := museRequest(t, s, "observer", r.ID, "approve"); out["applied"] != false || out["duplicate"] == true {
		t.Fatal(out)
	}
	if out := museRequest(t, s, "observer", r.ID, "hold"); out["duplicate"] != true {
		t.Fatal(out)
	}
	museRequest(t, s, "observer", "exit", "hold")
	if out := museRequest(t, s, "observer", "exit", "sell"); out["duplicate"] != true {
		t.Fatal(out)
	}
	state := museRequest(t, s, "observer", "", "")
	buy := state["pendingDecision"].(map[string]any)
	sell := state["pendingSell"].(map[string]any)
	if buy["museReviewed"] != true || buy["museAction"] != "approve" || buy["museReason"] != "판단 근거" || sell["museAction"] != "hold" || sell["museReviewed"] != true {
		t.Fatal(buy, sell)
	}
	if len(s.loadModelJudgments()) != 2 || s.loadDecision() != nil || s.loadState().PendingSell.MuseAction != "" || s.reviewAction(st.PendingDecision, now) != "reject" {
		t.Fatal("observer changed internal authority")
	}
	// Reproduce a pre-upgrade hold that overwrote the original approval.
	rows := s.loadModelJudgments()
	rows = append(rows, &ModelJudgment{DecisionID: r.ID, Model: "muse", Action: "hold", Side: "BUY", ReceivedAt: now})
	s.saveModelJudgments(rows)
	srv := server{store: s}
	d := srv.buildTodayDataForDate(time.Unix(now, 0).In(kst).Format("2006-01-02"))
	if len(d.MuseBuys) != 1 || !strings.Contains(d.MuseBuys[0], "승인 (참고)") || !strings.Contains(d.MuseBuys[0], "판단 근거") {
		t.Fatal(d.MuseBuys)
	}
	for _, row := range srv.runBacktestSimulation(2, -1.2).RecentSignals {
		if row.ID == r.ID {
			for _, v := range row.BuyVotes {
				if v.Model == "muse" && v.Action == "approve" && !v.Applied {
					return
				}
			}
		}
	}
	t.Fatal("missing Muse buy approval")
}

func TestBuyHoldReconsiderationReachesEngine(t *testing.T) {
	e, s := testEngine(t)
	s.saveConfig(&Config{ProxyToken: "test"})
	now := time.Now().Unix()
	st := newState()
	st.PendingDecision = &PendingDecision{ID: "buy", Symbol: "005930", CreatedAt: now - 600, ExpiresAt: now + 600}
	s.saveState(st)
	museRequest(t, s, "test", "buy", "hold")
	st = s.loadState()
	e.processDecisionFile(st)
	s.saveState(st)
	if out := museRequest(t, s, "test", "buy", "approve"); out["duplicate"] != true {
		t.Fatal(out)
	}
	info := museRequest(t, s, "test", "", "")["pendingDecision"].(map[string]any)
	if info["museReviewed"] != true || info["museHoldUntil"] == nil {
		t.Fatal(info)
	}
	st.PendingDecision.MuseActionAt = now - 550
	s.saveState(st)
	rows := s.loadModelJudgments()
	rows[0].ReceivedAt = now - 550
	s.saveModelJudgments(rows)
	if info := museRequest(t, s, "test", "", "")["pendingDecision"].(map[string]any); info["museReviewed"] != false {
		t.Fatal(info)
	}
	if out := museRequest(t, s, "test", "buy", "approve"); out["applied"] != true {
		t.Fatal(out)
	}
	st = s.loadState()
	e.processDecisionFile(st)
	if st.Approved == nil || st.Approved.ID != "buy" {
		t.Fatal("reconsideration discarded")
	}
}

func TestBuyDecisionDuplicate(t *testing.T) {
	now := int64(1_800_000_000)
	pd := &PendingDecision{ID: "dec1"}
	if buyDecisionDuplicate(pd, now) {
		t.Fatal("undecided signal must accept a command")
	}
	markBuyDecision(pd, "approve", now)
	if !buyDecisionDuplicate(pd, now+60) {
		t.Fatal("approve is final; later hold must be duplicate")
	}

	pd = &PendingDecision{ID: "dec2"}
	markBuyDecision(pd, "hold", now)
	if !buyDecisionDuplicate(pd, now+300) {
		t.Fatal("hold must suppress re-judgment at the next 5m check")
	}
	if buyDecisionDuplicate(pd, now+museHoldSuppressSeconds) {
		t.Fatal("one re-judgment after the suppress window must be allowed")
	}
	markBuyDecision(pd, "hold", now+museHoldSuppressSeconds)
	if !buyDecisionDuplicate(pd, now+museHoldSuppressSeconds+3600) {
		t.Fatal("second hold is final for this signal")
	}
}

func TestSimultaneousMuseSubmission(t *testing.T) {
	_, s, _ := setupRoles(t)
	st := newState()
	st.PendingDecision = &PendingDecision{ID: "a", Symbol: "005930", ExpiresAt: time.Now().Unix() + 600}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	srv := server{store: s}
	const n = 8
	replies := make(chan *httptest.ResponseRecorder, n)
	for i := 0; i < n; i++ {
		go func() {
			r := httptest.NewRequest("POST", "/toss-proxy/decision", strings.NewReader(`{"decisionId":"a","action":"approve"}`))
			r.Header.Set("X-Proxy-Token", "observer")
			w := httptest.NewRecorder()
			srv.handleDecision(w, r)
			replies <- w
		}()
	}
	accepted, duplicates := 0, 0
	for i := 0; i < n; i++ {
		w := <-replies
		var out map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out["applied"] != false {
			t.Error(w.Body.String())
			continue
		}
		if out["duplicate"] == true {
			duplicates++
		} else if out["recorded"] == true {
			accepted++
		}
	}
	if accepted != 1 || duplicates != n-1 || len(s.loadModelJudgments()) != 1 {
		t.Fatal(accepted, duplicates)
	}
	st.PendingDecision = nil
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	if out := museRequest(t, s, "observer", "a", "hold"); out["duplicate"] != true {
		t.Fatal(out)
	}
}

// 2026-12-18 사례 재현: approve 뒤 hold 재전송은 duplicate로 응답하고
// 판단 기록도 늘지 않아야 합니다.
func TestHandleDecisionDuplicate(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(&Config{ProxyToken: "test-token"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	st := newState()
	st.PendingDecision = &PendingDecision{
		ID: "dec261218091202f0f0a6", Symbol: "042700", Name: "한미반도체",
		Price: 180200, QtyEst: 5, Mode: "live",
		CreatedAt: now - 300, ExpiresAt: now + 900,
	}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: s}
	post := func(action string) map[string]any {
		body := `{"decisionId":"dec261218091202f0f0a6","action":"` + action + `","reason":"테스트"}`
		req := httptest.NewRequest(http.MethodPost, "/toss-proxy/decision.php", strings.NewReader(body))
		req.Header.Set("X-Proxy-Token", "test-token")
		rec := httptest.NewRecorder()
		srv.handleDecision(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d body %s", action, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if out := post("approve"); out["applied"] != true || out["duplicate"] == true {
		t.Fatalf("first approve must apply: %v", out)
	}
	// 틱 반영 전 재조회에서도 판단 완료로 보여야 합니다.
	if got := s.loadState().PendingDecision; got == nil || got.MuseAction != "approve" {
		t.Fatalf("pending must be marked decided immediately: %+v", got)
	}
	for _, action := range []string{"hold", "hold", "reject"} {
		if out := post(action); out["duplicate"] != true || out["applied"] != false {
			t.Fatalf("%s after approve must be duplicate: %v", action, out)
		}
	}
	if n := len(s.loadModelJudgments()); n != 1 {
		t.Fatalf("duplicate commands must not add judgment records, got %d", n)
	}
	if d := s.loadDecision(); d == nil || d.Action != "approve" {
		t.Fatalf("decision file must keep the first command: %+v", d)
	}
}
