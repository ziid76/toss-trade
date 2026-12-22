package main

// 매수 신호 품질 검증 (2026-12-22 신호 검증 반영).
//
// 74건 검증에서 신호 뒤 최대 상승 중앙값이 +0.39%, 최대 하락 중앙값이 -1.23%였고, GPT가 승인한 신호와
// 거절한 신호의 결과가 같았습니다. 신호 조건을 바꾸기 전에 근거를 쌓기 위해 두 가지를 둡니다.
//  1. 강화 조건 모의 판정: 시장 대비 강도(rs15_pp)와 VWAP 위 여부를 신호마다 판정해 기록만 합니다.
//     진입에는 영향을 주지 않습니다. 충분히 쌓이면 진입 조건에 넣을지 결정합니다.
//  2. 신호 품질 리포트(API·MCP signal_quality): 신호 뒤 1분 가격 경로(paths-날짜.json)로 5·15·30·60분 뒤와
//     장 마감 수익률, ±1% 중 먼저 닿은 쪽을 손절·익절 설정과 무관한 같은 잣대로 계산하고,
//     지표 구간별·승인/거절별·강화 조건별로 집계합니다.

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"
)

const (
	strictMinRS15   = 0.6 // 시장 대비 15분 상대 강도 하한(%p)
	strictMinVsVWAP = 0.0 // VWAP 대비 하한(%)
	qualityHitPct   = 1.0 // 먼저 닿은 쪽을 보는 대칭 기준(±%)
)

var qualityHorizons = []int{5, 15, 30, 60}

// 강화 조건 판정: pass(모두 충족) | fail(하나라도 미달) | unknown(미달은 없지만 지표 누락).
func strictVerdict(q *Indicators, minRS15, minVWAP float64) (string, string) {
	var fails, missing []string
	check := func(key, label string, min float64, unit string) {
		v, ok := 0.0, false
		if q != nil {
			v, ok = q.Values[key]
		}
		switch {
		case !ok:
			missing = append(missing, label+" 없음")
		case v < min:
			fails = append(fails, fmt.Sprintf("%s %+.2f%s < %+.2f%s", label, v, unit, min, unit))
		}
	}
	check("rs15_pp", "시장 대비 강도", minRS15, "%p")
	check("vs_vwap_pct", "VWAP 대비", minVWAP, "%")
	switch {
	case len(fails) > 0:
		return "fail", joinNotes(append(fails, missing...))
	case len(missing) > 0:
		return "unknown", joinNotes(missing)
	}
	return "pass", ""
}

func joinNotes(xs []string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += ", "
		}
		out += x
	}
	return out
}

// 신호 하나의 사후 경로 지표(비율이 아니라 % 값).
type signalForward struct {
	At        map[int]float64 // 분 → 수익률
	Close     *float64        // 경로 마지막(장 마감 청산 시각까지)
	MFE60     *float64
	MAE60     *float64
	MFE, MAE  *float64 // 장 마감까지
	FirstHit  string   // up | down | none
	PathCount int
}

func forwardOf(sig *SignalRecord, path [][2]float64) signalForward {
	f := signalForward{At: map[int]float64{}}
	base := sig.SignalPrice
	if base <= 0 || len(path) == 0 {
		return f
	}
	f.PathCount = len(path)
	start := float64(sig.CreatedAt)
	var hi, lo, hi60, lo60 float64
	seen60 := false
	for _, p := range path {
		if p[0] < start || p[1] <= 0 {
			continue
		}
		r := (p[1]/base - 1) * 100
		hi, lo = math.Max(hi, r), math.Min(lo, r)
		if p[0] <= start+3600 {
			hi60, lo60, seen60 = math.Max(hi60, r), math.Min(lo60, r), true
		}
		if f.FirstHit == "" {
			switch {
			case r >= qualityHitPct:
				f.FirstHit = "up"
			case r <= -qualityHitPct:
				f.FirstHit = "down"
			}
		}
		for _, h := range qualityHorizons {
			target := start + float64(h*60)
			// 엔진이 멈췄던 구간을 건너뛰지 않도록 목표 시각 뒤 3분 안의 표본만 씁니다.
			if _, done := f.At[h]; !done && p[0] >= target && p[0] <= target+180 {
				f.At[h] = r
			}
		}
		last := r
		f.Close = &last
	}
	if f.Close == nil {
		return f
	}
	if f.FirstHit == "" {
		f.FirstHit = "none"
	}
	f.MFE, f.MAE = &hi, &lo
	if seen60 {
		f.MFE60, f.MAE60 = &hi60, &lo60
	}
	return f
}

// 집계 한 묶음.
type qualityGroup struct {
	n                  int
	ret                map[string][]float64
	up, down, none     int
	mfe60, mae60       []float64
	approved, rejected int
}

func newQualityGroup() *qualityGroup { return &qualityGroup{ret: map[string][]float64{}} }

func (g *qualityGroup) add(sig *SignalRecord, f signalForward) {
	g.n++
	switch sig.FinalDecision {
	case "approve":
		g.approved++
	case "reject":
		g.rejected++
	}
	for _, h := range qualityHorizons {
		if v, ok := f.At[h]; ok {
			key := strconv.Itoa(h) + "m"
			g.ret[key] = append(g.ret[key], v)
		}
	}
	if f.Close != nil {
		g.ret["close"] = append(g.ret["close"], *f.Close)
	}
	switch f.FirstHit {
	case "up":
		g.up++
	case "down":
		g.down++
	case "none":
		g.none++
	}
	if f.MFE60 != nil {
		g.mfe60 = append(g.mfe60, *f.MFE60)
		g.mae60 = append(g.mae60, *f.MAE60)
	}
}

func median(xs []float64) any {
	if len(xs) == 0 {
		return nil
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return round2(s[len(s)/2])
	}
	return round2((s[len(s)/2-1] + s[len(s)/2]) / 2)
}

func round2(x float64) float64 { return math.Round(x*100) / 100 }

func (g *qualityGroup) json() map[string]any {
	out := map[string]any{"signals": g.n, "approved": g.approved, "rejected": g.rejected}
	for _, key := range []string{"5m", "15m", "30m", "60m", "close"} {
		xs := g.ret[key]
		if len(xs) == 0 {
			continue
		}
		sum, wins := 0.0, 0
		for _, x := range xs {
			sum += x
			if x > 0 {
				wins++
			}
		}
		out["ret"+key] = map[string]any{"n": len(xs), "avgPct": round2(sum / float64(len(xs))), "medianPct": median(xs),
			"positivePct": round2(float64(wins) / float64(len(xs)) * 100)}
	}
	if hits := g.up + g.down; hits > 0 {
		out["firstHit"] = map[string]any{"up": g.up, "down": g.down, "none": g.none, "upSharePct": round2(float64(g.up) / float64(hits) * 100)}
	}
	if len(g.mfe60) > 0 {
		out["medianMfe60Pct"], out["medianMae60Pct"] = median(g.mfe60), median(g.mae60)
	}
	return out
}

type qualityBucket struct {
	label  string
	lo, hi float64
}

// 지표 값으로 구간 이름을 고릅니다. 값이 없으면 "없음".
func bucketOf(v float64, ok bool, buckets []qualityBucket) string {
	if !ok {
		return "없음"
	}
	for _, b := range buckets {
		if v >= b.lo && v < b.hi {
			return b.label
		}
	}
	return "범위 밖"
}

var qualityDims = []struct {
	name, key string
	buckets   []qualityBucket
}{
	{"momentum15mPct", "", []qualityBucket{{"<0.5", -99, 0.5}, {"0.5~0.7", 0.5, 0.7}, {"0.7~1.0", 0.7, 1.0}, {"1.0~1.5", 1.0, 1.5}, {">=1.5", 1.5, 99}}},
	{"avg30DeviationPct", "", []qualityBucket{{"<0.2", -99, 0.2}, {"0.2~0.4", 0.2, 0.4}, {"0.4~0.7", 0.4, 0.7}, {">=0.7", 0.7, 99}}},
	{"rvol5", "rvol5", []qualityBucket{{"<0.6", -99, 0.6}, {"0.6~1.0", 0.6, 1.0}, {"1.0~2.0", 1.0, 2.0}, {">=2.0", 2.0, 1e9}}},
	{"rs15pp", "rs15_pp", []qualityBucket{{"<0.2", -99, 0.2}, {"0.2~0.6", 0.2, 0.6}, {">=0.6", 0.6, 99}}},
	{"vsVwapPct", "vs_vwap_pct", []qualityBucket{{"<0", -99, 0}, {"0~0.5", 0, 0.5}, {">=0.5", 0.5, 99}}},
	{"emaGapPct", "ema_gap_pct", []qualityBucket{{"<0.1", -99, 0.1}, {"0.1~0.3", 0.1, 0.3}, {">=0.3", 0.3, 99}}},
	{"roc5Pct", "roc5_pct", []qualityBucket{{"<0.2", -99, 0.2}, {"0.2~0.5", 0.2, 0.5}, {">=0.5", 0.5, 99}}},
	{"timeOfDay", "", []qualityBucket{{"09:00~09:45", 900, 945}, {"09:45~11:00", 945, 1100}, {"11:00~13:00", 1100, 1300}, {"13:00~15:30", 1300, 1530}}},
}

func dimValue(sig *SignalRecord, name, key string) (float64, bool) {
	switch name {
	case "momentum15mPct":
		return sig.Momentum * 100, true
	case "avg30DeviationPct":
		return sig.Avg30Deviation * 100, true
	case "timeOfDay":
		t := time.Unix(sig.CreatedAt, 0).In(kst)
		return float64(t.Hour()*100 + t.Minute()), true
	}
	if sig.Indicators == nil {
		return 0, false
	}
	v, ok := sig.Indicators.Values[key]
	return v, ok
}

// 신호 품질 리포트. minRS15·minVWAP는 강화 조건 모의 판정 기준(생략하면 기본값).
func (s *store) signalQuality(from, to, mode string, minRS15, minVWAP float64, withRows bool) map[string]any {
	paths := map[string]signalPaths{}
	all := newQualityGroup()
	groups := map[string]map[string]*qualityGroup{}
	put := func(dim, label string, sig *SignalRecord, f signalForward) {
		if groups[dim] == nil {
			groups[dim] = map[string]*qualityGroup{}
		}
		g := groups[dim][label]
		if g == nil {
			g = newQualityGroup()
			groups[dim][label] = g
		}
		g.add(sig, f)
	}
	rows := []map[string]any{}
	noPath := 0
	for _, sig := range s.loadSignals() {
		if sig == nil || sig.Side != "BUY" || sig.Date < from || sig.Date > to || sig.SignalPrice <= 0 || mode != "" && sig.Mode != mode {
			continue
		}
		if _, ok := paths[sig.Date]; !ok {
			paths[sig.Date] = s.loadPaths(sig.Date)
		}
		f := forwardOf(sig, paths[sig.Date][sig.ID])
		if f.Close == nil {
			noPath++
			continue
		}
		all.add(sig, f)
		decision := sig.FinalDecision
		if decision == "" {
			decision = "미결정"
		}
		put("decision", decision, sig, f)
		put("date", sig.Date, sig, f)
		strict, note := strictVerdict(sig.Indicators, minRS15, minVWAP)
		put("strictFilter", strict, sig, f)
		for _, d := range qualityDims {
			v, ok := dimValue(sig, d.name, d.key)
			put(d.name, bucketOf(v, ok, d.buckets), sig, f)
		}
		if withRows && len(rows) < 500 {
			row := map[string]any{"id": sig.ID, "date": sig.Date, "time": unixText(sig.CreatedAt), "symbol": sig.Symbol, "name": sig.Name,
				"finalDecision": sig.FinalDecision, "momentumPct": round2(sig.Momentum * 100), "strict": strict, "strictNote": note,
				"firstHit": f.FirstHit, "closePct": round2(*f.Close)}
			for _, h := range qualityHorizons {
				if v, ok := f.At[h]; ok {
					row["ret"+strconv.Itoa(h)+"mPct"] = round2(v)
				}
			}
			if f.MFE60 != nil {
				row["mfe60Pct"], row["mae60Pct"] = round2(*f.MFE60), round2(*f.MAE60)
			}
			rows = append(rows, row)
		}
	}
	byDim := map[string]any{}
	for dim, gs := range groups {
		m := map[string]any{}
		for label, g := range gs {
			m[label] = g.json()
		}
		byDim[dim] = m
	}
	out := map[string]any{
		"from": from, "to": to, "modeFilter": mode, "all": all.json(), "groups": byDim, "signalsWithoutPath": noPath,
		"strictFilter": map[string]any{"minRs15pp": minRS15, "minVsVwapPct": minVWAP,
			"note": "강화 조건 모의 판정입니다. 진입에는 쓰지 않습니다. pass는 두 조건 모두 충족, fail은 하나라도 미달, unknown은 지표가 없어 판정하지 못한 신호입니다."},
		"roundTripCostPct": round2(roundTripCostRate * 100),
		"guide": []string{
			"모든 수익률은 신호가에 샀다고 가정한 비용 전 값(%)입니다. 실제로 남는 몫은 roundTripCostPct만큼 낮습니다.",
			"retNm은 신호 N분 뒤(목표 시각 뒤 3분 안의 1분 표본) 수익률, retclose는 장 마감 청산 시각까지의 마지막 표본입니다. positivePct는 플러스인 비율입니다.",
			fmt.Sprintf("firstHit은 +%.0f%%와 -%.0f%% 중 먼저 닿은 쪽입니다. 무작위라면 upSharePct가 50%% 안팎이고, 이보다 낮으면 신호가 단기 고점에서 나오고 있다는 뜻입니다.", qualityHitPct, qualityHitPct),
			"손절·익절 설정이 바뀌어도 같은 잣대로 비교할 수 있도록 설정과 무관하게 계산합니다. 1분 간격 표본이라 분 사이의 고가·저가는 빠집니다.",
			"groups의 구간별 표본이 20건 미만이면 우연일 가능성이 큽니다. 여러 구간을 비교하면 우연히 좋아 보이는 구간이 생기므로, 조건을 바꾸기 전에 다른 기간에서도 같은 방향인지 확인하세요.",
		},
	}
	if withRows {
		out["rows"] = rows
	}
	return out
}
