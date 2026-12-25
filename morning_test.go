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

func TestMorningSelection(t *testing.T) {
	for _, when := range []string{"2026-12-17 08:00", "2027-01-04 09:00"} {
		t.Run(when, func(t *testing.T) { testMorningSelection(t, krxTime(t, when)) })
	}
}
func testMorningSelection(t *testing.T, tm time.Time) {
	_, s := testEngine(t)
	day := tm.Format(time.DateOnly)
	cfg := gptSettings{MorningModel: "gpt-6-luna", Key: "sk-example", Revision: "a"}
	if err := writeJSONAtomic(s.path("gpt.json"), cfg); err != nil {
		t.Fatal(err)
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	var calls atomic.Int32
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "005930") || strings.Contains(string(body), cfg.Key) || !strings.Contains(string(body), "web_search") {
			t.Error("input")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[{"type":"web_search_call","status":"completed"},{"type":"message","content":[{"type":"output_text","text":"PICK|005930|삼성전자|KOSPI\n005930 <script>bad()</script>","annotations":[{"type":"url_citation","url":"https://example.org/news"},{"type":"url_citation","url":"javascript:bad()"}]}]}]}`))}, nil
	})}
	set := defaultTrading()
	s.mu.Lock()
	s.scheduleMorning(set, tm.Add(-time.Minute))
	s.scheduleMorning(set, tm.Add(-time.Hour))
	s.scheduleMorning(set, tm.Add(61*time.Minute))
	var none morningReport
	if readJSON(s.path("morning.json"), &none) || calls.Load() != 0 {
		t.Fatal("outside window")
	}
	s.scheduleMorning(set, tm)
	s.scheduleMorning(set, tm.Add(time.Minute))
	s.mu.Unlock()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		s.mu.Lock()
		panel := s.morningPanel("")
		s.mu.Unlock()
		if strings.Contains(panel, "검토 완료") {
			if len(s.dailyPicks(day)) != 1 || calls.Load() != 1 || !strings.Contains(panel, "example.org") || strings.Contains(panel, "javascript:") || strings.Contains(panel, "<script>") || s.loadCandidates() != nil {
				t.Fatal(panel)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no report")
}
func TestMorningRejectUnsourced(t *testing.T) {
	client := &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		data, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": "no citation"}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}
	if morningSearch(client, "sk-test", morningReport{}, time.Time{}).Text != "" {
		t.Fatal("missing citation accepted")
	}
}
