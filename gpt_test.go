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
		f := url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-private"}, "gpt_model": {"gpt-6-luna"}, "gpt_mode": {"compare"}, "gpt_wait": {"180"}}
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
	s.gptAdmin(url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-private"}, "gpt_model": {"gpt-6-luna"}, "gpt_mode": {"both"}, "gpt_wait": {"180"}})
	p := PendingDecision{ID: "a", Symbol: "x", Price: 100, Avg30: 99, CreatedAt: 1, ExpiresAt: 1201, Mode: "paper"}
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

func TestMultiModelReview(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := modelPresets[0], modelPresets[1], modelPresets[2]
	form := url.Values{"gpt_action": {"save"}, "gpt_key": {"sk-example"}, "gpt_mode": {"both"}, "gpt_wait": {"60"}, "gpt_model": {a}, "backup_model": {b}, "compare_model": {a, b, c, c}}
	s.gptAdmin(form)
	cfg := s.gptSettings()
	if strings.Join(cfg.reviewModels(), ",") != b+","+a+","+c {
		t.Fatal(cfg.reviewModels())
	}
	cfg.Mode = "backup"
	// 백업 모드에서도 설정된 GPT 모델들을 1차 판단에 모두 호출합니다.
	if strings.Join(cfg.reviewModels(), ",") != b+","+a+","+c {
		t.Fatal("backup selection")
	}
	form.Set("backup_model", "invalid")
	s.gptAdmin(form)
	if s.gptSettings().Revision != cfg.Revision {
		t.Fatal("invalid model accepted")
	}
	release := make(chan struct{})
	old := gptHTTP
	defer func() { gptHTTP = old }()
	gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		var data struct{ Model, Input string }
		if json.NewDecoder(req.Body).Decode(&data) != nil || data.Input != `{"momentum_pct":"+1.00%","vs_avg30_pct":"+1.00%"}` {
			t.Error("unexpected input")
		}
		verdict := "approve"
		if data.Model == b {
			<-release
			verdict = "reject"
		}
		if data.Model == c {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		val, _ := json.Marshal(opinion{verdict, data.Model})
		response, _ := json.Marshal(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(val)}}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(response)))}, nil
	})}
	p := PendingDecision{ID: "multi", Symbol: "000000", Mode: "paper", Price: 101, Avg30: 100, Momentum: 0.01, CreatedAt: 1, ExpiresAt: 1201}
	s.mu.Lock()
	s.startReview(p, 1)
	s.startReview(p, 2)
	s.mu.Unlock()
	wait := func(verdict string) bool {
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			s.mu.Lock()
			rows := s.comparisons()
			s.mu.Unlock()
			if len(rows) == 1 && rows[0].Verdict == verdict && len(rows[0].Observers) == 2 && rows[0].Observers[0].Verdict == "approve" && rows[0].Observers[1].Verdict == "error" {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	early := wait("pending") && s.backupAction(&p, 100) == ""
	close(release)
	if !wait("reject") || !early || s.backupAction(&p, 360) != "" || s.backupAction(&p, 361) != "reject" {
		t.Fatal("observer overrode backup or results lost")
	}
}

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
			var body struct{ Input string }
			if json.Unmarshal(data, &body) != nil || body.Input != `{"momentum_pct":"+1.43%","vs_avg30_pct":"+1.42%"}` {
				t.Fatal(body.Input)
			}
			value, _ := json.Marshal(opinion{tc.verdict, "근거"})
			out, _ := json.Marshal(map[string]any{"usage": json.RawMessage(`{"input_tokens":135,"output_tokens":47,"output_tokens_details":{"reasoning_tokens":12}}`), "status": tc.status, "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": string(value)}}}}})
			return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(string(out)))}, nil
		})}
		got, u := askGPT(client, c, PendingDecision{Name: "private", Symbol: "private", Price: 71000, Avg30: 2100100.0 / 30, Momentum: 1.0 / 70})
		if tc.code == 200 && (u == nil || u.Input != 135 || u.Output != 47 || u.Details.Reasoning != 12) {
			t.Fatal(u)
		}
		if got.Verdict != tc.want {
			t.Fatal(tc, got)
		}
	}
}
func TestGPTUsagePanel(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := &tokenUsage{Input: 135, Output: 47}
	u.Details.Reasoning = 12
	if !s.saveComparisons(comparisons{{ID: "old"}, {ID: "a", Usage: u}, {ID: "b", Usage: u}}) {
		t.Fatal("save")
	}
	// 사용량 상세는 관리 화면에서 모델 백테스트로 이동했습니다.
	srv := &server{store: s}
	report := srv.runBacktestSimulation(2, -1.2)
	for _, want := range []string{"사용량 확인 2건 합계", "입력 270 · 출력 94 토큰 (추론 24 포함)"} {
		if !strings.Contains(report.UsageSummary, want) {
			t.Fatal(want, report.UsageSummary)
		}
	}
	if strings.Contains(s.gptPanel("", nil), "sk-") {
		t.Fatal("key exposed")
	}
	if got, u := askGPT(nil, gptSettings{}, PendingDecision{Price: 100}); got.Verdict != "error" || u != nil {
		t.Fatal("invalid average")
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
	f := url.Values{"gpt_action": {"save"}, "gpt_mode": {"backup"}, "gpt_model": {"gpt-6-luna"}, "gpt_key": {"sk-private"}, "gpt_wait": {"120"}}
	s.gptAdmin(f)
	c := s.gptSettings()
	if !c.due(p, now-1) || !c.due(p, now) || strings.Contains(s.gptPanel("", nil), c.Key) {
		t.Fatal("key or timing")
	}
	r := comparison{ID: p.ID, Symbol: p.Symbol, Mode: p.Mode, Revision: c.Revision, opinion: opinion{"approve", "<script>untrusted()</script>"}}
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
	panel := s.gptPanel("", p)
	if s.backupAction(p, now) != "" || strings.Contains(panel, "<script>untrusted()") || !strings.Contains(panel, "&lt;script&gt;untrusted()") {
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
