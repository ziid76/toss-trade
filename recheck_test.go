package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetrySettingsAndEarlyTrigger(t *testing.T) {
	_, s, _ := setupRoles(t)
	f := url.Values{"gpt_action": {"save"}, "gpt_mode": {"internal"}, "gpt_model": {modelPresets[0]}, "gpt_wait": {"60"}, "retry_count": {"2"}, "retry_first": {"2"}, "retry_every": {"4"}, "retry_ttl": {"8"}, "retry_chase": {"0.7"}, "retry_events": {"on"}}
	msg := s.gptAdmin(f)
	p := s.gptSettings().retryPolicy()
	if p != (retryPolicy{2, 2, 4, 8, true, 0.7}) {
		t.Fatal(msg, p)
	}
	f.Set("retry_ttl", "7")
	s.gptAdmin(f)
	if s.gptSettings().retryPolicy() != p {
		t.Fatal("invalid TTL accepted")
	}
	a := entryRound{At: 100, Indicators: &Indicators{Bar: 90, Values: map[string]float64{"rvol5": 1}}}
	q := &Indicators{At: 160, Bar: 150, Values: map[string]float64{"rvol5": 1.5}}
	if p.trigger(a, 1, q, 159) != "" || p.trigger(a, 1, q, 160) == "" || p.trigger(a, 1, nil, 219) != "" || p.trigger(a, 1, nil, 220) == "" || p.trigger(a, 2, nil, 339) != "" {
		t.Fatal("retry timing")
	}
}
func TestDeferredBuyRounds(t *testing.T) {
	e, s, c := setupRoles(t)
	old := gptHTTP
	defer func() { gptHTTP = old }()
	var calls atomic.Int32
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		var body struct{ Model, Input string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		calls.Add(1)
		v := "abstain"
		if body.Model == c.CompareModels[0] || strings.Contains(body.Input, "reassessment") {
			v = "approve"
		}
		data, _ := json.Marshal(opinion{v, "test reason"})
		raw, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(data)}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})}
	now := time.Now().Unix() - 200
	p := &PendingDecision{ID: "defer", Symbol: "005930", Mode: "paper", Price: 100, Avg30: 99, QtyEst: 2, CreatedAt: now, ExpiresAt: now + 1200, TwoStage: true, ReviewRevision: c.Revision}
	st := s.loadState()
	st.PendingDecision = p
	set := defaultTrading()
	set.Mode = "paper"
	set.RequireMuse = true
	tick := func(at int64) { e.processWatches(nil, st, c, set, []string{p.Symbol, "000660"}, nil, nil, at) }
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := func() {
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			s.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			s.mu.Lock()
			r := s.comparisons().find(p.ID)
			if r == nil {
				t.Fatal("missing comparison")
			}
			ready := true
			for _, v := range r.reviews() {
				if v.Verdict == "pending" {
					ready = false
				}
			}
			if ready {
				return
			}
		}
		t.Fatal("timeout")
	}
	s.startReview(*p, now)
	wait()
	tick(now + 20)
	if st.PendingDecision != nil || !st.watching(p.Symbol) || st.watching("000660") || p.ExpiresAt != now+600 {
		t.Fatal("scan blocked", st.Rechecks)
	}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	st = s.loadState()
	req := *p
	req.Price = 101
	if !s.launchRecheck(c, req, now+180, "시간 경과") || s.launchRecheck(c, req, now+180, "중복") {
		t.Fatal("duplicate round")
	}
	wait()
	tick(now + 210)
	if calls.Load() != 5 || len(st.Rechecks) != 0 || st.PendingDecision == nil || s.internalBuy(c, st.PendingDecision, now+210) != "approve" {
		t.Fatal(calls.Load(), s.comparisons())
	}
	s.markReviews(map[string]float64{p.Symbol: 98}, now+250)
	s.markReviews(map[string]float64{p.Symbol: 104}, now+900)
	s.markReviews(map[string]float64{p.Symbol: 102}, now+1080)
	r := s.comparisons().find(p.ID)
	if len(r.Rounds) != 2 || r.Rounds[0].Votes[0].Verdict != "abstain" || r.Rounds[1].Votes[0].Verdict != "approve" || r.Rounds[1].MAE >= 0 || r.Rounds[1].MFE < 0.029 || r.Rounds[1].Return >= 0.01 || !strings.Contains(s.retryPanel(), "+4.00%") {
		t.Fatal(r)
	}
}
func TestRetryConsentAndPriceLimit(t *testing.T) {
	e, s, c := setupRoles(t)
	r := roleRow(c, "BUY", "live", 100)
	r.Rounds = []entryRound{{At: 100}, {At: 280}}
	s.saveComparisons(comparisons{r})
	st := s.loadState()
	p := &PendingDecision{ID: r.ID, Symbol: r.Symbol, Price: 100, Mode: r.Mode, CreatedAt: r.Created, ExpiresAt: 700, QtyEst: r.QtyEst, ReviewRevision: c.Revision, TwoStage: true}
	st.Rechecks = []*PendingDecision{p}
	tick := func() { e.processWatches(nil, st, c, defaultTrading(), []string{r.Symbol}, nil, nil, 300) }
	tick()
	if st.PendingDecision != nil || !st.watching(r.Symbol) {
		t.Fatal("live consent bypassed")
	}
	r.Leader, r.Human = r.Model, "approve"
	s.saveComparisons(comparisons{r})
	tick()
	if st.PendingDecision != p || len(st.Rechecks) > 0 {
		t.Fatal("approved retry not restored")
	}
	st.Snapshots = map[string][][2]float64{}
	for i := 0; i < 15; i++ {
		st.Snapshots[r.Symbol] = append(st.Snapshots[r.Symbol], [2]float64{float64(2000 - i*60), 100})
	}
	set := defaultTrading()
	set.Avg30DeviationCapPct = 2
	if _, _, ok := retryPrice(st, p, set, c.retryPolicy(), 100.5, 2000); !ok {
		t.Fatal("valid price rejected")
	}
	if _, _, ok := retryPrice(st, p, set, c.retryPolicy(), 101.1, 2000); ok {
		t.Fatal("chasing allowed")
	}
}

func TestLastAbstentionClosed(t *testing.T) {
	e, s, c := setupRoles(t)
	r := roleRow(c, "BUY", "paper", 100)
	r.Verdict = "abstain"
	r.Observers[0].Verdict = "abstain"
	r.Rounds = []entryRound{{At: 100}, {At: 280}, {At: 460}}
	s.saveComparisons(comparisons{r})
	st := s.loadState()
	st.Rechecks = []*PendingDecision{{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, CreatedAt: r.Created, ExpiresAt: 700, QtyEst: r.QtyEst, ReviewRevision: c.Revision}}
	e.processWatches(nil, st, c, defaultTrading(), []string{r.Symbol}, nil, nil, 480)
	if len(st.Rechecks) != 0 || st.PendingDecision != nil || s.comparisons().find(r.ID).FinalDecision != "reject" {
		t.Fatal("last abstention not closed")
	}
}
