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

type mockGPT func(*http.Request) (*http.Response, error)

func TestGPTAdminAccess(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.saveConfig(&Config{AdminPasswordHash: "configured"}) != nil {
		t.Fatal("config")
	}
	srv := server{store: s}
	token := adminSessions.create()
	defer adminSessions.destroy(token)
	ip, at := publicIPValue, publicIPAt
	publicIPValue, publicIPAt = "localhost", time.Now()
	defer func() { publicIPValue, publicIPAt = ip, at }()
	for i := 0; i < 3; i++ {
		f := url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-private"}, "gpt_model": {"test"}, "gpt_mode": {"compare"}, "gpt_wait": {"180"}}
		if i == 2 {
			f.Set("csrf", csrfToken(token))
		}
		req := httptest.NewRequest("POST", "/toss-proxy/admin", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if i > 0 {
			req.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
		}
		w := httptest.NewRecorder()
		srv.handleAdmin(w, req)
		if (s.gptSettings().Key != "") == (i != 2) || strings.Contains(w.Body.String(), "sk-private") {
			t.Fatal(i)
		}
	}
}

func TestAsyncComparison(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := gptHTTP
	defer func() { gptHTTP = old }()
	release := make(chan struct{})
	gptHTTP = &http.Client{Transport: mockGPT(func(*http.Request) (*http.Response, error) {
		<-release
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	s.gptAdmin(url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-private"}, "gpt_model": {"test"}, "gpt_mode": {"both"}, "gpt_wait": {"180"}})
	p := PendingDecision{ID: "a", Symbol: "x", Price: 100, CreatedAt: 1, ExpiresAt: 1201, Mode: "paper"}
	s.mu.Lock()
	s.startReview(p, 1)
	s.startReview(p, 2)
	s.recordMuse(p.ID, "reject")
	s.markReviews(map[string]float64{"x": 110}, 901)
	s.mu.Unlock()
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		rows := s.comparisons()
		s.mu.Unlock()
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		if rows[0].Verdict == "error" {
			if rows[0].Muse != "reject" || rows[0].LaterPrice != 110 {
				t.Fatal(rows)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("async response timed out")
}

func (m mockGPT) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestGPTResponses(t *testing.T) {
	c := gptSettings{Key: "sk-secret", Model: "test"}
	for _, tc := range []struct {
		code                  int
		status, verdict, want string
	}{
		{200, "completed", "approve", "approve"}, {200, "completed", "reject", "reject"}, {200, "completed", "abstain", "abstain"}, {200, "completed", "sell", "error"}, {200, "incomplete", "approve", "error"}, {429, "completed", "approve", "error"},
	} {
		client := &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
			data, _ := io.ReadAll(req.Body)
			if req.Header.Get("Authorization") != "Bearer "+c.Key || strings.Contains(string(data), c.Key) || strings.Contains(string(data), "private") || !json.Valid(data) {
				t.Fatal("request")
			}
			value, _ := json.Marshal(opinion{tc.verdict, "근거"})
			out, _ := json.Marshal(map[string]any{"status": tc.status, "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(value)}}}}})
			return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(string(out)))}, nil
		})}
		if got := askGPT(client, c, PendingDecision{Name: "private"}); got.Verdict != tc.want {
			t.Fatal(tc, got)
		}
	}
}
func TestGPTBackup(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.gptSettings().Mode != "off" {
		t.Fatal("default")
	}
	now := time.Now().Unix()
	p := &PendingDecision{ID: "test", Symbol: "000000", CreatedAt: now - 120, ExpiresAt: now + 600, Mode: "paper"}
	f := url.Values{"gpt_action": {"save"}, "gpt_mode": {"backup"}, "gpt_model": {"test"}, "gpt_key": {"sk-private"}, "gpt_wait": {"120"}}
	s.gptAdmin(f)
	c := s.gptSettings()
	if c.due(p, now-1) || !c.due(p, now) || strings.Contains(s.gptPanel("", nil), c.Key) {
		t.Fatal("key or timing")
	}
	r := comparison{ID: p.ID, Symbol: p.Symbol, Mode: p.Mode, Revision: c.Revision, opinion: opinion{"approve", "<script>"}}
	s.saveComparisons(comparisons{r})
	if s.backupAction(p, now-1) != "" || s.backupAction(p, p.ExpiresAt) != "" || s.backupAction(p, now) != "approve" || s.backupAction(p, now) != "" {
		t.Fatal("paper")
	}
	for _, v := range []string{"abstain", "pending", "error"} {
		r.Verdict = v
		if c.ready(p, &r, now) {
			t.Fatal(v)
		}
	}
	r.Verdict = "approve"
	s.saveComparisons(comparisons{r})
	s.recordMuse(p.ID, "reject")
	if s.backupAction(p, now) != "" {
		t.Fatal("Muse should win")
	}
	c.Mode = "compare"
	if !c.due(p, p.CreatedAt) || c.ready(p, &r, now) {
		t.Fatal("compare")
	}
	p.Mode = "live"
	r.Mode = "live"
	s.saveComparisons(comparisons{r})
	st := newState()
	st.PendingDecision = p
	if s.saveState(st) != nil || s.saveConfig(&Config{TradingSet: true, Trading: TradingSettings{Mode: "live", RequireMuse: true}}) != nil {
		t.Fatal("setup")
	}
	if s.backupAction(p, now) != "" || strings.Contains(s.gptPanel("", p), "<script>") {
		t.Fatal("live")
	}
	action := url.Values{"gpt_action": {"approve"}, "signal": {"wrong"}}
	s.gptAdmin(action)
	if s.backupAction(p, now) != "" {
		t.Fatal("wrong ID")
	}
	action.Set("signal", p.ID)
	msg := s.gptAdmin(action)
	if s.backupAction(p, now) != "approve" || s.backupAction(p, now) != "" {
		t.Fatal(msg)
	}
	f.Set("gpt_key", "")
	s.gptAdmin(f)
	if s.gptSettings().Key != c.Key || s.gptSettings().Revision == c.Revision {
		t.Fatal("keep")
	}
	f.Set("gpt_key", "sk-new")
	s.gptAdmin(f)
	if s.gptSettings().Key != "sk-new" {
		t.Fatal("replace")
	}
	f.Set("gpt_action", "delete")
	s.gptAdmin(f)
	if s.gptSettings().Key != "" || s.gptSettings().Mode != "off" {
		t.Fatal("delete")
	}
}
