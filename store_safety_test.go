package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// 읽지 못한 상태 파일을 빈 상태로 덮어쓰면 보유 포지션 기록이 사라집니다.
func TestUnreadableStateIsNotOverwritten(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// 파일이 없는 것은 최초 실행이라 저장할 수 있어야 합니다.
	st := s.loadState()
	if s.readFailure("state.json") != "" {
		t.Fatal("missing file treated as read failure")
	}
	st.Positions = []*Position{{Symbol: "005930", Qty: 3, EntryPrice: 100000, Mode: "live"}}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}

	good, err := os.ReadFile(s.path("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	truncated := good[:len(good)/2]
	if err := os.WriteFile(s.path("state.json"), truncated, 0o600); err != nil {
		t.Fatal(err)
	}
	s.loadState()
	if s.readFailure("state.json") == "" {
		t.Fatal("corrupt state not reported")
	}
	if err := s.saveState(newState()); err == nil {
		t.Fatal("empty state overwrote an unreadable state file")
	}
	if now, _ := os.ReadFile(s.path("state.json")); string(now) != string(truncated) {
		t.Fatal("unreadable state file was modified")
	}

	// 엔진 틱도 저장·주문 없이 중단해야 합니다.
	if err := s.saveConfig(&Config{ClientID: "mock", ClientSecret: "mock"}); err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s, toss: &tossClient{store: s}}
	if msg := e.tickLocked("test"); msg != "상태 파일 읽기 실패" {
		t.Fatal(msg)
	}

	// 파일이 복구되면 다시 정상 동작합니다.
	if err := os.WriteFile(s.path("state.json"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	st = s.loadState()
	if s.readFailure("state.json") != "" || st.findPosition("005930") == nil {
		t.Fatal("recovered state not loaded")
	}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
}

// 설정 파일 읽기 실패를 최초 실행으로 보면 누구나 관리자 비밀번호를 새로 정할 수 있습니다.
func TestAdminSetupClosedWhenConfigUnreadable(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(&Config{AdminPasswordHash: hashPassword("test-password-123"), ClientID: "id", ClientSecret: "secret"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path("config.json"), []byte(`{"admin_password_hash":`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: s}
	form := url.Values{"set_password": {"1"}, "password": {"attacker-password"}}
	req := httptest.NewRequest(http.MethodPost, "/toss-proxy/admin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.handleAdmin(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "admin_session" && c.Value != "" {
			t.Fatal("session issued while config was unreadable")
		}
	}
	if data, _ := os.ReadFile(s.path("config.json")); string(data) != `{"admin_password_hash":` {
		t.Fatal("unreadable config was overwritten")
	}
}
