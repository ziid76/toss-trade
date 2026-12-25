package main

import (
	"errors"
	"sort"
	"strconv"
	"time"
)

var pathParams = []llmParam{
	{Name: "date", Type: "string", Description: "KST YYYY-MM-DD (기본 오늘)"},
	{Name: "signalId", Type: "string", Description: "매수 신호 ID"},
	{Name: "symbol", Type: "string", Description: "종목 코드"},
	{Name: "mode", Type: "string", Description: "live 또는 paper"},
	{Name: "offset", Type: "integer", Description: "이전 응답 nextOffset"},
	{Name: "limit", Type: "integer", Description: "경로 기본 3개, 최대 10개. 비교 상세 기본 20개, 최대 100개"},
}

type minutePoint struct {
	At      string  `json:"at"`
	Seconds int64   `json:"elapsedSec"`
	Price   float64 `json:"price"`
	Rate    float64 `json:"returnPct"`
}

// Keep actual timestamps in the path API. For replay use the first tick in
// each +/- 20 second window. Never forward-fill across a missing minute.
func minutePath(sig *SignalRecord, raw [][2]float64) ([]minutePoint, map[int]minutePoint) {
	points := make([]minutePoint, 0, len(raw))
	bins := make(map[int]minutePoint)
	if sig.CreatedAt <= 0 || !positive(sig.SignalPrice) || unixText(sig.CreatedAt)[:10] != sig.Date {
		return points, bins
	}
	forceHM := krxDay(time.Unix(sig.CreatedAt, 0)).force().Format("15:04")
	sort.SliceStable(raw, func(i, j int) bool { return raw[i][0] < raw[j][0] })
	for _, q := range raw {
		at := int64(q[0])
		if at <= sig.CreatedAt || at-sig.CreatedAt > 86400 || !positive(q[1]) {
			continue
		}
		stamp := unixText(at)
		if stamp[:10] != sig.Date || stamp[11:16] > forceHM {
			continue
		}
		sec := at - sig.CreatedAt
		p := minutePoint{stamp, sec, q[1], 100 * (q[1]/sig.SignalPrice - 1)}
		points = append(points, p)
		m := int((sec + 20) / 60)
		if m > 0 && sec >= int64(m*60-20) && bins[m].Price == 0 {
			bins[m] = p
		}
	}
	return points, bins
}

type entryReplay struct {
	Entry  int     `json:"entryMinute"`
	Exit   int     `json:"exitMinute"`
	Buy    float64 `json:"buy"`
	Sell   float64 `json:"sell"`
	Reason string  `json:"reason"`
	Net    float64 `json:"netPct"`
}

func replayEntry(b map[int]minutePoint, start, end int, tp, sl float64) entryReplay {
	buy := b[start].Price
	for i := start + 1; i <= end; i++ {
		rate := (b[i].Price - buy) / buy
		reason := "TIME"
		switch {
		case rate >= tp:
			reason = "TP"
		case rate <= sl:
			reason = "SL"
		case i < end:
			continue
		}
		return entryReplay{start, i, buy, b[i].Price, reason, 100 * netOfCosts(rate)}
	}
	panic("empty replay interval")
}

// Only information available by the decision tick may select an entry.
func entryGate(sig *SignalRecord, b map[int]minutePoint, wait int, filter string) string {
	p := b[wait]
	if p.Price <= sig.SignalPrice {
		return "notAboveSignal"
	}
	if p.Price <= b[wait-1].Price || b[wait-1].Price < b[wait-2].Price {
		return "weakTrend"
	}
	if filter == "trend" {
		return ""
	}
	ind := sig.Indicators
	if ind == nil || ind.At < sig.CreatedAt-60 || ind.At > sig.CreatedAt+p.Seconds {
		return "noTimelyIndicators"
	}
	v := ind.Values
	if !positive(v["vwap"]) || !positive(v["ema5"]) {
		return "missingReference"
	}
	if p.Price < v["vwap"] || p.Price < v["ema5"] {
		return "belowReference"
	}
	if filter == "volume" {
		r, ok := v["rvol5"]
		if !ok {
			return "missingVolume"
		}
		if r < 1.2 {
			return "lowVolume"
		}
	}
	return ""
}

type entryStats struct {
	Stale int     `json:"staleExits"`
	N     int     `json:"trades"`
	Wins  int     `json:"wins"`
	Stops int     `json:"stops"`
	Mean  float64 `json:"meanNetPct"`
}

func (s *entryStats) add(r entryReplay) {
	s.N++
	if r.Reason == "STALE" {
		s.Stale++
	}
	if r.Net > 0 {
		s.Wins++
	}
	if r.Reason == "SL" {
		s.Stops++
	}
	s.Mean += (r.Net - s.Mean) / float64(s.N)
}

type entryComparison struct {
	Complete  int            `json:"complete"`
	Excluded  map[string]int `json:"excluded"`
	Skipped   map[string]int `json:"skipped"`
	Base      entryStats     `json:"baseline"`
	Selected  entryStats     `json:"baselineOnSelected"`
	Shadow    entryStats     `json:"shadow"`
	PerSignal *float64       `json:"shadowNetPerSignalPct"`
	Delta     *float64       `json:"deltaPerSignalPp"`
}

func newComparison() *entryComparison {
	return &entryComparison{Excluded: map[string]int{}, Skipped: map[string]int{}}
}
func (c *entryComparison) record(status string, base, shadow entryReplay) {
	if base.Buy == 0 {
		c.Excluded[status]++
		return
	}
	c.Complete++
	c.Base.add(base)
	if shadow.Buy == 0 {
		c.Skipped[status]++
	} else {
		c.Selected.add(base)
		c.Shadow.add(shadow)
	}
	avg := c.Shadow.Mean * float64(c.Shadow.N) / float64(c.Complete)
	delta := avg - c.Base.Mean
	c.PerSignal = &avg
	c.Delta = &delta
}

func replayOption(args map[string]any, key string, def int, allowed ...int) (int, error) {
	if _, ok := args[key]; !ok {
		return def, nil
	}
	v, err := strconv.Atoi(argString(args, key))
	for _, a := range allowed {
		if err == nil && v == a {
			return v, nil
		}
	}
	return 0, errors.New(key + " 값이 올바르지 않습니다")
}

func (s *server) entryAnalysis(args map[string]any, today string, compare bool) (any, error) {
	day, err := argDate(args, "date", today)
	if err != nil {
		return nil, err
	}
	from, to := day, day
	limit := argInt(args, "limit", 3, 10)
	wait, end := 3, 30
	filter := argString(args, "filter")
	if compare {
		limit = argInt(args, "limit", 20, 100)
		if argString(args, "from") != "" || argString(args, "to") != "" {
			if argString(args, "date") != "" {
				return nil, errors.New("date와 기간을 함께 지정할 수 없습니다")
			}
			to, err = argDate(args, "to", today)
			if err != nil {
				return nil, err
			}
			from, err = argDate(args, "from", to)
			if err != nil {
				return nil, err
			}
			a, _ := time.Parse("2006-01-02", from)
			z, _ := time.Parse("2006-01-02", to)
			if from > to || z.Sub(a) >= signalPathKeepDays*24*time.Hour {
				return nil, errors.New("최대 120일 범위로 지정하세요")
			}
		}
		wait, err = replayOption(args, "wait", 3, 3, 5)
		if err != nil {
			return nil, err
		}
		end, err = replayOption(args, "horizon", 30, 10, 15, 30, 60)
		if err != nil {
			return nil, err
		}
		if filter == "" {
			filter = "trend"
		}
		if filter != "trend" && filter != "reference" && filter != "volume" && filter != "adaptive" {
			return nil, errors.New("filter는 trend, reference, volume, adaptive 중 하나입니다")
		}
	}
	offset := argInt(args, "offset", 0, 2000)
	mode, id, symbol := argString(args, "mode"), argString(args, "signalId"), argString(args, "symbol")
	var list, history []*SignalRecord
	for _, x := range s.store.loadSignals() {
		if compare && filter == "adaptive" && x != nil && x.Side == "BUY" && x.Date >= from && x.Date <= to && (mode == "" || x.Mode == mode) {
			history = append(history, x)
		}
		if x == nil || x.Side != "BUY" || x.Date < from || x.Date > to || (mode != "" && x.Mode != mode) || (id != "" && x.ID != id) || (symbol != "" && x.Symbol != symbol) {
			continue
		}
		list = append(list, x)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Date < list[j].Date })
	rows := []map[string]any{}
	out := map[string]any{"from": from, "to": to, "count": len(list), "timezone": "KST", "offset": offset}
	if offset+limit < len(list) {
		out["nextOffset"] = offset + limit
	}
	total := newComparison()
	daily := map[string]*entryComparison{}
	byDecision := map[string]*entryComparison{}
	byScore := map[string]*entryComparison{}
	set := s.store.tradingSettings()
	tp, sl := set.takeProfitRate(), set.stopLossRate()
	var risk map[string]*riskWindow
	if len(history) > 0 {
		sort.SliceStable(history, func(i, j int) bool { return history[i].Date < history[j].Date })
		risk = s.store.riskHistory(history, end, tp, sl)
	}
	var paths signalPaths
	last := ""
	for i, x := range list {
		show := i >= offset && i < offset+limit
		if !compare && !show {
			continue
		}
		if x.Date != last {
			last = x.Date
			paths = s.store.loadPaths(last)
		}
		points, b := minutePath(x, paths[x.ID])
		row := map[string]any{"signalId": x.ID, "symbol": x.Symbol, "mode": x.Mode, "at": unixText(x.CreatedAt), "signalPrice": x.SignalPrice}
		decision := x.FinalDecision
		if decision == "" {
			decision = "unknown"
		}
		row["finalDecision"] = decision
		if x.HasResult {
			row["realizedPnLWon"] = x.ResultPnL
		}
		if show {
			rows = append(rows, row)
		}
		if !compare {
			row["points"] = points
			row["sampleCount"] = len(points)
			returns := map[int]float64{}
			for _, m := range []int{1, 3, 5, 10, 15, 30, 60} {
				if p, ok := b[m]; ok {
					returns[m] = p.Rate
				}
			}
			row["returnsPct"] = returns
			continue
		}
		status := "entered"
		var base, shadow entryReplay
		if len(points) == 0 {
			status = "noPath"
		} else {
			for m := 1; m <= end; m++ {
				if _, ok := b[m]; !ok {
					status = "incomplete"
					row["firstMissingMinute"] = m
					break
				}
			}
		}
		if status == "entered" {
			b[0] = minutePoint{Price: x.SignalPrice}
			base = replayEntry(b, 0, end, tp, sl)
			row["baseline"] = base
			if filter == "adaptive" {
				shadow, status = adaptiveEntry(x, b, wait, end, tp, sl, risk[x.Date+"/"+x.Mode], row)
			} else if reason := entryGate(x, b, wait, filter); reason != "" {
				status = reason
			} else {
				shadow = replayEntry(b, wait+1, end, tp, sl)
				row["shadow"] = shadow
			}
		}
		if g, ok := row["grade"].(entryGrade); ok {
			band := "0-69"
			switch {
			case g.Points == nil || len(g.Points) == 0 || g.Reason == "missingCore":
				band = "unknown"
			case g.Score >= 95:
				band = "95-100"
			case g.Score >= 85:
				band = "85-94"
			case g.Score >= 70:
				band = "70-84"
			}
			if byScore[band] == nil {
				byScore[band] = newComparison()
			}
			byScore[band].record(status, base, shadow)
		}
		row["status"] = status
		if daily[x.Date] == nil {
			daily[x.Date] = newComparison()
		}
		daily[x.Date].record(status, base, shadow)
		total.record(status, base, shadow)
		if byDecision[decision] == nil {
			byDecision[decision] = newComparison()
		}
		byDecision[decision].record(status, base, shadow)
	}
	out["rows"] = rows
	if compare {
		if filter == "adaptive" {
			out["byScore"] = byScore
			out["adaptiveRules"] = "85점 이상, 최근 5건 중 4건 하락 시 95점. 기준전략 연속 2손절 30분 제한·3손절 당일 중단, 동일 종목 2손절 제한. 매수 후 15·30분 정체 시 다음 분 청산. 지표는 신호 시점 기준."
		}
		out["summary"] = total
		out["daily"] = daily
		out["byDecision"] = byDecision
		out["rules"] = map[string]any{"version": "entry-v1", "filter": filter, "wait": wait, "horizon": end, "tpPct": 100 * tp, "slPct": 100 * sl, "costPct": 100 * roundTripCostRate}
		out["note"] = "매수 신호가 기준 대기 0분 vs 관찰 후 다음 분 진입. 현재 TP/SL과 공통 종료시각, 비용 차감. 누락 경로 제외, 미진입은 신호당 0%. 실제 주문·AI·잔고 미반영. trades=0이면 평균 미정."
	} else {
		out["note"] = "신호 이후 관측 현재가. returnsPct는 목표 ±20초 내 첫 표본, 누락 시 생략. 빈 points는 기록 없음."
	}
	return out, nil
}
