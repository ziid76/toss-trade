package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFlowAIIsolatedAndCausal(t *testing.T) {
	_, s := testEngine(t)
	now := time.Date(2026, 12, 29, 10, 10, 2, 0, kst)
	day, at := now.Format(time.DateOnly), now.Unix()
	state := newState()
	state.Date = day
	state.DayHigh = map[string]float64{"ABC": 110}
	for i, p := range []float64{105, 102, 101, 100, 103, 104} {
		state.Snapshots["ABC"] = append(state.Snapshots["ABC"], [2]float64{float64(at + 60*int64(i-5)), p})
	}
	state.Snapshots["XYZ"] = state.Snapshots["ABC"]
	state.PendingDecision = &PendingDecision{ID: "buy", Symbol: "ABC", Price: 104, Mode: "live", Avg30: 101, CreatedAt: at, ExpiresAt: at + 120, ReviewRevision: "rev"}
	state.PendingSell = &PendingSell{ID: "sell", Symbol: "XYZ", Price: 104, EntryPrice: 100, HighPrice: 110, Reason: "트레일링 매도", Mode: "live", CreatedAt: at, ExpiresAt: at + 120}
	state.OtherSells = []*PendingSell{{ID: "stop", Symbol: "ABC", Price: 104, EntryPrice: 110, Reason: "손절", Mode: "live", CreatedAt: at, ExpiresAt: at + 120}}
	if err := s.saveState(state); err != nil {
		t.Fatal(err)
	}
	set := defaultTrading()
	set.Mode = "live"
	set.SellMode = sellModeTrailing
	cfg := gptSettings{Key: "mock", Mode: "internal", Model: "primary", Revision: "rev"}
	save := func() {
		t.Helper()
		if err := writeJSONAtomic(s.path("gpt.json"), cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.saveConfig(&Config{Trading: set, TradingSet: true}); err != nil {
			t.Fatal(err)
		}
	}
	save()
	before, err := os.ReadFile(s.path("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.quant.Store("XYZ", &Indicators{At: at - 1, Values: map[string]float64{"rvol5": 1.42}})
	calls := 0
	client := &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		calls++
		data, _ := io.ReadAll(req.Body)
		input := string(data)
		for _, key := range []string{"1분 변화 +0.97%", "3분 변화 +2.97%", "5분 변화 -0.95%", "상승률 변화 -2.03%p", "저점(2분 전) 대비 회복 +4.00%"} {
			if !strings.Contains(input, key) {
				t.Errorf("missing %q", key)
			}
		}
		id, verdict := "buy", "reject"
		if strings.Contains(input, "holding_context") {
			id, verdict = "sell", "hold"
			if !strings.Contains(input, "트레일링 매도 기준선 대비") || !strings.Contains(input, "상대 거래량 1.42배") {
				t.Error(input)
			}
		} else if !strings.Contains(input, "reassessment") || !strings.Contains(input, "장중 관측 최고가 대비 -5.45%") {
			t.Error(input)
		}
		if s.flowVotes(day)[id].Action != "pending" {
			t.Fatal("request without reservation")
		}
		body := fmt.Sprintf(`{"status":"completed","usage":{"input_tokens":41},"output":[{"type":"message","content":[{"type":"output_text","text":"{\"verdict\":\"%s\",\"reason\":\"test\"}"}]}]}`, verdict)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	run := func(sec int) {
		stamp := now.Add(time.Duration(sec) * time.Second)
		s.reviewFlowAt(stamp, client, func() time.Time { return stamp })
	}
	run(46) // late review must not be backfilled
	cfg.Mode = "paused"
	save()
	run(1)
	cfg.Mode = "internal"
	set.DisableShadowReview = true
	save()
	run(1)
	set.DisableShadowReview = false
	save()
	if calls != 0 {
		t.Fatal("disabled or stale review sent")
	}
	s.mu.Lock()
	run(2) // the live mutex is never needed
	s.mu.Unlock()
	run(3)
	rows := s.flowVotes(day)
	if len(rows) != 2 || calls != 2 || rows["buy"].Action != "reject" || rows["sell"].Action != "hold" || rows["sell"].Model != "primary" || rows["buy"].At != at+2 || rows["sell"].Done != at+2 || rows["buy"].Usage == nil || rows["buy"].Usage.Input != 41 {
		t.Fatal(rows, calls)
	}
	after, err := os.ReadFile(s.path("state.json"))
	if err != nil || string(before) != string(after) || len(s.comparisons()) != 0 || len(s.loadModelJudgments()) != 0 || len(s.loadSignals()) != 0 || len(s.loadTrades()) != 0 {
		t.Fatal("modified trading state")
	}
	state.Snapshots["ABC"] = append(state.Snapshots["ABC"], [2]float64{float64(at + 60), 200})
	if flowContext(state, "ABC", at, 104, nil) != "" {
		t.Fatal("used a later observation")
	}
	rows = make(map[string]flowVote)
	for i := 0; i < flowDailyLimit; i++ {
		rows[fmt.Sprint(i)] = flowVote{Action: "pending"}
	}
	if err := writeJSONAtomic(s.flowFile(day), rows); err != nil {
		t.Fatal(err)
	}
	run(4)
	if err := os.WriteFile(s.flowFile(day), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	run(5)
	if calls != 2 || s.flowVotes(day) != nil {
		t.Fatal("bypassed cap or overwrote corrupt votes")
	}
}
