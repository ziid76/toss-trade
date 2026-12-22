package main

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestMorningSummaryViews(t *testing.T) {
	_, s := testEngine(t)
	srv := &server{store: s}
	now := time.Now().In(kst)
	day := now.Format("2006-01-02")
	save := func(path string, v any) {
		t.Helper()
		if err := writeJSONAtomic(s.path(path), v); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{TradingSet: true, Trading: defaultTrading(), AdminPasswordHash: "test"}
	cfg.Trading.Mode = "live"
	save("config.json", cfg)
	c := gptSettings{MorningInclude: true, MorningLive: true, MorningModel: "model", Key: "secret-value"}
	save("gpt.json", c)
	raw := "PICK|005930|삼성전자|KOSPI\nPICK|000660|SK하이닉스|KOSPI\nPICK|005380|현대차|KOSPI\n<script>bad</script>"
	r := morningReport{Date: day, Status: morningDone, Model: "model", Attempts: 1, StartedAt: now.Unix() - 40, FinishedAt: now.Unix(), Text: raw, Picks: parsePicks(raw), Links: []string{"https://example.org", "javascript:bad()"}}
	save("morning.json", r)
	good := stockInfo{Name: "삼성전자", Market: "KOSPI", Type: "STOCK", Common: true, Active: true, Turnover: 5e9, TurnoverSet: true}
	bad := good
	bad.Name = "SK하이닉스"
	bad.Turnover = 100
	save("stock-info.json", stockInfoFile{Day: day, Rows: map[string]stockInfo{"005930": good, "000660": bad}})
	summary := srv.buildTodayDataForDate(day).MorningHTML
	for _, key := range []string{"검토 완료", "추천 3종목", "감시 목록 포함 1종목", "제외 1종목", "검증 대기 1종목", "삼성전자", "거래대금 부족", "현대차", "종료", "&lt;script&gt;", "https://example.org"} {
		if !strings.Contains(summary, key) {
			t.Errorf("missing %s: %s", key, summary)
		}
	}
	for _, bad := range []string{"<script>", "javascript:", "secret-value"} {
		if strings.Contains(summary, bad) {
			t.Fatal(bad)
		}
	}
	c.MorningLive = false
	save("gpt.json", c)
	if panel := s.morningSummary(now, day); !strings.Contains(panel, "감시 목록 포함 0종목") || !strings.Contains(panel, "실거래 후보 편입이 꺼져") {
		t.Fatal(panel)
	}
	prev := now.AddDate(0, 0, -1).Format("2006-01-02")
	if text := srv.buildTodayDataForDate(prev).MorningHTML; strings.Contains(text, "삼성전자") {
		t.Fatal(text)
	}
	r.Date = prev
	save("morning-"+prev+".json", r)
	if text := srv.buildTodayDataForDate(prev).MorningHTML; !strings.Contains(text, "삼성전자") || strings.Contains(text, "전체 감시") {
		t.Fatal(text)
	}
	w := httptest.NewRecorder()
	srv.handleAdmin(w, httptest.NewRequest("GET", "/admin?format=morning", nil))
	if w.Code != 401 || strings.Contains(w.Body.String(), "삼성전자") {
		t.Fatal("private data exposed")
	}
}

func TestMorningSummaryBeforeRun(t *testing.T) {
	_, s := testEngine(t)
	now := time.Date(2026, 12, 22, 7, 59, 0, 0, kst)
	if err := writeJSONAtomic(s.path("gpt.json"), gptSettings{Key: "key", MorningModel: "model"}); err != nil {
		t.Fatal(err)
	}
	for i, label := range []string{"08:00 실행 예정", "실행 대기 중", "오늘 실행 기록 없음"} {
		if got := s.morningSummary(now.Add(time.Duration(i)*time.Hour), ""); !strings.Contains(got, label) {
			t.Fatal(got)
		}
	}
}

func TestMorningPageIntegration(t *testing.T) {
	_, s := testEngine(t)
	srv := &server{store: s}
	cfg := Config{AdminPasswordHash: "test", Trading: defaultTrading(), TradingSet: true}
	if err := s.saveConfig(&cfg); err != nil {
		t.Fatal(err)
	}
	token := adminSessions.create()
	defer adminSessions.destroy(token)
	req := httptest.NewRequest("GET", "/admin?format=morning", nil)
	req.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
	w := httptest.NewRecorder()
	srv.handleAdmin(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "오전 8시 GPT 종목 추천") {
		t.Fatal(w.Code)
	}
	oldIP, oldAt := publicIPValue, publicIPAt
	publicIPValue, publicIPAt = "127.0.0.1", time.Now()
	defer func() { publicIPValue, publicIPAt = oldIP, oldAt }()
	admin := srv.renderAdmin(&cfg, true, token, "", "", "")
	dashboard := renderTodayHTML("{}")
	if !strings.Contains(admin, `id="morningAdmin"`) || !strings.Contains(admin, "오전 8시 GPT 종목 추천") || !strings.Contains(dashboard, `id="morningDashboard"`) || !strings.Contains(dashboard, "d.morningHTML") {
		t.Fatal("missing morning section")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return
	}
	scripts := regexp.MustCompile("(?s)<script>(.*?)</script>")
	for _, page := range []string{admin, dashboard} {
		for _, m := range scripts.FindAllStringSubmatch(page, -1) {
			if !strings.Contains(m[1], "lastMorningHTML") {
				continue
			}
			cmd := exec.Command(node, "--check", "-")
			cmd.Stdin = strings.NewReader(m[1])
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	}
}
