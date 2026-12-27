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

	// 지수 현재가 신선도 상한. 공식 스펙상 timestamp는 nullable(데이터 미제공 시 null)이고
	// 제공 주기가 명시돼 있지 않아, 기존 2분 조건은 지연 제공만으로 하루 종일 실패할 수 있었습니다.
	// 10분까지는 허용하되 그보다 오래된 지수로는 급락 판정을 하지 않습니다.
	indexPriceMaxAge    = 10 * time.Minute
	indexPriceMaxFuture = 2 * time.Minute // 시계 오차 허용
	// 1분봉은 봉 시작 시각 기준이라 최신 봉이 최대 약 1분+제공 지연만큼 오래될 수 있습니다.
	indexMinuteMaxAge = 5 * time.Minute
	// timestamp가 null/지연인 lastPrice를 1분봉 최신 종가와 대조할 때 허용하는 차이(%).
	// 이 안이면 lastPrice를 유효한 현재가로 보고 우선 사용합니다.
	indexPriceCrossCheckPct = 0.5

	// 지수 회복 재신호: 급락 구간에서 거절/억제된 종목은 쿨다운(30분/10분)이
	// 끝나기 전이라도 지수 회복 방향이 확인되면 쿨다운을 풀어 재신호합니다.
	// 무한 재신호 방지: 표시 후 최소 10분 경과 + 종목당 하루 최대 2회 해제.
	indexResignalMinGapSeconds = 600
	indexResignalMaxPerDay     = 2
	// 15분 변화율을 확인할 수 없을 때 회복 폭만으로 방향을 인정하는 기준(%포인트).
	indexRecoveryStrongPP = 0.8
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
func evaluateIndexFilter(q *IndexQuote, set TradingSettings) (bool, string) {
	if q == nil || !q.OK {
		return false, "지수 조회에 실패해 진입 신호를 보류합니다."
	}
	if q.ChangeRate <= set.indexCrashRate()+1e-9 && q.RecoveryPP < set.indexRecoveryMin()-1e-9 { // 부동소수 경계 오차 허용
		return false, fmt.Sprintf("%s %.2f%% 급락 구간이고 장중 저점 대비 회복이 %.2f%%포인트로 %.1f%%포인트 미만(급락 진행/저점 부근)이라 진입 신호를 만들지 않습니다.",
			q.Symbol, q.ChangeRate, q.RecoveryPP, set.indexRecoveryMin())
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

// timestamp 파싱. 공식 형식은 RFC3339(+09:00)이며 소수초가 붙을 수 있습니다.
// 오프셋이 없으면 KST로 간주합니다. 파싱 실패 시 zero time을 반환합니다.
func indexTime(m map[string]any) time.Time {
	raw := strings.TrimSpace(toString(m["timestamp"]))
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, raw, kst); err == nil {
			return t.In(kst)
		}
	}
	return time.Time{}
}

func freshIndex(t, now time.Time, maxAge time.Duration) bool {
	if t.IsZero() || t.Format("2006-01-02") != now.Format("2006-01-02") {
		return false
	}
	age := now.Sub(t)
	return age >= -indexPriceMaxFuture && age <= maxAge
}

// 1분봉 최신 종가. prices timestamp가 null/지연이라 현재가를 못 쓸 때의 대체값입니다.
// 봉 timestamp는 봉 시작 시각(공식 스펙)입니다.
func latestMinuteClose(data any, now time.Time) (float64, time.Time, bool) {
	var best float64
	var bestT time.Time
	for _, item := range indexItems(data, "candles") {
		m := asMap(item)
		if m == nil {
			continue
		}
		t := indexTime(m)
		close, _ := toFloat(m["closePrice"])
		if !positive(close) || !freshIndex(t, now, indexMinuteMaxAge) {
			continue
		}
		if bestT.IsZero() || t.After(bestT) {
			best, bestT = close, t
		}
	}
	return best, bestT, positive(best)
}

// 지수 응답 파싱. 두 번째 반환값은 실패 원인 또는 대체 경로를 쓴 경우의 참고 사유입니다.
// 공식 스펙(openapi 1.2.32): prices는 result 배열, 항목은 symbol/timestamp(nullable)/lastPrice(문자열 십진수).
// candles는 result.candles 배열(최신순), 항목 timestamp는 봉 시작 시각, 가격은 문자열 십진수입니다.
func parseIndexQuote(symbol string, prices, daily, minutes any, now time.Time) (*IndexQuote, string) {
	bad := &IndexQuote{Symbol: symbol, FetchedAt: now.Unix()}
	today := now.Format("2006-01-02")

	// 1) 현재가 후보. timestamp가 신선하면 그대로 쓰고, null/파싱 불가/지연이면
	// lastPrice 자체는 유효한 현재가일 수 있어 버리지 않고 아래에서 검증 후 우선 사용합니다.
	var price, candidate float64
	priceNote := ""
	items := indexItems(prices, "prices")
	var found map[string]any
	for _, item := range items {
		m := asMap(item)
		if m != nil && strings.EqualFold(strings.TrimSpace(toString(m["symbol"])), symbol) {
			found = m
			break
		}
	}
	switch {
	case prices == nil:
		priceNote = "prices 응답 없음"
	case found == nil:
		priceNote = fmt.Sprintf("prices 응답에 %s 심볼 없음(항목 %d개)", symbol, len(items))
	default:
		p, _ := toFloat(found["lastPrice"])
		rawTS := strings.TrimSpace(toString(found["timestamp"]))
		ts := indexTime(found)
		switch {
		case !positive(p):
			priceNote = fmt.Sprintf("lastPrice 해석 실패(값 %q)", toString(found["lastPrice"]))
		case rawTS == "":
			candidate = p
			priceNote = "prices timestamp null(데이터 미제공)"
		case ts.IsZero():
			candidate = p
			priceNote = fmt.Sprintf("prices timestamp 파싱 실패(값 %q)", rawTS)
		case ts.Format("2006-01-02") != today:
			candidate = p
			priceNote = fmt.Sprintf("prices timestamp 날짜 불일치(%s)", ts.Format(time.RFC3339))
		case now.Sub(ts) > indexPriceMaxAge:
			candidate = p
			priceNote = fmt.Sprintf("prices timestamp 신선도 초과(%s, %s 경과)", ts.Format(time.RFC3339), now.Sub(ts).Round(time.Second))
		case now.Sub(ts) < -indexPriceMaxFuture:
			candidate = p
			priceNote = fmt.Sprintf("prices timestamp가 미래(%s)", ts.Format(time.RFC3339))
		default:
			price = p
		}
	}

	// 2) 일봉: 오늘 고저 + 전일 종가. 오늘 봉 timestamp가 장 마감(15:30) 등 미래 시각으로
	// 와도 날짜가 오늘이면 오늘 봉으로 취급하고, 미래 날짜 봉은 건너뜁니다.
	var low, high, prev float64
	var lastDay time.Time
	dailyItems := indexItems(daily, "candles")
	skipped := 0
	for _, item := range dailyItems {
		m := asMap(item)
		if m == nil {
			skipped++
			continue
		}
		ts := indexTime(m)
		if ts.IsZero() {
			skipped++
			continue
		}
		date := ts.Format("2006-01-02")
		switch {
		case date == today:
			if v, _ := toFloat(m["lowPrice"]); positive(v) {
				low = v
			}
			if v, _ := toFloat(m["highPrice"]); positive(v) {
				high = v
			}
		case date < today && ts.After(lastDay) && now.Sub(ts) < 14*24*time.Hour:
			if v, _ := toFloat(m["closePrice"]); positive(v) {
				prev, lastDay = v, ts
			}
		default:
			skipped++
		}
	}

	// 3) 현재가 확정. 신선한 timestamp가 없으면 후보 현재가를 검증합니다.
	if !positive(price) {
		mp, mt, minuteOK := latestMinuteClose(minutes, now)
		switch {
		case positive(candidate) && minuteOK:
			diffPct := math.Abs(candidate-mp) / mp * 100
			if diffPct <= indexPriceCrossCheckPct {
				price = candidate
				priceNote += fmt.Sprintf(" → 1분봉 종가 %g(%s)와 대조 일치(차이 %.3f%%)해 현재가 %g 사용", mp, mt.Format("15:04:05"), diffPct, candidate)
			} else {
				price = mp
				priceNote += fmt.Sprintf(" → 현재가 %g와 1분봉 종가 %g(%s) 대조 불일치(차이 %.3f%%)로 1분봉 대체", candidate, mp, mt.Format("15:04:05"), diffPct)
			}
		case positive(candidate) && positive(low) && positive(high) && candidate >= low && candidate <= high:
			// 1분봉이 없으면 오늘 일봉 고저 범위 안일 때만 현재가를 인정합니다.
			price = candidate
			priceNote += fmt.Sprintf(" → 1분봉 없음, 일봉 고저 범위(%g~%g) 안이라 현재가 %g 사용", low, high, candidate)
		case minuteOK:
			price = mp
			priceNote += fmt.Sprintf(" → 1분봉 최신 종가 %g(%s)로 대체", mp, mt.Format("15:04:05"))
		default:
			return bad, priceNote + "; 현재가 검증 불가(1분봉 없음, 일봉 고저 범위 밖/미확인)"
		}
	}
	if daily == nil {
		return bad, "일봉 응답 없음"
	}
	if !positive(prev) {
		return bad, fmt.Sprintf("일봉에서 전일 종가를 찾지 못함(항목 %d개, 건너뜀 %d개, 오늘 저점 %g)", len(dailyItems), skipped, low)
	}
	note := priceNote
	if !positive(low) {
		// 오늘 일봉이 아직 없으면 저점을 현재가로 둬 회복 폭 0으로 보수적으로 계산합니다.
		// 급락 구간이면 억제되고, 급락이 아니면 통과합니다.
		low = price
		if note != "" {
			note += "; "
		}
		note += "오늘 일봉 저점 없음 → 저점=현재가로 보수 계산(회복 0)"
	}
	q := computeIndexQuote(symbol, price, prev, low, now.Unix())
	if !q.OK {
		return bad, fmt.Sprintf("지수 계산 실패(현재가 %g, 전일 종가 %g, 저점 %g)", price, prev, low)
	}
	q.Trend15mRate = indexTrend(minutes, now)
	return q, note
}

// Compare actual timestamps, not array offsets. Never cross trading days.
func indexTrend(data any, now time.Time) *float64 {
	closes := map[int64]float64{}
	var latest time.Time
	for _, item := range indexItems(data, "candles") {
		m := asMap(item)
		if m == nil {
			continue
		}
		t := indexTime(m)
		close, _ := toFloat(m["closePrice"])
		if t.IsZero() || t.After(now.Add(indexPriceMaxFuture)) || t.Format("2006-01-02") != now.Format("2006-01-02") || !positive(close) {
			continue
		}
		closes[t.Unix()] = close
		if t.After(latest) {
			latest = t
		}
	}
	if latest.IsZero() || !freshIndex(latest, now, indexMinuteMaxAge) {
		return nil
	}
	// 정확히 15분 전 봉이 없으면 ±1분 안에서 가장 가까운 봉을 씁니다.
	var ref float64
	bestDiff := int64(61)
	for ts, close := range closes {
		diff := ts - (latest.Unix() - 900)
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff, ref = diff, close
		}
	}
	if ref == 0 {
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
	day := time.Now().In(kst).Format("2006-01-02")
	for _, p := range s.liveList(day).Extra {
		markets[p.Symbol] = p.Market
	}
	for _, p := range s.dailyPicks(day) {
		markets[p.Symbol] = p.Market
	}
	if data := s.loadCandidates(); data != nil && candidatesActive(data, day) {
		for _, c := range data.Candidates {
			// 시장을 비워 보낸 후보가 이미 아는 시장을 지우지 않게 합니다.
			if normalizeMarket(c.Market) != "" {
				markets[c.Symbol] = c.Market
			}
		}
	}
	// 토스 종목 정보로 확인한 시장이 가장 우선입니다.
	for sym, info := range s.loadStockInfo(day).Rows {
		if normalizeMarket(info.Market) != "" {
			markets[sym] = info.Market
		}
	}
	return markets
}

// 거절이 지수 급락 때문인지 판정합니다. 신호 생성 시점 지수가 급락 구간이었거나
// 거절 사유에 지수 급락이 명시된 경우만 회복 재신호 대상으로 봅니다.
// 종목 자체 사유(과열·변동성 등) 거절은 기존 30분 쿨다운을 그대로 유지합니다.
func rejectIsIndexRelated(pd *PendingDecision, reason string, set TradingSettings) bool {
	if pd == nil {
		return false
	}
	if pd.IndexFetchedAt > 0 && pd.IndexChangeRate <= set.indexCrashRate()+1e-9 {
		return true
	}
	for _, kw := range []string{"지수 급락", "지수 하락", "급락 구간", "코스피 급락", "코스닥 급락", "지수 반등 미확인", "반등 방향 미확인"} {
		if strings.Contains(reason, kw) {
			return true
		}
	}
	return false
}

// 회복 재신호 감시 표시. 오늘 해제 횟수가 상한에 닿았으면 표시하지 않고 false를 반환합니다.
func markIndexWatch(st *State, symbol, market string, now time.Time) bool {
	if st.IndexWatch == nil {
		st.IndexWatch = map[string]*IndexWatch{}
	}
	w := st.IndexWatch[symbol]
	if w == nil {
		w = &IndexWatch{}
		st.IndexWatch[symbol] = w
	}
	if w.Releases >= indexResignalMaxPerDay {
		w.Active = false
		return false
	}
	if m := normalizeMarket(market); m != "" {
		w.Market = m
	}
	w.Active = true
	w.Since = now.Unix()
	return true
}

// 지수 회복 방향 확인. 저점 대비 회복이 억제 기준(0.3%포인트) 이상이고
// 최근 15분 변화율이 양수이면 회복으로 봅니다. 15분 변화율을 확인할 수 없으면
// 회복 폭이 0.8%포인트 이상이거나 급락 구간을 벗어난 경우에만 인정합니다.
func indexRecoveryConfirmed(q *IndexQuote, set TradingSettings) bool {
	if q == nil || !q.OK || q.RecoveryPP < set.indexRecoveryMin()-1e-9 {
		return false
	}
	if q.Trend15mRate != nil {
		return *q.Trend15mRate > 0
	}
	return q.RecoveryPP >= indexRecoveryStrongPP-1e-9 || q.ChangeRate > set.indexCrashRate()+1e-9
}

// 지수 1개 시장 조회+파싱. prices가 실패하거나 timestamp가 null이어도 1분봉으로
// 대체할 수 있도록 세 응답을 모두 조회합니다(신호 틱에서만 호출, 한도보다 훨씬 적음).
func (e *engine) fetchIndexQuote(cfg *Config, st *State, market string) (*IndexQuote, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := "/api/v1/market-indicators/"
	get := func(endpoint string, params url.Values) any {
		status, data, raw, err := e.toss.apiCallContext(ctx, cfg, "GET", path+endpoint, params, nil, "")
		if err != nil || status != 200 {
			// 에러 본문에는 코드/메시지만 담기며 키·토큰·계좌 정보는 없습니다.
			e.log(fmt.Sprintf("지수 조회 실패 %s %s HTTP %d err=%v body=%s", market, endpoint, status, err, truncate(string(raw), 300)))
			return nil
		}
		if data == nil {
			e.log(fmt.Sprintf("지수 조회 실패 %s %s HTTP 200이나 JSON 해석 불가 body=%s", market, endpoint, truncate(string(raw), 300)))
			return nil
		}
		return data
	}
	prices := get("prices", url.Values{"symbols": {market}})
	daily := get(market+"/candles", url.Values{"interval": {"1d"}, "count": {"2"}})
	minutes := get(market+"/candles", url.Values{"interval": {"1m"}, "count": {"16"}})
	now := e.now().In(kst)
	q, parseNote := parseIndexQuote(market, prices, daily, minutes, now)
	if parseNote != "" {
		e.log(fmt.Sprintf("지수 파싱 %s: %s", market, parseNote))
	}
	if st.IndexQuotes == nil {
		st.IndexQuotes = map[string]*IndexQuote{}
	}
	st.IndexQuotes[market] = q
	if q.OK {
		st.IndexFailStreak = 0
	} else {
		st.IndexFailStreak++
	}
	return q, parseNote
}

// 감시 중인 종목들의 지수를 확인해 회복 방향이 확인되면 쿨다운을 풉니다.
// 신호 생성 시간(09:10~14:30)에만, 표시 후 최소 간격이 지난 종목만 확인하며
// 같은 시장은 틱당 한 번만 조회합니다. 해제된 종목은 이번 틱 신호 평가에
// 포함되고, 신호가 만들어지면 지수 지표가 기존 경로대로 신호에 실립니다.
func (e *engine) releaseIndexWatches(cfg *Config, st *State, now time.Time) {
	set := cfg.settings()
	if len(st.IndexWatch) == 0 || !set.entryWindow(now, 0) {
		return
	}
	nowUnix := now.Unix()
	quotes := map[string]*IndexQuote{}
	for symbol, w := range st.IndexWatch {
		if w == nil || !w.Active || w.Releases >= indexResignalMaxPerDay {
			continue
		}
		if nowUnix-w.Since < indexResignalMinGapSeconds {
			continue
		}
		if until, exists := st.Cooldown[symbol]; !exists || until <= nowUnix {
			w.Active = false // 쿨다운이 이미 끝났으면 감시 종료
			continue
		}
		market := normalizeMarket(w.Market)
		if market == "" {
			market, _ = marketForSymbol(symbol, e.store.candidateMarkets())
			w.Market = market
		}
		q, seen := quotes[market]
		if !seen {
			q, _ = e.fetchIndexQuote(cfg, st, market)
			quotes[market] = q
		}
		if !indexRecoveryConfirmed(q, set) {
			continue
		}
		delete(st.Cooldown, symbol)
		w.Active = false
		w.Releases++
		trend := "15분 변화 미확인"
		if q.Trend15mRate != nil {
			trend = fmt.Sprintf("15분 변화 %+.2f%%", *q.Trend15mRate)
		}
		e.log(fmt.Sprintf("지수 회복 확인으로 재신호 대기 해제: %s %s %+.2f%%, 저점 대비 회복 %.2f%%p, %s (오늘 재신호 %d/%d회) - 신호 조건을 다시 평가합니다",
			e.label(symbol), q.Symbol, q.ChangeRate, q.RecoveryPP, trend, w.Releases, indexResignalMaxPerDay))
	}
}

func (e *engine) checkIndex(cfg *Config, st *State, symbol, market string, expiry int64) (*IndexQuote, bool) {
	set := cfg.settings()
	market = normalizeMarket(market)
	fallback := false
	if market == "" {
		market, fallback = marketForSymbol(symbol, e.store.candidateMarkets())
	}
	if fallback {
		// 시장을 확인하지 못한 종목은 코스피로 추정하되, 코스닥 지수도 통과해야 진입합니다.
		// 코스닥 종목을 코스피 지수로만 걸러 코스닥 급락을 놓치는 일을 막습니다.
		if other, _ := e.fetchIndexQuote(cfg, st, "KOSDAQ"); other != nil && other.OK {
			if ok, why := evaluateIndexFilter(other, set); !ok {
				e.blockLog(st, fmt.Sprintf("지수 필터 보류 %s (시장 미확인, 코스닥 기준) - %s", symbol, why))
				return nil, false
			}
		}
	}
	q, parseNote := e.fetchIndexQuote(cfg, st, market)
	now := e.now().In(kst)
	allow, reason := evaluateIndexFilter(q, set)
	if !allow {
		if !q.OK && parseNote != "" {
			reason += " (원인: " + parseNote + ")"
		}
		if q.OK {
			st.Cooldown[symbol] = now.Unix() + 600
			reason += " (10분 쿨다운)"
			// 급락 억제는 회복 확인 시 쿨다운을 풀 수 있도록 감시 표시합니다.
			if markIndexWatch(st, symbol, market, now) {
				reason += ", 지수 회복 확인 시 재신호"
			}
		}
		e.blockLog(st, fmt.Sprintf("지수 필터 보류 %s %s - %s", symbol, market, reason))
		return nil, false
	}
	if !set.entryWindow(now, expiry) {
		e.log("지수 확인 중 진입 시간 또는 승인 기한 만료: " + symbol)
		return nil, false
	}
	if fallback {
		e.log("후보 시장 정보 없음: " + symbol + " 코스피·코스닥 지수 모두 확인 후 KOSPI 기준 적용")
	}
	return q, true
}

func indexFetchedAtJSON(unix int64) any {
	if unix <= 0 {
		return nil
	}
	return time.Unix(unix, 0).In(kst).Format(time.RFC3339)
}
