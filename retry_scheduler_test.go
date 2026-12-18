package main

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallelRetryScheduler(t *testing.T) {
	e, s, c := setupRoles(t)
	now := time.Date(2026, 12, 18, 10, 3, 0, 0, kst)
	at := now.Unix()
	date := now.Format("2006-01-02")
	st := s.loadState()
	st.Date = date
	st.TradesToday = 999 // no entry capacity, but reviews must continue
	candidates := &CandidatesData{Date: date}
	rows := comparisons{}
	var signals []*SignalRecord
	for i, sym := range []string{"005930", "000660", "035420", "035720"} {
		r := roleRow(c, "BUY", "paper", at-180)
		r.ID = sym
		r.Symbol = sym
		r.SignalPrice = 100
		r.Verdict = "abstain"
		r.Observers[0].Verdict = "error"
		r.Rounds = []entryRound{{At: r.Created, Price: 100, Votes: r.reviews()}}
		rows = append(rows, r)
		candidates.Candidates = append(candidates.Candidates, Candidate{Symbol: sym})
		signals = append(signals, &SignalRecord{ID: sym, Symbol: sym, Date: date, Side: "BUY", SignalPrice: 100, Mode: "paper", CreatedAt: r.Created})
		p := &PendingDecision{ID: sym, Symbol: sym, Price: 100, Mode: r.Mode, CreatedAt: r.Created, ExpiresAt: r.Created + 600, QtyEst: r.QtyEst, ReviewRevision: c.Revision, TwoStage: true}
		if i == 3 {
			st.PendingDecision = p
		} else {
			st.Rechecks = append(st.Rechecks, p)
		}
		for k := 0; k < 16; k++ {
			st.Snapshots[sym] = append(st.Snapshots[sym], [2]float64{float64(at - int64(k)*60), 100})
		}
	}
	if s.saveState(st) != nil || s.saveCandidates(candidates) != nil || !s.saveComparisons(rows) || s.saveSignals(signals) != nil {
		t.Fatal("fixture")
	}
	started := make(chan string, 6)
	release := make(chan struct{})
	clock := func() time.Time { return now }
	collect := func(_ *Config, j retryJob) retryData {
		started <- j.signal.Symbol
		<-release
		return retryData{delay: "완성 분봉 미수신"}
	}
	e.dispatchRetries(clock, collect)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		select {
		case sym := <-started:
			seen[sym] = true
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("collection was not parallel")
		}
	}
	_, more := e.planRetries(clock)
	close(release)
	if len(more) != 0 || len(seen) != 3 {
		t.Fatal("duplicate or over capacity")
	}
	for end := time.Now().Add(3 * time.Second); ; {
		s.mu.Lock()
		n := len(e.retryBusy)
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("workers did not exit")
		}
		time.Sleep(time.Millisecond * 5)
	}
	st = s.loadState()
	if st.PendingDecision != nil || len(st.Rechecks) != 4 || st.Rechecks[3].RetryDelay != "다른 종목 데이터 수집 중" {
		t.Fatal(st.Rechecks)
	}
	srv := &server{store: s}
	views := srv.dashboardSignals(s.loadConfig(), st, signals, nil, date, now)
	if views[0].NextRetry != "2차 예정 10:03:00" || views[0].RetryDelay != "완성 분봉 미수신" {
		t.Fatal(views[0])
	}
	log := strings.Join(readLines(s.path("engine.log")), " ")
	if !strings.Contains(log, views[0].NextRetry) || !strings.Contains(log, views[0].RetryDelay) {
		t.Fatal(log)
	}
	later := now.Add(10 * time.Second)
	_, jobs := e.planRetries(func() time.Time { return later })
	if len(jobs) != 3 || jobs[0].signal.ID != "035720" {
		t.Fatal("fair rotation", jobs)
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	var calls atomic.Int32
	gptHTTP = &http.Client{Transport: mockGPT(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"verdict\":\"approve\",\"reason\":\"ok\"}"}]}]}`))}, nil
	})}
	d := retryData{price: 100.5, stamp: later.Format(time.RFC3339), index: &IndexQuote{OK: true, FetchedAt: at}, metrics: &Indicators{At: at, Bar: at - 60}}
	s.mu.Lock()
	for _, j := range jobs {
		e.completeRetry(j, d, later)
		e.completeRetry(j, d, later)
	}
	s.mu.Unlock()
	for end := time.Now().Add(4 * time.Second); ; {
		s.mu.Lock()
		got := s.comparisons()
		ready := true
		for _, j := range jobs {
			r := got.find(j.signal.ID)
			if len(r.Rounds) != 2 || r.Verdict != "approve" || r.Observers[0].Verdict != "approve" {
				ready = false
			}
		}
		s.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(end) {
			t.Fatal("missing GPT rounds", calls.Load(), got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 6 || s.loadState().PendingDecision != nil {
		t.Fatal("duplicate calls or entry outside tick")
	}
}
