package main

// 진입 신호 필터와 판단 생략 옵션 (2026-12-23).
//  1. 변동성 하한: 신호 종목의 1분봉 ATR(14)이 하한(%)보다 낮으면 신호를 주문 경로에 올리지 않습니다.
//     익절선까지 갈 만큼 움직이지 않는 종목을 걸러냅니다. 걸러진 신호도 기록해 이후 가격을 추적합니다.
//     ATR을 모르면(장 시작 직후, 지표 조회 실패) 신호를 내지 않고 다음 틱에 다시 확인합니다.
//  2. 당일 실패 차단: 오늘 그 종목의 앞선 매수 신호가 가상 손절(SL)로 끝났으면 그날 다시 신호를 내지 않습니다.
//  4. 하락 중 반등 차단(2026-12-24): 엔진 모멘텀은 최근 12분 남짓의 변화라, 계속 내리던 종목이 잠깐 튀어도 조건을 충족합니다
//     (12-23 AP위성, 12-24 유니온). 30분 전보다 낮거나 분봉 15·30분 변화율이 음수이면 신호를 내지 않습니다.
//  3. 판단 생략: 매수 신호를 모델 판단 없이 바로 주문합니다. 매도 검토와 정기 검토는 그대로 둡니다.

import (
	"fmt"
	"math"
	"sort"
	"time"
)

const (
	defaultMinAtrPct  = 0.5 // 1분봉 ATR(14) 하한(%)
	entryFilterProbes = 3   // 한 틱에 지표를 확인할 신호 후보 수(모멘텀 상위부터)
	filteredDecision  = "filtered"
)

// 신호 종목의 1분봉 ATR 하한(%). 0이면 끔.
func (t TradingSettings) minAtrPct() float64 {
	if t.MinAtrPct == nil {
		return defaultMinAtrPct
	}
	return *t.MinAtrPct
}

// 매수 신호가 모델 판단을 기다리는지.
func (t TradingSettings) reviewBuys() bool { return t.RequireMuse && !t.SkipBuyReview }

// ATR이 하한보다 낮은지. ATR을 모르는 경우는 screenSignals가 따로 보류합니다.
func lowVolatility(t TradingSettings, q *Indicators) (float64, bool) {
	min := t.minAtrPct()
	if min <= 0 || q == nil {
		return 0, false
	}
	atr, ok := q.Values["atr_pct"]
	return atr, ok && positive(atr) && atr < min
}

// 오늘 가상 손절로 끝난 매수 신호가 있는 종목. 승인 여부와 무관하게 신호 기록의 결과를 봅니다.
func failedSignals(signals []*SignalRecord, today string) map[string]bool {
	out := map[string]bool{}
	for _, sig := range signals {
		if sig != nil && sig.Side == "BUY" && sig.Date == today && sig.Outcome == "SL" {
			out[sig.Symbol] = true
		}
	}
	return out
}

// 같은 안내를 하루에 한 번만 로그에 남깁니다(재시작하면 한 번 더 남습니다).
func (e *engine) noteOnce(key, msg string) {
	if _, seen := e.noted.LoadOrStore(key, true); !seen {
		e.log(msg)
	}
}

// 진입 직전 거래량 확인과 변동성 연동 손절 폭 결정(protect.go). 지표가 없으면 건너뜁니다.
// 승인 후 진입과 판단 없는 진입이 함께 씁니다. 진입하면 안 되면 사유와 false를 돌려줍니다.
func (e *engine) prepareEntry(st *State, set TradingSettings, symbol string, q *Indicators, nowUnix int64) (string, bool) {
	if rv, low := lowRelVolume(set, q); low {
		e.blockLog(st, fmt.Sprintf("진입 보류: %s 최근 5분 거래량이 평소의 %.2f배로 하한 %.2g배에 못 미칩니다", e.label(symbol), rv, set.minRelVolume()))
		st.Cooldown[symbol] = nowUnix + 600
		return "거래량 부족으로 진입 보류", false
	}
	delete(st.StopPlan, symbol)
	if w := set.atrStopPct(q); w > 0 {
		if st.StopPlan == nil {
			st.StopPlan = map[string]float64{}
		}
		st.StopPlan[symbol] = w
		e.log(fmt.Sprintf("변동성 연동 손절: %s 1분 ATR %.2f%% × %.2g → 손절 폭 %.2f%% (범위 %.2g%%~%.2g%%)",
			e.label(symbol), q.Values["atr_pct"], set.StopAtrMult, w, set.stopLossMinPct(), -set.stopLossRate()*100))
	}
	return "", true
}

// 엔진 시세 표본 기준 30분 추세: 25~35분 전 가격 대비 등락률(비율).
// 장 초반이라 그만큼 오래된 표본이 없으면 12분 이상 지난 가장 오래된 표본(대개 시가 부근)과 비교합니다.
func trendChange(points [][2]float64, price float64, now int64) (float64, bool) {
	var ref float64
	for _, pt := range points {
		if ts := int64(pt[0]); ts >= now-2100 && ts <= now-1500 && positive(pt[1]) {
			ref = pt[1]
			break
		}
	}
	if !positive(ref) && len(points) > 0 && int64(points[0][0]) <= now-720 && int64(points[0][0]) > now-1500 {
		ref = points[0][1]
	}
	if !positive(ref) || !positive(price) {
		return 0, false
	}
	return (price - ref) / ref, true
}

// 분봉 기준 하락 중 반등인지: 1분봉 15분 또는 30분 변화율이 음수. 값이 없는 구간은 판정하지 않습니다.
func reversing(t TradingSettings, q *Indicators) (string, bool) {
	if t.AllowReversalSignal || q == nil {
		return "", false
	}
	r15, ok15 := q.Values["roc15_pct"]
	r30, ok30 := q.Values["roc30_pct"]
	if !(ok15 && r15 < 0) && !(ok30 && r30 < 0) {
		return "", false
	}
	note := "분봉"
	if ok15 {
		note += fmt.Sprintf(" 15분 %+.2f%%", r15)
	}
	if ok30 {
		note += fmt.Sprintf(" 30분 %+.2f%%", r30)
	}
	return note, true
}

// 한 틱에서 신호 조건을 충족한 종목.
type entrySignal struct {
	id        string
	at        int64
	symbol    string
	price     float64
	momentum  float64
	avg30     float64
	deviation float64
}

// 조건 충족 종목을 모멘텀이 큰 순서로 확인해 신호 종목 하나와 그 지표를 고릅니다.
// 변동성 하한이나 거래량 하한에 못 미치는 종목은 filtered 신호로 기록하고(이후 가격 추적용) 10분 쿨다운을 건 뒤 다음 순위로 넘어갑니다.
// 지표 조회 부담을 줄이려고 한 틱에 상위 entryFilterProbes개까지만 봅니다. 고른 종목이 없으면 nil.
func (e *engine) screenSignals(cfg *Config, st *State, set TradingSettings, found []entrySignal, names map[string]string, mode string, budget float64, now time.Time) (*entrySignal, *Indicators) {
	sort.SliceStable(found, func(i, j int) bool { return found[i].momentum > found[j].momentum })
	sampling := e.quantMu.TryLock()
	if sampling {
		defer e.quantMu.Unlock()
	}
	nowUnix, today := now.Unix(), now.Format("2006-01-02")
	for i := range found {
		if i >= entryFilterProbes {
			break
		}
		c := &found[i]
		q := e.store.latestIndicators(c.symbol, time.Now().Unix())
		if sampling && (q == nil || time.Now().Unix()-q.At >= 45 || c.at > 0 && q.Bar != c.at/60*60-60) {
			if fresh := e.sample(cfg, c.symbol); fresh != nil {
				q = fresh
			}
		}
		// 거래량 하한도 신호 시점에 봅니다. 승인 뒤에야 막으면 모델 판단만 쓰고 진입하지 못합니다(2026-12-24 기아).
		var status string
		if set.minAtrPct() > 0 && (q == nil || !positive(q.Values["atr_pct"])) {
			if c.id != "" {
				e.filteredBuy(st, set, *c, q, names[c.symbol], mode, "ATR 확인 불가")
			}
			// ATR을 모르면 하한을 확인할 수 없으므로 이번 틱에는 신호를 내지 않고 다음 틱에 다시 봅니다.
			// 장 시작 직후(1분봉 14개 미만)이거나 중간에 거래 없는 분이 있었거나 지표 조회에 실패한 경우입니다.
			e.blockLog(st, fmt.Sprintf("진입 신호 보류: %s 1분 ATR을 확인하지 못해 변동성 하한을 판정할 수 없습니다(다음 틱에 재확인)", e.label(c.symbol)))
			continue
		}
		if atr, low := lowVolatility(set, q); low {
			status = fmt.Sprintf("변동성 하한 미달: 1분 ATR %.2f%% < %.2g%%", atr, set.minAtrPct())
		} else if rv, low := lowRelVolume(set, q); low {
			status = fmt.Sprintf("거래량 하한 미달: 최근 5분 거래량 평소의 %.2f배 < %.2g배", rv, set.minRelVolume())
		} else if note, down := reversing(set, q); down {
			status = "하락 중 반등: " + note
		} else {
			return c, q
		}
		id := c.id
		if id == "" {
			id = "dec" + now.Format("060102150405") + randomHex(3)
		} else {
			e.filteredBuy(st, set, *c, q, names[c.symbol], mode, status)
		}
		e.log(fmt.Sprintf("진입 신호 차단: %s 현재가 %s원, 15분 모멘텀 %+.2f%% · %s (10분 뒤 다시 확인)", e.label(c.symbol), fmtNum(c.price), c.momentum*100, status))
		e.recordSignal(&SignalRecord{
			Reason:     fmt.Sprintf("15분 모멘텀 %s · 30분 평균 %s원보다 %.2f%% 높음 · %s", pctString(c.momentum), fmtNum(c.avg30), c.deviation*100, status),
			Indicators: q, Mode: mode, EntryID: id, ID: id, Date: today, Symbol: c.symbol, Name: names[c.symbol], Side: "BUY",
			SignalPrice: c.price, Momentum: c.momentum, Avg30: c.avg30, Avg30Deviation: c.deviation, CreatedAt: nowUnix,
			Outcome: "PENDING", QtyEst: int64(math.Floor(budget * 0.995 / c.price)), FinalDecision: filteredDecision, OrderStatus: status,
		})
		st.Cooldown[c.symbol] = nowUnix + 600
	}
	return nil, nil
}
