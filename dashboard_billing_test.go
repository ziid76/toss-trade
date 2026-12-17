package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDashboardLogsOnDemand(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	if err := st.saveConfig(&Config{ProxyToken: "test"}); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for i := 0; i < 203; i++ {
		fmt.Fprintf(&lines, "[2026-12-17 09:01:01] message-%d\n", i)
	}
	lines.WriteString("[2026-12-18 09:01:01] not-selected\n")
	if err := os.WriteFile(st.path("engine.log"), []byte(lines.String()), 0600); err != nil {
		t.Fatal(err)
	}
	get := func(format string, auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/toss-proxy/today?date=2026-12-17&format="+format, nil)
		if auth {
			r.Header.Set("X-Proxy-Token", "test")
		}
		w := httptest.NewRecorder()
		srv.handleToday(w, r)
		return w
	}
	if get("logs", false).Code != 401 {
		t.Fatal("logs should require authentication")
	}
	w := get("json", true)
	if w.Code != 200 || strings.Contains(w.Body.String(), "logRows") || strings.Contains(w.Body.String(), "recentLog") || strings.Contains(w.Body.String(), "message-") {
		t.Fatal("dashboard must exclude logs")
	}
	w = get("logs", true)
	var result struct {
		LogTotal int
		LogRows  []logRowView
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.LogTotal != 203 || len(result.LogRows) != 200 || result.LogRows[0].Message != "message-202" || result.LogRows[199].Message != "message-3" {
		t.Fatal(w.Code, result.LogTotal, len(result.LogRows))
	}
}

func TestCostsReferenceAndPagination(t *testing.T) {
	_, st := testEngine(t)
	today := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	yesterday := today.Add(-24 * time.Hour)
	day := yesterday.Truncate(24 * time.Hour).Unix()
	later := false
	client := &http.Client{Transport: mockGPT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.openai.com" || r.URL.Path != "/v1/organization/costs" || r.Header.Get("Authorization") != "Bearer test-admin" {
			t.Error("credentials or endpoint")
		}
		bucket, amount, more := day, 2.0, false
		if later {
			amount = 2.5
			more = true
		}
		if r.URL.Query().Get("page") == "two" {
			bucket += 86400
			amount = 3
			more = false
		}
		raw := fmt.Sprintf(`{"data":[{"start_time":%d,"results":[{"amount":{"value":%f,"currency":"usd"}}]}],"has_more":%t,"next_page":"two"}`, bucket, amount, more)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}
	balance := 20.0
	result, err := st.billing(context.Background(), client, "test-admin", yesterday, &balance)
	if err != nil || result.Estimate == nil || *result.Estimate != 20 || *result.Used != 0 {
		t.Fatal(err, result)
	}
	later = true
	result, err = st.billing(context.Background(), client, "test-admin", today, nil)
	if err != nil || result.Month != 3 || result.Used == nil || *result.Used != 3.5 || *result.Estimate != 16.5 {
		t.Fatal(err, result)
	}
	data, err := os.ReadFile(st.path("credit-reference.json"))
	if err != nil || strings.Contains(string(data), "test-admin") {
		t.Fatal("unexpected credentials in reference")
	}
}

func TestBillingProtection(t *testing.T) {
	_, st := testEngine(t)
	srv := server{store: st}
	t.Setenv("OPENAI_ADMIN_KEY", "")
	token := adminSessions.create()
	defer adminSessions.destroy(token)
	for i, status := range []int{401, 403, 503} {
		form := url.Values{}
		if i == 2 {
			form.Set("csrf", csrfToken(token))
		}
		r := httptest.NewRequest("POST", "/toss-proxy/admin?format=billing", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if i > 0 {
			r.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
		}
		w := httptest.NewRecorder()
		srv.handleAdmin(w, r)
		if w.Code != status {
			t.Fatalf("got %d want %d", w.Code, status)
		}
	}
}
