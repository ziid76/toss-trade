package main

// 후보 종목 관측 기록 (2026-12-23).
// 엔진이 매 분 후보 종목 전체를 어떻게 봤는지를 날짜별 파일(candlog-YYYY-MM-DD.jsonl, 한 줄에 한 종목)로 남깁니다.
// 신호가 나온 종목뿐 아니라 나오지 않은 종목의 가격·모멘텀·탈락 사유가 남아, 신호 조건을 바꿨을 때의 결과를
// 사후에 다시 계산할 수 있습니다. 조회는 candidate_log(REST·MCP)로 하며 REST는 format=csv도 지원합니다.
// 외부 의존성 없이 운영하려고 DB 엔진 대신 날짜 단위 파일을 씁니다. 줄 단위 JSON이라 다른 DB로 그대로 적재할 수 있습니다.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const candLogKeepDays = 60

// 후보 상태. 위에서부터 먼저 해당하는 하나만 기록합니다(엔진의 신호 평가 순서와 같습니다).
var candStates = map[string]string{
	"held": "보유 중", "watch": "재검토 대기", "cooldown": "쿨다운", "reentry": "당일 재진입 제한", "stop_limit": "손절 후 재진입 한도 초과",
	"no_history": "시세 이력 부족", "mom_low": "모멘텀 하한 미달", "mom_high": "모멘텀 상한 초과", "below_avg": "30분 평균 이하",
	"dev_cap": "30분 평균 이격 상한 초과", "downtrend": "하락 중 반등(30분 전보다 낮음)", "failed_signal": "당일 실패 신호 차단", "eligible": "신호 조건 충족",
}

type candRow struct {
	T      int64              `json:"t"`
	Symbol string             `json:"s"`
	Origin string             `json:"o,omitempty"`
	Price  float64            `json:"p"`
	Quote  int64              `json:"qt,omitempty"`    // 거래소 시세 시각(unix). 조회 시각(t)과 차이가 크면 묵은 시세입니다
	Trend  *float64           `json:"tr,omitempty"`    // 30분 추세: 25~35분 전 가격 대비(%)
	High   float64            `json:"hi,omitempty"`    // 그 시각까지 엔진이 본 장중 최고가
	Past   float64            `json:"past,omitempty"`  // 모멘텀 기준이 된 12~25분 전 가격
	Mom    *float64           `json:"mom,omitempty"`   // 15분 모멘텀(%)
	Avg30  float64            `json:"avg30,omitempty"` // 30분 평균
	Dev    *float64           `json:"dev,omitempty"`   // 30분 평균 대비 이격(%)
	State  string             `json:"st"`
	Rank   int                `json:"rank,omitempty"` // 조건 충족 종목 중 모멘텀 순위(1이 최상위)
	Market string             `json:"mkt,omitempty"`
	Index  *float64           `json:"idx,omitempty"`   // 소속 지수 등락률(%)
	Idx15  *float64           `json:"idx15,omitempty"` // 소속 지수 15분 변화(%)
	IndAge int64              `json:"ind_age,omitempty"`
	Ind    map[string]float64 `json:"ind,omitempty"` // 그 시각에 엔진이 갖고 있던 지표(최근 2분 안에 조회한 종목만)
}

func roundN(v float64, n int) float64 {
	k := math.Pow(10, float64(n))
	return math.Round(v*k) / k
}

func (s *store) candLogFile(day string) string { return s.path("candlog-" + day + ".jsonl") }

// 이번 틱의 후보 종목 상태를 기록합니다. 장중(09:00~15:30)에 시세가 있는 종목만 남깁니다.
func (e *engine) logCandidates(st *State, set TradingSettings, prices map[string]float64, times map[string]string, now time.Time) {
	hm, today, nowUnix := now.Format("15:04"), now.Format("2006-01-02"), now.Unix()
	if hm < "09:00" || hm > marketCloseTime || now.Weekday() == time.Saturday || now.Weekday() == time.Sunday {
		return
	}
	universe := e.store.effectiveUniverse(today)
	if len(universe) == 0 {
		return
	}
	failed := map[string]bool{}
	if !set.AllowFailedSignal {
		failed = failedSignals(e.store.loadSignals(), today)
	}
	origins, markets := e.store.origins(today), e.store.candidateMarkets()
	rows := []*candRow{}
	for _, sym := range universe {
		price := prices[sym]
		if !positive(price) {
			continue
		}
		row := &candRow{T: nowUnix, Symbol: sym, Origin: origins[sym], Price: price, High: st.DayHigh[sym]}
		if t := indexTime(map[string]any{"timestamp": times[sym]}); !t.IsZero() {
			row.Quote = t.Unix()
		}
		trend, trendKnown := trendChange(st.Snapshots[sym], price, nowUnix)
		if trendKnown {
			row.Trend = floatPtr(roundN(trend*100, 3))
		}
		row.Market, _ = marketForSymbol(sym, markets)
		if q := st.IndexQuotes[row.Market]; q != nil && q.OK && nowUnix-q.FetchedAt <= 180 {
			row.Index, row.Idx15 = floatPtr(roundN(q.ChangeRate, 3)), q.Trend15mRate
		}
		if q := e.store.latestIndicators(sym, nowUnix); q != nil && len(q.Values) > 0 {
			row.IndAge, row.Ind = nowUnix-q.At, map[string]float64{}
			for k, v := range q.Values {
				row.Ind[k] = roundN(v, 4)
			}
		}
		past, avg, ready := entryHistory(st.Snapshots[sym], nowUnix)
		var momentum, deviation float64
		if ready {
			momentum, deviation = (price-past)/past, (price-avg)/avg
			row.Past, row.Avg30 = past, roundN(avg, 2)
			row.Mom, row.Dev = floatPtr(roundN(momentum*100, 3)), floatPtr(roundN(deviation*100, 3))
		}
		switch {
		case st.findPosition(sym) != nil:
			row.State = "held"
		case st.watching(sym):
			row.State = "watch"
		case st.Cooldown[sym] > nowUnix:
			row.State = "cooldown"
		case e.reentryBlocked(st, set, set.Mode, sym):
			row.State = "reentry"
		case stopLossReentryBlocked(st, sym, set):
			row.State = "stop_limit"
		case !ready:
			row.State = "no_history"
		case momentum < set.momentumMin()-1e-12:
			row.State = "mom_low"
		case momentum > set.momentumMax()+1e-12:
			row.State = "mom_high"
		case price <= avg:
			row.State = "below_avg"
		case deviation > set.avg30DeviationCap():
			row.State = "dev_cap"
		case !set.AllowReversalSignal && trendKnown && trend < 0:
			row.State = "downtrend"
		case failed[sym]:
			row.State = "failed_signal"
		default:
			row.State = "eligible"
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return
	}
	var ranked []*candRow
	for _, r := range rows {
		if r.State == "eligible" {
			ranked = append(ranked, r)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return *ranked[i].Mom > *ranked[j].Mom })
	for i, r := range ranked {
		r.Rank = i + 1
	}
	path := e.store.candLogFile(today)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		e.store.pruneCandLogs(today)
	}
	var b strings.Builder
	for _, r := range rows {
		if line, err := json.Marshal(r); err == nil {
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.WriteString(b.String())
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		e.noteOnce("candlog:"+today, "후보 관측 기록을 쓰지 못했습니다(거래에는 영향 없음): "+err.Error())
	}
}

func (s *store) pruneCandLogs(today string) {
	day, err := time.ParseInLocation("2006-01-02", today, kst)
	if err != nil {
		return
	}
	cutoff := day.AddDate(0, 0, -candLogKeepDays).Format("2006-01-02")
	for _, name := range s.candLogDays() {
		if name < cutoff {
			os.Remove(s.candLogFile(name))
		}
	}
}

func (s *store) candLogDays() []string {
	files, _ := filepath.Glob(s.path("candlog-*.jsonl"))
	days := []string{}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "candlog-"), ".jsonl")
		if dateRe.MatchString(name) {
			days = append(days, name)
		}
	}
	sort.Strings(days)
	return days
}

var candLogParams = []llmParam{
	{Name: "date", Type: "string", Description: "YYYY-MM-DD. 생략하면 오늘."},
	{Name: "symbol", Type: "string", Description: "종목 코드 6자리. 생략하면 전체."},
	{Name: "state", Type: "string", Description: "상태 하나만: eligible | held | watch | cooldown | reentry | stop_limit | no_history | mom_low | mom_high | below_avg | dev_cap | downtrend | failed_signal."},
	{Name: "from", Type: "string", Description: "시작 시각 HH:MM."},
	{Name: "to", Type: "string", Description: "종료 시각 HH:MM."},
	{Name: "offset", Type: "integer", Description: "건너뛸 행 수(nextOffset으로 이어서 조회)."},
	{Name: "limit", Type: "integer", Description: "최대 행 수(기본 500, 최대 5000). 시간순."},
}

var candCSVHead = []string{"date", "time", "quoteTime", "quoteAgeSec", "staleQuote", "symbol", "name", "origin", "price", "dayHigh", "fromHighPct", "trend30Pct", "pastPrice", "momentumPct", "avg30", "avg30DeviationPct", "state", "rank",
	"market", "indexChangePct", "index15mPct", "indicatorAgeSec", "atr_pct", "rvol5", "rs15_pp", "roc1_pct", "roc5_pct", "roc15_pct", "roc30_pct", "vwap", "ema5", "ema20", "spread_pct"}

// 후보 관측 기록 조회. 집계(상태별 건수)는 조건에 맞는 전체, 행은 offset·limit 범위만 돌려줍니다.
func (s *server) candidateLog(args map[string]any, today string) (map[string]any, error) {
	date, err := argDate(args, "date", today)
	if err != nil {
		return nil, err
	}
	symbol, state, from, to := strings.ToUpper(argString(args, "symbol")), argString(args, "state"), argString(args, "from"), argString(args, "to")
	if symbol != "" && !symbolRe.MatchString(symbol) {
		return nil, errors.New("symbol은 종목 코드 6자리여야 합니다.")
	}
	if state != "" && candStates[state] == "" {
		return nil, errors.New("state 값이 올바르지 않습니다.")
	}
	if from != "" && !hmRe.MatchString(from) || to != "" && !hmRe.MatchString(to) {
		return nil, errors.New("from, to는 HH:MM 형식이어야 합니다.")
	}
	offset, limit := argInt(args, "offset", 0, 1<<30), argInt(args, "limit", 500, 5000)
	names := s.store.candidateNames()
	counts := map[string]int{}
	rows := []map[string]any{}
	total := 0
	if f, err := os.Open(s.store.candLogFile(date)); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			var r candRow
			if json.Unmarshal(sc.Bytes(), &r) != nil || r.Symbol == "" {
				continue
			}
			hm := time.Unix(r.T, 0).In(kst).Format("15:04")
			if symbol != "" && r.Symbol != symbol || state != "" && r.State != state || from != "" && hm < from || to != "" && hm > to {
				continue
			}
			counts[r.State]++
			total++
			if total <= offset || len(rows) >= limit {
				continue
			}
			row := map[string]any{"date": date, "time": time.Unix(r.T, 0).In(kst).Format("15:04:05"), "symbol": r.Symbol, "name": names[r.Symbol], "origin": r.Origin,
				"price": r.Price, "state": r.State, "market": r.Market}
			if r.Quote > 0 {
				// 장 시작 전 시각이거나 조회보다 2분 넘게 이른 시세는 묵은 값입니다(전일 종가·예상가 등).
				open := time.Unix(r.T, 0).In(kst)
				open = time.Date(open.Year(), open.Month(), open.Day(), 9, 0, 0, 0, kst)
				row["quoteTime"], row["quoteAgeSec"] = time.Unix(r.Quote, 0).In(kst).Format("15:04:05"), r.T-r.Quote
				row["staleQuote"] = r.Quote < open.Unix() || r.T-r.Quote > 120
			}
			if r.Trend != nil {
				row["trend30Pct"] = *r.Trend
			}
			if r.High > 0 {
				row["dayHigh"], row["fromHighPct"] = r.High, roundN((r.Price/r.High-1)*100, 3)
			}
			if r.Mom != nil {
				row["pastPrice"], row["momentumPct"], row["avg30"] = r.Past, *r.Mom, r.Avg30
			}
			if r.Dev != nil {
				row["avg30DeviationPct"] = *r.Dev
			}
			if r.Rank > 0 {
				row["rank"] = r.Rank
			}
			if r.Index != nil {
				row["indexChangePct"] = *r.Index
			}
			if r.Idx15 != nil {
				row["index15mPct"] = *r.Idx15
			}
			if len(r.Ind) > 0 {
				row["indicatorAgeSec"], row["indicators"] = r.IndAge, r.Ind
			}
			rows = append(rows, row)
		}
	}
	out := map[string]any{"date": date, "total": total, "returned": len(rows), "offset": offset, "countsByState": counts, "rows": rows,
		"availableDates": s.store.candLogDays(), "states": candStates,
		"note": "엔진이 매 분 후보 종목마다 남긴 관측입니다. state는 그 분에 신호가 나오지 않은 첫 번째 사유이고 eligible은 신호 조건을 충족한 종목입니다(rank 1이 그 분의 신호 후보). 실제 신호와 처리 결과는 signals에서 같은 시각·종목으로 찾습니다. quoteTime은 거래소 시세 시각이고 staleQuote가 true면 장 시작 전 값이거나 2분 넘게 묵은 시세라 엔진의 모멘텀 계산에는 쓰이지 않습니다. trend30Pct는 25~35분 전 가격 대비, dayHigh·fromHighPct는 그 시각까지 엔진이 본 장중 최고가와 그 대비 낙폭입니다. momentumPct는 12분 이상 지난 가장 가까운 가격(pastPrice) 대비이며, indicators는 그 시각에 엔진이 이미 갖고 있던 값이라 대부분의 행에는 없습니다. REST는 format=csv로 내려받을 수 있습니다.",
	}
	if next := offset + len(rows); next < total {
		out["nextOffset"] = next
	}
	return out, nil
}

func candidateCSV(result map[string]any) string {
	var b strings.Builder
	b.WriteString(strings.Join(candCSVHead, ",") + "\n")
	rows, _ := result["rows"].([]map[string]any)
	for _, row := range rows {
		ind, _ := row["indicators"].(map[string]float64)
		cells := make([]string, len(candCSVHead))
		for i, key := range candCSVHead {
			v, ok := row[key]
			if !ok {
				if x, has := ind[key]; has {
					v, ok = x, true
				}
			}
			if ok {
				cells[i] = strings.NewReplacer(",", " ", "\n", " ", "\"", "'").Replace(fmt.Sprint(v))
			}
		}
		b.WriteString(strings.Join(cells, ",") + "\n")
	}
	return b.String()
}

// 종목의 가장 최근 관측가와 그 조회 시각(엔진이 매 분 남기는 시세 표본).
func latestQuote(st *State, symbol string) (float64, int64) {
	if pts := st.Snapshots[symbol]; len(pts) > 0 {
		last := pts[len(pts)-1]
		return last[1], int64(last[0])
	}
	return 0, 0
}

// 신호 조회에 최신가와 조회 시각을 붙입니다. 판단 시점에 신호가에서 얼마나 벗어났는지 바로 볼 수 있습니다.
func addLatestPrice(info map[string]any, st *State, symbol string, signalPrice float64, nowUnix int64, stamp func(int64) any) {
	price, at := latestQuote(st, symbol)
	if !positive(price) || at <= 0 {
		return
	}
	info["currentPrice"], info["priceFetchedAt"], info["priceAgeSec"] = price, stamp(at), nowUnix-at
	if positive(signalPrice) {
		info["priceChangePct"] = roundN((price/signalPrice-1)*100, 3)
	}
}
