package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 30, 2, 0, kst)
	p := PendingDecision{CreatedAt: now.Unix(), ExpiresAt: now.Unix() + decisionWaitSeconds}
	if !entryWindow(now, 0) || entryWindow(now.Add(time.Minute), 0) || !validSignal(&p, now.Add(19*time.Minute)) || validSignal(&p, now.Add(20*time.Minute)) {
		t.Fatal("cutoff")
	}
	p.CreatedAt += 60
	if validSignal(&p, now.Add(2*time.Minute)) {
		t.Fatal("late signal")
	}
	if entryWindow(time.Date(2026, 12, 15, 15, 15, 0, 0, kst), p.ExpiresAt+4000) {
		t.Fatal("force close")
	}
}

func TestReviewCompletion(t *testing.T) {
	for _, muse := range []string{"approve", "reject"} {
		t.Run(muse, func(t *testing.T) {
			s, err := newStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			c := gptSettings{Mode: "staged", Key: "sk-test", Revision: "r", Model: "gpt-6-luna", FinalModel: "gpt-6.1-terra"}
			if err := writeJSONAtomic(s.path("gpt.json"), c); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Unix()
			p := PendingDecision{ID: "review", Name: "현대모비스", Symbol: "012330", Price: 300000, Avg30: 299000, QtyEst: 2, Mode: "paper", CreatedAt: now, ExpiresAt: now + 1200, TwoStage: true, ReviewRevision: "r"}
			var initial, final atomic.Int32
			release := make(chan struct{})
			old := gptHTTP
			defer func() { gptHTTP = old }()
			gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
				var body struct{ Model, Input string }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model == c.Model {
					initial.Add(1)
					<-release
				} else {
					final.Add(1)
					if body.Model != c.FinalModel || !strings.Contains(body.Input, "first") || !strings.Contains(body.Input, "검토 근거") || !strings.Contains(body.Input, "1차 근거") {
						t.Error(body)
					}
				}
				answer, _ := json.Marshal(opinion{"approve", "1차 근거"})
				data, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(answer)}}}}})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
			})}
			d := DecisionData{DecisionID: p.ID, Action: muse, Reason: "검토 근거", ReceivedAt: now}
			s.mu.Lock()
			s.startReview(p, now)
			if !s.receiveReview(p, d) || !s.receiveReview(p, d) || s.reviewAction(&p, now) != "" {
				t.Error("delivery before first result")
			}
			s.mu.Unlock()
			close(release)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				s.mu.Lock()
				r := s.comparisons().find(p.ID)
				s.mu.Unlock()
				if r != nil && r.Final != nil && r.Final.Verdict == "approve" {
					break
				}
				time.Sleep(time.Millisecond * 10)
			}
			if !s.receiveReview(p, d) || initial.Load() != 1 || final.Load() != 1 || s.reviewAction(&p, now) != muse || s.reviewAction(&p, now) == "approve" {
				t.Fatal("review replay or veto")
			}
			panel := s.gptPanel("", nil)
			for _, part := range []string{"현대모비스 (012330)", "600,000원", "검토 근거", "review-grid", "gpt-6.1-terra"} {
				if !strings.Contains(panel, part) {
					t.Error(part)
				}
			}
		})
	}
}

func TestLiveReviewGate(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := gptSettings{Mode: "both", Key: "sk-test", Revision: "r", Model: "primary"}
	if err := writeJSONAtomic(s.path("gpt.json"), c); err != nil {
		t.Fatal(err)
	}
	p := PendingDecision{ID: "a", Mode: "live", TwoStage: true, ReviewRevision: "r", ExpiresAt: 2000}
	r := comparison{ID: "a", Mode: "live", Revision: "r", FinalModel: "primary", Muse: "approve", Final: &modelReview{opinion: opinion{"approve", "yes"}}}
	s.saveComparisons(comparisons{r})
	if s.reviewAction(&p, 1000) != "" {
		t.Fatal("missing human")
	}
	r.Human = "approve"
	s.saveComparisons(comparisons{r})
	if s.reviewAction(&p, 2000) == "approve" || s.reviewAction(&p, 1000) != "approve" || s.reviewAction(&p, 1001) == "approve" {
		t.Fatal("expiry or replay")
	}
	r.Final.Verdict = "error"
	s.saveComparisons(comparisons{r})
	if s.reviewAction(&p, 1000) != "reject" {
		t.Fatal("failed final")
	}
}
