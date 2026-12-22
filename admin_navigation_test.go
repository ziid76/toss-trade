package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminNavigation(t *testing.T) {
	srv, _ := apiServer(t)
	oldIP, oldAt := publicIPValue, publicIPAt
	publicIPValue, publicIPAt = "127.0.0.1", time.Now()
	defer func() { publicIPValue, publicIPAt = oldIP, oldAt }()
	cfg := &Config{AdminPasswordHash: "test", Trading: defaultTrading(), TradingSet: true}
	cfg.Trading.Mode = "paper"
	page := srv.renderAdmin(cfg, true, "test-session", "", "", "")
	for _, key := range []string{"overview", "reports", "limits", "entry", "exit", "models", "access"} {
		if !strings.Contains(page, `href="#`+key+`"`) || !strings.Contains(page, `data-view="`+key+`"`) {
			t.Error(key)
		}
	}
	for _, key := range []string{"simulation", "cost", "morning", "logs", "performance", "shadow", "quant", "retry", "candidates"} {
		if strings.Count(page, `data-report="`+key+`"`) != 1 || !strings.Contains(page, `data-open="`+key+`"`) {
			t.Error(key)
		}
	}
	_, tail, ok := strings.Cut(page, `id="trade-form"`)
	form, _, end := strings.Cut(tail, "</form>")
	if !ok || !end || strings.Contains(form, "<form") {
		t.Fatal("trade form boundaries")
	}
	for _, key := range []string{"csrf", "save_trading", "confirm_live", "min_rel_volume", "universe", "mechanical_entry", "periodic_minutes"} {
		if strings.Count(form, `name="`+key+`"`) != 1 {
			t.Error(key)
		}
	}
}

func TestAdminSimulationAccess(t *testing.T) {
	srv, _ := apiServer(t)
	token := adminSessions.create()
	defer adminSessions.destroy(token)
	for _, tc := range []struct {
		auth   bool
		filter string
		code   int
	}{{false, "adaptive", 401}, {true, "adaptive", 200}, {true, "unknown", 400}} {
		r := httptest.NewRequest(http.MethodGet, "/toss-proxy/admin.php?format=entry_shadow&filter="+tc.filter, nil)
		if tc.auth {
			r.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
		}
		w := httptest.NewRecorder()
		srv.handleAdmin(w, r)
		if w.Code != tc.code || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("simulation %d %s", w.Code, w.Body.String())
		}
		if tc.code == 200 && !strings.Contains(w.Body.String(), `"summary"`) {
			t.Fatal("missing summary")
		}
	}
}
