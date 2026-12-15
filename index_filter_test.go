package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func decodeJSON(t *testing.T, s string) interface{} {
	t.Helper()
	var v interface{}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// 극단적인 급락 구간(-2% 이하, 저점 대비 회복 0.3%포인트 미만)에서만 신호를 억제합니다.
func TestIndexFilterSuppressesCrash(t *testing.T) {
	// 전일 종가 5000, 장중 저점 4750(-5.0%), 현재 4760(-4.8%) → 회복 0.2%포인트
	q := computeIndexQuote("KOSPI", 4760, 5000, 4750, 1)
	if !q.OK {
		t.Fatal("quote not OK")
	}
	if allow, _ := evaluateIndexFilter(q); allow {
		t.Fatalf("crash zone should suppress: %+v", q)
	}
	// 경계: 정확히 -2.0%, 회복 0.2%포인트 → 억제
	q = computeIndexQuote("KOSPI", 4900, 5000, 4890, 1)
	if allow, _ := evaluateIndexFilter(q); allow {
		t.Fatalf("boundary -2%% should suppress: %+v", q)
	}
	// 회복 0.29%포인트(기준 미만) → 억제
	q = computeIndexQuote("KOSPI", 4764.5, 5000, 4750, 1)
	if allow, _ := evaluateIndexFilter(q); allow {
		t.Fatalf("recovery below 0.3pp should suppress: %+v", q)
	}
}

// 저점 대비 0.3%포인트 이상 회복하면 급락 구간이어도 신호를 통과시키고
// 방향성 판단은 Muse에 넘깁니다. 낙폭이 -2% 안쪽이어도 허용합니다.
func TestIndexFilterAllowsRecovery(t *testing.T) {
	// 경계: 회복 정확히 0.3%포인트 → 허용
	q := computeIndexQuote("KOSPI", 4765, 5000, 4750, 1)
	if q.RecoveryPP < 0.3-1e-9 {
		t.Fatalf("recovery = %v", q.RecoveryPP)
	}
	if allow, _ := evaluateIndexFilter(q); !allow {
		t.Fatalf("recovery at 0.3pp should allow: %+v", q)
	}
	// 저점 -4.51%에서 -4.09%로 회복(0.42%포인트) → 허용 (2026-12-15 실제 구간)
	q = computeIndexQuote("KOSPI", 4795.5, 5000, 4774.5, 1)
	if allow, _ := evaluateIndexFilter(q); !allow {
		t.Fatalf("recovery 0.42pp should allow: %+v", q)
	}
	// 낙폭 -1.5% → 허용
	q = computeIndexQuote("KOSPI", 4925, 5000, 4900, 1)
	if allow, _ := evaluateIndexFilter(q); !allow {
		t.Fatalf("mild decline should allow: %+v", q)
	}
}

// 코스닥 종목은 코스닥 지수를 씁니다: 후보 market 필드 > 알려진 종목 표 > 코스피 기본값.
func TestMarketForSymbol(t *testing.T) {
	markets := map[string]string{"005930": "KOSPI", "123456": "KOSDAQ"}
	if m, def := marketForSymbol("123456", markets); m != "KOSDAQ" || def {
		t.Fatalf("candidate market: %s %v", m, def)
	}
	if m, def := marketForSymbol("086520", nil); m != "KOSDAQ" || def {
		t.Fatalf("known kosdaq: %s %v", m, def)
	}
	if m, def := marketForSymbol("005930", nil); m != "KOSPI" || !def {
		t.Fatalf("default kospi: %s %v", m, def)
	}
	if normalizeMarket("코스닥") != "KOSDAQ" || normalizeMarket("kospi") != "KOSPI" || normalizeMarket("") != "" {
		t.Fatal("normalizeMarket")
	}
}

func TestIndexQuoteInputs(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-12-15T14:00:00+09:00")
	now = now.In(kst)
	prices := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":"2026-12-15T14:00:00+09:00","lastPrice":"4830"}]}`)
	daily := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-14T09:00:00+09:00","closePrice":"5000"},{"timestamp":"2026-12-15T09:00:00+09:00","lowPrice":"4775"}]}}`)
	candles := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-15T13:45:00+09:00","closePrice":"4800"},{"timestamp":"2026-12-15T05:00:00Z","closePrice":"4830"}]}}`)
	q := parseIndexQuote("KOSPI", prices, daily, candles, now)
	if !q.OK || math.Abs(q.ChangeRate+3.4) > 1e-9 || math.Abs(q.RecoveryPP-1.1) > 1e-9 || q.Trend15mRate == nil || *q.Trend15mRate != 0.625 {
		t.Fatalf("%+v", q)
	}
	for _, bad := range []*IndexQuote{nil, parseIndexQuote("KOSDAQ", prices, daily, nil, now), parseIndexQuote("KOSPI", prices, daily, nil, now.Add(121*time.Second)), parseIndexQuote("KOSPI", prices, nil, nil, now), computeIndexQuote("KOSPI", 4830, 5000, 0, 1)} {
		if ok, _ := evaluateIndexFilter(bad); ok {
			t.Fatal("bad input allowed", bad)
		}
	}
	if rate := indexTrend(decodeJSON(t, `[{"timestamp":"2026-12-15T13:59:00+09:00","closePrice":"4800"},{"timestamp":"2026-12-15T14:00:00+09:00","closePrice":"4830"}]`), now); rate != nil {
		t.Fatal("short interval mislabeled")
	}
}

func TestIndexSignalInterfaces(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(&Config{ProxyToken: "mock"}); err != nil {
		t.Fatal(err)
	}
	srv := server{store: s}
	post := httptest.NewRequest("POST", "/candidates", strings.NewReader(`{"date":"2026-12-15","candidates":[{"symbol":"123456","market":"코스닥"}]}`))
	post.Header.Set("X-Proxy-Token", "mock")
	w := httptest.NewRecorder()
	srv.handleCandidates(w, post)
	if w.Code != 200 || s.candidateMarkets()["123456"] != "KOSDAQ" {
		t.Fatal(w.Body.String())
	}
	st := newState()
	trend := 0.32567
	p := PendingDecision{Symbol: "123456", Price: 101, Avg30: 100, Market: "KOSDAQ", IndexChangeRate: -3.4, IndexRecoveryPP: 1.1, IndexTrend15m: &trend, IndexFetchedAt: 1}
	st.PendingDecision = &p
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	get := httptest.NewRequest("GET", "/state", nil)
	get.Header.Set("X-Proxy-Token", "mock")
	w = httptest.NewRecorder()
	srv.handleState(w, get)
	pd := asMap(asMap(decodeJSON(t, w.Body.String()))["pendingDecision"])
	if pd["market"] != "KOSDAQ" || toString(pd["indexTrend15m"]) != "0.32567" || toString(pd["indexRecoveryPP"]) != "1.1" {
		t.Fatal(pd)
	}
	client := &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		var body struct{ Input string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		m := asMap(decodeJSON(t, body.Input))
		if toString(m["index_15m_pct"]) != "0.326" || toString(m["index_pct"]) != "-3.4" || toString(m["index_recovery_pp"]) != "1.1" || len(m) != 5 {
			t.Fatal(m)
		}
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	askGPT(client, gptSettings{}, p)
}

func TestIndexCrashBlocksWithoutCooldownOnOutage(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s, toss: &tossClient{store: s}}
	now := time.Now().In(kst)
	s.saveToken(&tokenCache{AccessToken: "mock", ExpiresAt: now.Unix() + 3600})
	old := httpClient
	defer func() { httpClient = old }()
	outage := false
	calls := 0
	httpClient = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || !strings.HasPrefix(req.URL.Path, "/api/v1/market-indicators/") {
			t.Fatal(req.URL)
		}
		stamp := now.Format(time.RFC3339)
		body := "{}"
		if !outage {
			switch req.URL.Query().Get("interval") {
			case "":
				if req.URL.Query().Get("symbols") != "KOSDAQ" {
					t.Fatal(req.URL)
				}
				body = fmt.Sprintf(`{"result":[{"symbol":"KOSDAQ","timestamp":%q,"lastPrice":"970"}]}`, stamp)
			case "1d":
				body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"lowPrice":"969"},{"timestamp":%q,"closePrice":"1000"}]}}`, stamp, now.AddDate(0, 0, -1).Format(time.RFC3339))
			case "1m":
				t.Fatal("unnecessary minute fetch on recheck")
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	st := newState()
	if _, ok := e.checkIndex(&Config{}, st, "123456", "KOSDAQ", now.Unix()+300); ok || st.Cooldown["123456"] == 0 || calls != 2 {
		t.Fatal("crash recheck", calls)
	}
	outage = true
	st.IndexFailStreak = 30
	if _, ok := e.checkIndex(&Config{}, st, "654321", "KOSDAQ", now.Unix()+300); ok || st.Cooldown["654321"] != 0 || st.IndexFailStreak != 31 {
		t.Fatal("outage bypass")
	}
}
