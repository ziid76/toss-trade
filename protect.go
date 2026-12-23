package main

// 손절 타이밍 보완 (2026-12-22 거래 검토 반영).
//  1. 수익 보호: 보호선(기본 +1%)까지 오른 포지션은 손절선을 본전(진입가 + 왕복 비용)으로 올립니다.
//     +1.5%까지 올랐다가 손절선(-1.2%)까지 되돌린 현대차 같은 경우를 막기 위한 규칙입니다.
//  2. 변동성 연동 손절: 손절 폭을 1분봉 ATR(14) × 배수로 정합니다. 최소 폭~손절선(%) 사이로 제한하고,
//     폭이 넓은 종목은 수량을 줄여 손절 한 번의 손실 금액이 커지지 않게 합니다(costs.go entryBudgetFor).
//  3. 진입 직전 거래량 확인: 최근 5분 거래량이 평소(직전 5거래일 같은 시각)보다 적으면 진입하지 않습니다.
//  4. 매도 후 추적(selection.go followUp)을 60분과 최고·최저가까지 넓혀 손절이 빨랐는지 집계합니다.

import (
	"fmt"
	"math"
)

const (
	defaultProfitProtectPct = 1.0 // 수익 보호 시작 수익률(%)
	defaultStopLossMinPct   = 0.8 // 변동성 연동 손절의 최소 폭(%)
	defaultMinRelVolume     = 1.0 // 진입 직전 5분 상대 거래량 하한(배)
	// 트레일링 익절 검토는 활성화 때 한 번뿐이라, 그 뒤 크게 올라도(2026-12-22 지니너스 +2.2% → +6.3%)
	// 기준선에 닿을 때까지 아무 검토가 없었습니다. 이만큼(%p) 더 오를 때마다 다시 검토합니다.
	defaultTrailingRecheckPct = 2.0
)

func floatPtr(v float64) *float64 { return &v }

// nil(구버전 설정)은 그대로 두어 기본값을 쓰고, 0 이하는 끄기, 그 밖은 범위 안으로 맞춥니다.
func normalizeOptional(v *float64, min, max float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v
	switch {
	case x <= 0 || math.IsNaN(x):
		x = 0
	case x < min:
		x = min
	case x > max:
		x = max
	}
	return &x
}

func normalizeProtect(t TradingSettings) TradingSettings {
	t.ProfitProtectPct = normalizeOptional(t.ProfitProtectPct, 0.3, 5)
	t.MinRelVolume = normalizeOptional(t.MinRelVolume, 0.2, 5)
	t.MinAtrPct = normalizeOptional(t.MinAtrPct, 0.1, 3)
	t.TrailingRecheckPct = normalizeOptional(t.TrailingRecheckPct, 0.5, 10)
	t.TrailingPartialPct = normalizeOptional(t.TrailingPartialPct, 10, 90)
	t.TrailingRestDropPct = normalizeSellPct(t.TrailingRestDropPct, defaultTrailingRestDropPct, 0.3, 5)
	switch {
	case t.StopAtrMult <= 0 || math.IsNaN(t.StopAtrMult):
		t.StopAtrMult = 0
	case t.StopAtrMult < 1:
		t.StopAtrMult = 1
	case t.StopAtrMult > 10:
		t.StopAtrMult = 10
	}
	t.StopLossMinPct = normalizeSellPct(t.StopLossMinPct, defaultStopLossMinPct, 0.3, 10)
	if t.StopLossMinPct > t.StopLossPct {
		t.StopLossMinPct = t.StopLossPct
	}
	return t
}

// 수익 보호 시작 수익률(비율). 0이면 끔.
func (t TradingSettings) profitProtectRate() float64 {
	if t.ProfitProtectPct == nil {
		return defaultProfitProtectPct / 100
	}
	return *t.ProfitProtectPct / 100
}

// 트레일링 보유 중 익절 검토를 다시 여는 추가 상승 폭(비율). 0이면 끔(활성화 때 한 번만 검토).
func (t TradingSettings) trailingRecheckRate() float64 {
	if t.TrailingRecheckPct == nil {
		return defaultTrailingRecheckPct / 100
	}
	return *t.TrailingRecheckPct / 100
}

// 진입 직전 상대 거래량 하한(배). 0이면 끔.
func (t TradingSettings) minRelVolume() float64 {
	if t.MinRelVolume == nil {
		return defaultMinRelVolume
	}
	return *t.MinRelVolume
}

func (t TradingSettings) stopLossMinPct() float64 {
	return math.Min(pctOr(t.StopLossMinPct, defaultStopLossMinPct), -t.stopLossRate()*100)
}

// 변동성 연동 손절 폭(%). 꺼져 있거나 ATR을 모르면 0(설정의 손절선 사용).
func (t TradingSettings) atrStopPct(q *Indicators) float64 {
	if t.StopAtrMult <= 0 || q == nil {
		return 0
	}
	atr, ok := q.Values["atr_pct"]
	if !ok || !positive(atr) {
		return 0
	}
	return math.Max(t.stopLossMinPct(), math.Min(t.StopAtrMult*atr, -t.stopLossRate()*100))
}

// 최근 5분 상대 거래량이 하한보다 낮은지. 지표가 없으면 막지 않습니다.
func lowRelVolume(t TradingSettings, q *Indicators) (float64, bool) {
	min := t.minRelVolume()
	if min <= 0 || q == nil {
		return 0, false
	}
	rv, ok := q.Values["rvol5"]
	return rv, ok && rv < min
}

// 보호선에 닿은 포지션의 손절선을 본전으로 올립니다. 올린 틱에만 안내 문구를 돌려줍니다.
func protectProfit(pos *Position, set TradingSettings) string {
	trigger := set.profitProtectRate()
	if trigger <= 0 || pos.Protected || pos.PartialSold || pos.EntryPrice <= 0 || pos.HighPrice < pos.EntryPrice*(1+trigger) {
		return ""
	}
	pos.Protected = true
	if stop := pos.EntryPrice * (1 + roundTripCostRate); stop > pos.StopPrice {
		pos.StopPrice = stop
	}
	return fmt.Sprintf("수익 보호 시작: %s 최고가 %s원(%+.2f%%)이 보호선 %+.1f%%에 닿아 손절선을 본전 %s원(진입가 + 왕복 비용)으로 올립니다",
		pos.Symbol, fmtNum(pos.HighPrice), (pos.HighPrice/pos.EntryPrice-1)*100, trigger*100, fmtNum(pos.StopPrice))
}

// 매도 뒤 가격 추적을 API용으로 정리합니다. 추적 값이 없으면 nil.
func afterExitJSON(t *TradeRecord) map[string]any {
	f := t.Follow
	if t.Status != "CLOSED" || f == nil || !positive(f.Base) {
		return nil
	}
	m := map[string]any{"basePrice": f.Base}
	for i, key := range []string{"pct5m", "pct15m", "pct30m", "pct60m"} {
		if positive(f.Prices[i]) {
			m[key] = (f.Prices[i]/f.Base - 1) * 100
		}
	}
	if positive(f.High) && positive(f.Low) {
		m["maxUpPct"], m["maxDownPct"] = (f.High/f.Base-1)*100, (f.Low/f.Base-1)*100
		m["recoveredEntry"] = f.High >= t.BuyPrice
	}
	if len(m) == 1 {
		return nil
	}
	return m
}

// 손절 건의 매도 후 흐름 집계: 손절이 빨랐는지(진입가 위로 반등), 옳았는지(더 하락)를 봅니다.
func stopLossFollowUp(closed []*TradeRecord) map[string]any {
	var n, recovered, lower30 int
	var up, down totals
	var at [4]totals
	for _, t := range closed {
		f := t.Follow
		if !isStopLossReason(t.SellReason) || f == nil || !positive(f.Base) || !positive(f.High) || !positive(f.Low) {
			continue
		}
		n++
		if f.High >= t.BuyPrice {
			recovered++
		}
		up.add(f.High/f.Base - 1)
		down.add(f.Low/f.Base - 1)
		for i, p := range f.Prices {
			if positive(p) {
				at[i].add(p/f.Base - 1)
			}
		}
		if positive(f.Prices[2]) && f.Prices[2] < f.Base {
			lower30++
		}
	}
	avg := func(t totals) any {
		if t.n == 0 {
			return nil
		}
		return t.sum / float64(t.n) * 100
	}
	return map[string]any{
		"stopLossExits": n, "recoveredAboveEntry": recovered, "lowerAfter30m": lower30,
		"avgMaxUpPct": avg(up), "avgMaxDownPct": avg(down),
		"avgPct5m": avg(at[0]), "avgPct15m": avg(at[1]), "avgPct30m": avg(at[2]), "avgPct60m": avg(at[3]),
		"note": "손절·본전 손절 뒤 60분(당일 장중) 추적이 있는 거래만 셉니다. 변화율은 매도가 대비. recoveredAboveEntry가 많으면 손절이 빨랐던 것이고, lowerAfter30m이 많으면 손절이 옳았던 것입니다. 2026-12-22 이전 거래는 30분까지만 추적됐고 최고·최저가가 없어 빠집니다.",
	}
}
