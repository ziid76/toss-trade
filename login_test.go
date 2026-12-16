package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// 백테스트 화면의 로그인 폼은 그 화면 주소로 제출되므로,
// handleBacktest가 로그인 POST를 직접 처리해야 합니다.
func TestBacktestLoginFlow(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(&Config{AdminPasswordHash: hashPassword("test-password-123")}); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: s}

	post := func(path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		switch {
		case strings.Contains(path, "backtest"):
			srv.handleBacktest(rec, req)
		case strings.Contains(path, "today"):
			srv.handleToday(rec, req)
		default:
			srv.handleAdmin(rec, req)
		}
		return rec
	}
	get := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		switch {
		case strings.Contains(path, "backtest"):
			srv.handleBacktest(rec, req)
		case strings.Contains(path, "today"):
			srv.handleToday(rec, req)
		default:
			srv.handleAdmin(rec, req)
		}
		return rec
	}

	// 미인증 GET: 로그인 화면
	if rec := get("/toss-proxy/backtest", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "관리자 비밀번호") {
		t.Fatalf("expected login page, got %d", rec.Code)
	}

	// 틀린 비밀번호: JSON 에러가 아니라 로그인 화면에 사유 표시
	rec := post("/toss-proxy/backtest", url.Values{"login": {"1"}, "password": {"wrong-password"}}, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "비밀번호가 올바르지 않습니다") {
		t.Fatalf("expected login error page, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("login failure must not return JSON error: %s", rec.Body.String())
	}

	// 맞는 비밀번호: 리다이렉트 + 세션 쿠키
	rec = post("/toss-proxy/backtest", url.Values{"login": {"1"}, "password": {"test-password-123"}}, nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected redirect after login, got %d: %s", rec.Code, rec.Body.String())
	}
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "admin_session" && c.Value != "" {
			session = c
		}
	}
	if session == nil {
		t.Fatal("expected admin_session cookie")
	}
	defer adminSessions.destroy(session.Value)
	if session.Path != "/toss-proxy/" {
		t.Fatalf("unexpected cookie path %q", session.Path)
	}

	// 쿠키로 세 화면 모두 접근 가능
	for _, path := range []string{"/toss-proxy/backtest", "/toss-proxy/today", "/toss-proxy/admin"} {
		if rec := get(path, session); rec.Code != 200 {
			t.Fatalf("%s: expected 200 with session, got %d", path, rec.Code)
		}
	}

	// 미인증 POST(set_primary)는 설정을 바꾸지 못하고 로그인 화면으로
	before := s.loadConfig().settings().PrimaryModel
	rec = post("/toss-proxy/backtest", url.Values{"set_primary": {"1"}, "primary_model": {"gpt"}}, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "관리자 비밀번호") {
		t.Fatalf("expected login page for unauthenticated POST, got %d", rec.Code)
	}
	if after := s.loadConfig().settings().PrimaryModel; after != before {
		t.Fatalf("unauthenticated POST changed primary model: %q -> %q", before, after)
	}

	// format=json 미인증은 기존대로 JSON 401
	if rec := get("/toss-proxy/backtest?format=json", nil); rec.Code != 401 {
		t.Fatalf("expected 401 json, got %d", rec.Code)
	}
}
