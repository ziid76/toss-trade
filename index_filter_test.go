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
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); allow {
		t.Fatalf("crash zone should suppress: %+v", q)
	}
	// 경계: 정확히 -2.0%, 회복 0.2%포인트 → 억제
	q = computeIndexQuote("KOSPI", 4900, 5000, 4890, 1)
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); allow {
		t.Fatalf("boundary -2%% should suppress: %+v", q)
	}
	// 회복 0.29%포인트(기준 미만) → 억제
	q = computeIndexQuote("KOSPI", 4764.5, 5000, 4750, 1)
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); allow {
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
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); !allow {
		t.Fatalf("recovery at 0.3pp should allow: %+v", q)
	}
	// 저점 -4.51%에서 -4.09%로 회복(0.42%포인트) → 허용 (2026-12-15 실제 구간)
	q = computeIndexQuote("KOSPI", 4795.5, 5000, 4774.5, 1)
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); !allow {
		t.Fatalf("recovery 0.42pp should allow: %+v", q)
	}
	// 낙폭 -1.5% → 허용
	q = computeIndexQuote("KOSPI", 4925, 5000, 4900, 1)
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); !allow {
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
	q, note := parseIndexQuote("KOSPI", prices, daily, candles, now)
	if note != "" {
		t.Fatal("unexpected note", note)
	}
	if !q.OK || math.Abs(q.ChangeRate+3.4) > 1e-9 || math.Abs(q.RecoveryPP-1.1) > 1e-9 || q.Trend15mRate == nil || *q.Trend15mRate != 0.625 {
		t.Fatalf("%+v", q)
	}
	badKosdaq, _ := parseIndexQuote("KOSDAQ", prices, daily, nil, now)
	badStale, staleNote := parseIndexQuote("KOSPI", prices, daily, nil, now.Add(11*time.Minute))
	badDaily, _ := parseIndexQuote("KOSPI", prices, nil, nil, now)
	if !strings.Contains(staleNote, "신선도 초과") {
		t.Fatal("stale note", staleNote)
	}
	for _, bad := range []*IndexQuote{nil, badKosdaq, badStale, badDaily, computeIndexQuote("KOSPI", 4830, 5000, 0, 1)} {
		if ok, _ := evaluateIndexFilter(bad, defaultTrading()); ok {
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
	// 후보는 당일 것만 유효하므로 고정 날짜를 쓰면 그 날짜가 지난 뒤 테스트가 실패합니다.
	post := httptest.NewRequest("POST", "/candidates", strings.NewReader(`{"date":"`+time.Now().In(kst).Format("2006-01-02")+`","candidates":[{"symbol":"123456","market":"코스닥"}]}`))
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
		if toString(m["index_15m_pct"]) != "+0.33%" || toString(m["index_pct"]) != "-3.40%" || toString(m["index_recovery_pp"]) != "+1.10%p" || len(m) != 5 {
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
				body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"closePrice":"970"}]}}`, stamp)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	st := newState()
	if _, ok := e.checkIndex(&Config{}, st, "123456", "KOSDAQ", now.Unix()+300); ok || st.Cooldown["123456"] == 0 || calls != 3 {
		t.Fatal("crash recheck", calls)
	}
	outage = true
	st.IndexFailStreak = 30
	if _, ok := e.checkIndex(&Config{}, st, "654321", "KOSDAQ", now.Unix()+300); ok || st.Cooldown["654321"] != 0 || st.IndexFailStreak != 31 {
		t.Fatal("outage bypass")
	}
}

// 2026-12-16 하루 종일 지수 조회가 실패한 회귀 테스트.
// 공식 스펙상 prices timestamp는 nullable이라 null이면 기존 2분 신선도 조건에서 항상 실패했습니다.
func TestIndexQuoteNullTimestampFallback(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-12-16T13:06:00+09:00")
	now = now.In(kst)
	daily := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-16T09:00:00+09:00","lowPrice":"4775","closePrice":"4830"},{"timestamp":"2026-12-15T09:00:00+09:00","closePrice":"5000"}]}}`)
	minutes := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-16T13:05:00+09:00","closePrice":"4830"},{"timestamp":"2026-12-16T12:50:00+09:00","closePrice":"4800"}]}}`)

	// timestamp null이어도 lastPrice가 1분봉 종가와 대조 일치하면 현재가 우선 사용
	nullTS := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":null,"lastPrice":"4840"}]}`)
	q, note := parseIndexQuote("KOSPI", nullTS, daily, minutes, now)
	if !q.OK || q.Price != 4840 || !strings.Contains(note, "timestamp null") || !strings.Contains(note, "현재가 4840 사용") {
		t.Fatalf("null ts cross-check: %+v note=%q", q, note)
	}
	// 현재가와 1분봉 종가가 크게 어긋나면 1분봉 대체
	mismatch := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":null,"lastPrice":"4900"}]}`)
	q, note = parseIndexQuote("KOSPI", mismatch, daily, minutes, now)
	if !q.OK || q.Price != 4830 || !strings.Contains(note, "대조 불일치") {
		t.Fatalf("null ts mismatch: %+v note=%q", q, note)
	}
	// 1분봉 없음 + 일봉 고저 범위 안 → 현재가 사용, 범위 밖 → 실패
	dailyRange := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-16T09:00:00+09:00","lowPrice":"4775","highPrice":"4900","closePrice":"4830"},{"timestamp":"2026-12-15T09:00:00+09:00","closePrice":"5000"}]}}`)
	q, note = parseIndexQuote("KOSPI", nullTS, dailyRange, nil, now)
	if !q.OK || q.Price != 4840 || !strings.Contains(note, "고저 범위") {
		t.Fatalf("null ts daily range: %+v note=%q", q, note)
	}
	outRange := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":null,"lastPrice":"4950"}]}`)
	q, note = parseIndexQuote("KOSPI", outRange, dailyRange, nil, now)
	if q.OK || !strings.Contains(note, "검증 불가") {
		t.Fatalf("null ts out of range: %+v note=%q", q, note)
	}
	// 9분 지연 timestamp는 허용, 11분 지연은 1분봉 대체
	delayed := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":"2026-12-16T12:57:00+09:00","lastPrice":"4830"}]}`)
	if q, note = parseIndexQuote("KOSPI", delayed, daily, nil, now); !q.OK || note != "" {
		t.Fatalf("9m delayed: %+v note=%q", q, note)
	}
	stale := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":"2026-12-16T12:55:00+09:00","lastPrice":"4830"}]}`)
	if q, note = parseIndexQuote("KOSPI", stale, daily, minutes, now); !q.OK || !strings.Contains(note, "신선도 초과") {
		t.Fatalf("11m stale fallback: %+v note=%q", q, note)
	}
	// 소수초 timestamp, 심볼 소문자
	frac := decodeJSON(t, `{"result":[{"symbol":"kospi","timestamp":"2026-12-16T13:05:59.123+09:00","lastPrice":"4830.5"}]}`)
	if q, _ = parseIndexQuote("KOSPI", frac, daily, nil, now); !q.OK || q.Price != 4830.5 {
		t.Fatalf("fractional ts: %+v", q)
	}
	// 심볼 없음 → 원인 명시
	other := decodeJSON(t, `{"result":[{"symbol":"KOSDAQ","timestamp":"2026-12-16T13:06:00+09:00","lastPrice":"970"}]}`)
	if q, note = parseIndexQuote("KOSPI", other, daily, nil, now); q.OK || !strings.Contains(note, "심볼 없음") {
		t.Fatalf("missing symbol: %+v note=%q", q, note)
	}
}

// 일봉 timestamp가 오늘 15:30(미래)으로 와도 오늘 봉으로 처리하고,
// 미래 날짜 봉이 섞여 있어도 전체를 실패시키지 않습니다.
func TestIndexQuoteDailyFutureTimestamp(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-12-16T13:06:00+09:00")
	now = now.In(kst)
	prices := decodeJSON(t, `{"result":[{"symbol":"KOSPI","timestamp":"2026-12-16T13:06:00+09:00","lastPrice":"4830"}]}`)
	daily := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-17T09:00:00+09:00","lowPrice":"1","closePrice":"1"},{"timestamp":"2026-12-16T15:30:00+09:00","lowPrice":"4775","closePrice":"4830"},{"timestamp":"2026-12-15T09:00:00+09:00","closePrice":"5000"}]}}`)
	q, note := parseIndexQuote("KOSPI", prices, daily, nil, now)
	if !q.OK || q.DayLow != 4775 || q.PrevClose != 5000 {
		t.Fatalf("future daily: %+v note=%q", q, note)
	}
	// 오늘 일봉이 아직 없으면 저점=현재가 보수 계산으로 통과(급락이면 회복 0이라 억제됨)
	noToday := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-15T09:00:00+09:00","closePrice":"5000"},{"timestamp":"2026-12-14T09:00:00+09:00","closePrice":"4900"}]}}`)
	q, note = parseIndexQuote("KOSPI", prices, noToday, nil, now)
	if !q.OK || q.RecoveryPP != 0 || !strings.Contains(note, "보수 계산") {
		t.Fatalf("no today candle: %+v note=%q", q, note)
	}
	if allow, _ := evaluateIndexFilter(q, defaultTrading()); allow {
		t.Fatal("crash with unknown low should suppress")
	}
}

// 지수 회복 재신호: 회복 폭 + 15분 방향 조건.
func TestIndexRecoveryConfirmed(t *testing.T) {
	pos, neg := 0.21, -0.1
	cases := []struct {
		q    *IndexQuote
		want bool
	}{
		{&IndexQuote{OK: true, ChangeRate: -2.5, RecoveryPP: 0.55, Trend15mRate: &pos}, true},
		{&IndexQuote{OK: true, ChangeRate: -2.5, RecoveryPP: 0.55, Trend15mRate: &neg}, false},
		{&IndexQuote{OK: true, ChangeRate: -2.9, RecoveryPP: 0.1, Trend15mRate: &pos}, false},
		{&IndexQuote{OK: true, ChangeRate: -2.5, RecoveryPP: 0.9}, true},  // 추세 미확인 + 강한 회복
		{&IndexQuote{OK: true, ChangeRate: -1.5, RecoveryPP: 0.4}, true},  // 급락 구간 이탈
		{&IndexQuote{OK: true, ChangeRate: -2.5, RecoveryPP: 0.4}, false}, // 추세 미확인 + 약한 회복
		{&IndexQuote{OK: false, RecoveryPP: 1.0, Trend15mRate: &pos}, false},
		{nil, false},
	}
	for i, c := range cases {
		if got := indexRecoveryConfirmed(c.q, defaultTrading()); got != c.want {
			t.Fatalf("case %d: got %v want %v (%+v)", i, got, c.want, c.q)
		}
	}
}

// 거절 사유 구분: 급락 구간 신호/지수 사유만 재신호 대상.
func TestRejectIsIndexRelated(t *testing.T) {
	crash := &PendingDecision{IndexFetchedAt: 1, IndexChangeRate: -2.95}
	mild := &PendingDecision{IndexFetchedAt: 1, IndexChangeRate: -0.5}
	if !rejectIsIndexRelated(crash, "변동성 과다", defaultTrading()) {
		t.Fatal("crash-zone signal should be index related")
	}
	if rejectIsIndexRelated(mild, "과열·변동성 과다", defaultTrading()) {
		t.Fatal("stock-specific reject must keep 30min cooldown")
	}
	if !rejectIsIndexRelated(mild, "지수 급락 구간이라 거절", defaultTrading()) {
		t.Fatal("explicit index reason should be index related")
	}
	if rejectIsIndexRelated(nil, "지수 급락", defaultTrading()) {
		t.Fatal("nil pending")
	}
}

// 감시 표시 → 최소 간격 후 회복 확인 시 쿨다운 해제, 하루 상한 적용.
func TestReleaseIndexWatches(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s, toss: &tossClient{store: s}}
	now := time.Now().In(kst)
	s.saveToken(&tokenCache{AccessToken: "mock", ExpiresAt: now.Unix() + 3600})
	old := httpClient
	defer func() { httpClient = old }()
	// 전일 종가 5000, 저점 4850, 현재 4900(-2.0%, 회복 1.0%p), 15분 전 4870 → 추세 양수
	httpClient = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
		stamp := now.Format(time.RFC3339)
		body := "{}"
		switch req.URL.Query().Get("interval") {
		case "":
			body = fmt.Sprintf(`{"result":[{"symbol":"KOSPI","timestamp":%q,"lastPrice":"4900"}]}`, stamp)
		case "1d":
			body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"lowPrice":"4850"},{"timestamp":%q,"closePrice":"5000"}]}}`, stamp, now.AddDate(0, 0, -1).Format(time.RFC3339))
		case "1m":
			body = fmt.Sprintf(`{"result":{"candles":[{"timestamp":%q,"closePrice":"4900"},{"timestamp":%q,"closePrice":"4870"}]}}`, stamp, now.Add(-15*time.Minute).Format(time.RFC3339))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	// defaultTrading().entryWindow(09:10~14:30) 안에서만 해제되므로 해제 시각을 장중으로 고정합니다.
	releaseAt := time.Date(2026, 12, 18, 10, 0, 0, 0, kst)
	st := newState()
	st.Cooldown["267260"] = releaseAt.Unix() + 1200
	if !markIndexWatch(st, "267260", "KOSPI", releaseAt.Add(-5*time.Minute)) {
		t.Fatal("mark failed")
	}
	e.releaseIndexWatches(&Config{}, st, releaseAt) // 최소 간격(10분) 미달 → 유지
	if st.Cooldown["267260"] == 0 {
		t.Fatal("released before min gap")
	}
	e.releaseIndexWatches(&Config{}, st, releaseAt.Add(6*time.Minute)) // 11분 경과 → 해제
	if _, exists := st.Cooldown["267260"]; exists {
		t.Fatal("cooldown not released on recovery")
	}
	if st.IndexWatch["267260"].Active || st.IndexWatch["267260"].Releases != 1 {
		t.Fatalf("watch state %+v", st.IndexWatch["267260"])
	}
	// 하루 상한(2회) 도달 후에는 감시 표시 자체가 되지 않습니다.
	st.IndexWatch["267260"].Releases = indexResignalMaxPerDay
	if markIndexWatch(st, "267260", "KOSPI", releaseAt) {
		t.Fatal("mark should fail at daily cap")
	}
}
func TestIndexMinuteFutureLabelExcluded(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 15, 4, 0, kst)
	data := decodeJSON(t, `{"result":{"candles":[{"timestamp":"2026-12-30T09:16:00+09:00","closePrice":"120"},{"timestamp":"2026-12-30T09:15:00+09:00","closePrice":"101"},{"timestamp":"2026-12-30T09:00:00+09:00","closePrice":"100"}]}}`)
	if px, _, ok := latestMinuteClose(data, now); !ok || px != 101 {
		t.Fatal(px)
	}
	if tr := indexTrend(data, now); tr == nil || *tr < .99 || *tr > 1.01 {
		t.Fatal(tr)
	}
}
