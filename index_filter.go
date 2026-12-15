package main

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

const (
	indexCrashRatePct  = -2.0 // 전일 대비 이 이하이면 급락 구간
	indexRecoveryMinPP = 0.3  // 장중 저점 대비 회복이 이 미만(%포인트)일 때만 억제(급락 진행/저점 부근). 이상이면 방향성 판단을 Muse에 넘김
)

// 지수 조회 결과. State에 저장돼 state.php로도 노출됩니다(계좌 정보 없음).
type IndexQuote struct {
	Symbol     string  `json:"symbol"`      // KOSPI | KOSDAQ
	Price      float64 `json:"price"`       // 현재 지수
	PrevClose  float64 `json:"prev_close"`  // 전일 종가
	DayLow     float64 `json:"day_low"`     // 장중 저점
	ChangeRate float64 `json:"change_rate"` // 전일 대비 등락률(%)
	RecoveryPP float64 `json:"recovery_pp"` // 장중 저점 대비 회복 폭(%포인트)
	// 최근 15분 지수 변화율(%). 방향성 판단용이며 조회/파싱 실패 시 nil(확인 불가).
	Trend15mRate *float64 `json:"trend_15m_rate,omitempty"`
	FetchedAt    int64    `json:"fetched_at"` // 조회 시각(unix)
	OK           bool     `json:"ok"`         // 계산에 필요한 값을 모두 받았는지
}

// 후보에 시장 정보가 없을 때 쓰는 알려진 코스닥 종목. 후보의 market 필드가 우선합니다.
var knownKosdaqSymbols = map[string]bool{
	"086520": true, // 에코프로
	"058470": true, // 리노공업
	"125490": true, // 한라캐스트
	"277810": true, // 레인보우로보틱스
}

// 시장 문자열 정규화. 알 수 없으면 "".
func normalizeMarket(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "KOSPI", "코스피", "유가증권":
		return "KOSPI"
	case "KOSDAQ", "코스닥":
		return "KOSDAQ"
	}
	return ""
}

// 종목의 시장 판정. 반환: 시장(KOSPI|KOSDAQ), 기본값으로 추정했는지 여부.
func marketForSymbol(symbol string, candidateMarkets map[string]string) (string, bool) {
	if m := normalizeMarket(candidateMarkets[symbol]); m != "" {
		return m, false
	}
	if knownKosdaqSymbols[symbol] {
		return "KOSDAQ", false
	}
	return "KOSPI", true
}

// 지수 필터 판정. allow=false면 신호를 만들지 않습니다.
func evaluateIndexFilter(q *IndexQuote) (bool, string) {
	if q == nil || !q.OK {
		return false, "지수 조회에 실패해 진입 신호를 보류합니다."
	}
	if q.ChangeRate <= indexCrashRatePct+1e-9 && q.RecoveryPP < indexRecoveryMinPP-1e-9 { // 부동소수 경계 오차 허용
		return false, fmt.Sprintf("%s %.2f%% 급락 구간이고 장중 저점 대비 회복이 %.2f%%포인트로 %.1f%%포인트 미만(급락 진행/저점 부근)이라 진입 신호를 만들지 않습니다.",
			q.Symbol, q.ChangeRate, q.RecoveryPP, indexRecoveryMinPP)
	}
	return true, ""
}

// 현재가·전일 종가·장중 저점으로 등락률과 회복 폭을 계산합니다.
func computeIndexQuote(symbol string, price, prevClose, dayLow float64, fetchedAt int64) *IndexQuote {
	q := &IndexQuote{Symbol: symbol, Price: price, PrevClose: prevClose, DayLow: dayLow, FetchedAt: fetchedAt}
	if !positive(price) || !positive(prevClose) || !positive(dayLow) {
		return &IndexQuote{Symbol: symbol, FetchedAt: fetchedAt}
	}
	if dayLow > price {
		dayLow = price
		q.DayLow = dayLow
	}
	q.ChangeRate = (price - prevClose) / prevClose * 100
	q.RecoveryPP = (price - dayLow) / prevClose * 100
	if math.IsInf(q.ChangeRate, 0) || math.IsInf(q.RecoveryPP, 0) || math.IsNaN(q.RecoveryPP) {
		return &IndexQuote{Symbol: symbol, FetchedAt: fetchedAt}
	}
	q.OK = true
	return q
}

func positive(n float64) bool { return n > 0 && !math.IsInf(n, 0) }

func indexItems(data any, key string) []any {
	result := apiResult(data)
	if m := asMap(result); m != nil {
		if v := asList(m[key]); v != nil {
			return v
		}
		return asList(m["items"])
	}
	return asList(result)
}

func indexTime(m map[string]any) time.Time {
	t, _ := time.Parse(time.RFC3339, toString(m["timestamp"]))
	return t.In(kst)
}

func freshIndex(t, now time.Time) bool {
	age := now.Sub(t)
	return t.Format("2006-01-02") == now.Format("2006-01-02") && age >= -5*time.Second && age <= 2*time.Minute
}

func parseIndexQuote(symbol string, prices, daily, minutes any, now time.Time) *IndexQuote {
	bad := &IndexQuote{Symbol: symbol, FetchedAt: now.Unix()}
	var price, low, prev float64
	var lastDay time.Time
	for _, item := range indexItems(prices, "prices") {
		m := asMap(item)
		if toString(m["symbol"]) == symbol && freshIndex(indexTime(m), now) {
			price, _ = toFloat(m["lastPrice"])
			break
		}
	}
	if !positive(price) {
		return bad
	}
	for _, item := range indexItems(daily, "candles") {
		m := asMap(item)
		ts := indexTime(m)
		if ts.IsZero() || ts.After(now) {
			return bad
		}
		if ts.Format("2006-01-02") == now.Format("2006-01-02") {
			low, _ = toFloat(m["lowPrice"])
		} else if ts.After(lastDay) && now.Sub(ts) < 14*24*time.Hour {
			prev, _ = toFloat(m["closePrice"])
			lastDay = ts
		}
	}
	q := computeIndexQuote(symbol, price, prev, low, now.Unix())
	if q.OK {
		q.Trend15mRate = indexTrend(minutes, now)
	}
	return q
}

// Compare actual timestamps, not array offsets. Never cross trading days.
func indexTrend(data any, now time.Time) *float64 {
	closes := map[int64]float64{}
	var latest time.Time
	for _, item := range indexItems(data, "candles") {
		m := asMap(item)
		t := indexTime(m)
		close, _ := toFloat(m["closePrice"])
		if t.After(now) || t.Format("2006-01-02") != now.Format("2006-01-02") || !positive(close) {
			continue
		}
		closes[t.Unix()] = close
		if t.After(latest) {
			latest = t
		}
	}
	ref := closes[latest.Unix()-900]
	if !freshIndex(latest, now) || ref == 0 {
		return nil
	}
	change := (closes[latest.Unix()] - ref) / ref * 100
	if math.IsInf(change, 0) {
		return nil
	}
	return &change
}

func (s *store) candidateMarkets() map[string]string {
	markets := map[string]string{}
	if data := s.loadCandidates(); data != nil {
		for _, c := range data.Candidates {
			markets[c.Symbol] = c.Market
		}
	}
	return markets
}

func (e *engine) checkIndex(cfg *Config, st *State, symbol, market string, expiry int64) (*IndexQuote, bool) {
	market = normalizeMarket(market)
	fallback := false
	if market == "" {
		market, fallback = marketForSymbol(symbol, e.store.candidateMarkets())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := "/api/v1/market-indicators/"
	get := func(endpoint string, params url.Values) any {
		status, data, _, err := e.toss.apiCallContext(ctx, cfg, "GET", path+endpoint, params, nil, "")
		if err != nil || status != 200 {
			e.log(fmt.Sprintf("지수 조회 실패 %s %s HTTP %d", market, endpoint, status))
			return nil
		}
		return data
	}
	prices := get("prices", url.Values{"symbols": {market}})
	var daily, minutes any
	if prices != nil {
		daily = get(market+"/candles", url.Values{"interval": {"1d"}, "count": {"2"}})
		if daily != nil && expiry == 0 {
			minutes = get(market+"/candles", url.Values{"interval": {"1m"}, "count": {"16"}})
		}
	}
	now := time.Now().In(kst)
	q := parseIndexQuote(market, prices, daily, minutes, now)
	if st.IndexQuotes == nil {
		st.IndexQuotes = map[string]*IndexQuote{}
	}
	st.IndexQuotes[market] = q
	if q.OK {
		st.IndexFailStreak = 0
	} else {
		st.IndexFailStreak++
	}
	allow, reason := evaluateIndexFilter(q)
	if !allow {
		if q.OK {
			st.Cooldown[symbol] = now.Unix() + 600
			reason += " (10분 쿨다운)"
		}
		e.blockLog(st, fmt.Sprintf("지수 필터 보류 %s %s - %s", symbol, market, reason))
		return nil, false
	}
	if now.Format("15:04") > entryEnd || (expiry > 0 && now.Unix() >= expiry) {
		e.log("지수 확인 중 진입 시간 또는 승인 기한 만료: " + symbol)
		return nil, false
	}
	if fallback {
		e.log("후보 시장 정보 없음: " + symbol + " KOSPI 기준 적용")
	}
	return q, true
}

func indexFetchedAtJSON(unix int64) any {
	if unix <= 0 {
		return nil
	}
	return time.Unix(unix, 0).In(kst).Format(time.RFC3339)
}
