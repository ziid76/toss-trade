package main

// 진입 규칙 (2026-12-17 재점검 반영).
// 1) 손절 후 재진입 제한: 손절(본전 손절 포함) 청산 종목은 쿨다운을 길게 두고,
//    같은 종목 당일 재진입은 손절 후 정해진 횟수까지만 허용합니다.
//    예) 기본값(쿨다운 60분, 재진입 1회): 첫 손절 후 60분 뒤 1회 재진입 가능,
//    두 번째 손절 후에는 그날 재진입 금지. 익절·트레일링 청산은 기존 10분 쿨다운 유지.
// 2) 30분 평균 이격 상한은 기본 1%. 개장 초 조건부 예외는 openingExtension 참조.
//    고점 추격 진입(평균 회귀 한 번에 손절선 도달)을 막기 위한 규칙입니다.
// 두 값 모두 어드민에서 조정 가능하며 기본값은 아래 상수입니다.

import (
	"fmt"
	"strings"
	"time"
	br "toss-aws-server/buyreview"
)

const (
	defaultStopLossCooldownMin  = 60  // 손절 후 쿨다운(분)
	defaultStopLossReentryLimit = 1   // 손절 후 당일 재진입 허용 횟수
	defaultAvg30DeviationCapPct = 1.0 // 30분 평균 이격 상한(%)
)

func intPtr(v int) *int { return &v }

// 구버전 설정(nil)이면 기본값, 범위를 벗어나면 경계값으로 정규화합니다.
func normalizeEntryInt(v *int, def, min, max int) *int {
	if v == nil {
		return intPtr(def)
	}
	n := *v
	if n < min {
		n = min
	}
	if n > max {
		n = max
	}
	return intPtr(n)
}

func (t TradingSettings) stopLossCooldownMin() int {
	if t.StopLossCooldownMin == nil {
		return defaultStopLossCooldownMin
	}
	return *t.StopLossCooldownMin
}

func (t TradingSettings) stopLossReentryLimit() int {
	if t.StopLossReentryLimit == nil {
		return defaultStopLossReentryLimit
	}
	return *t.StopLossReentryLimit
}

// 이격 상한을 비율로 반환합니다(1.0% → 0.01).
func (t TradingSettings) avg30DeviationCap() float64 {
	pct := t.Avg30DeviationCapPct
	if pct <= 0 {
		pct = defaultAvg30DeviationCapPct
	}
	return pct / 100
}

// 손절 계열 청산인지 판정합니다. 모의 접미사("손절 (모의)")도 포함합니다.
func isStopLossReason(reason string) bool {
	return strings.HasPrefix(reason, "손절") || strings.HasPrefix(reason, "본전 손절")
}

// 손절 전량 청산 시 호출: 손절 횟수를 세고 쿨다운을 설정값으로 연장합니다.
func applyStopLossReentryRule(st *State, symbol string, set TradingSettings, nowUnix int64, logf func(string), label string) {
	if st.StopLossCount == nil {
		st.StopLossCount = map[string]int{}
	}
	st.StopLossCount[symbol]++
	count := st.StopLossCount[symbol]
	coolMin := set.stopLossCooldownMin()
	if until := nowUnix + int64(coolMin)*60; until > st.Cooldown[symbol] {
		st.Cooldown[symbol] = until
	}
	if count > set.stopLossReentryLimit() {
		logf(fmt.Sprintf("손절 후 재진입 제한: %s 오늘 %d번째 손절로 당일 재진입을 금지합니다(재진입 허용 %d회 초과)",
			label, count, set.stopLossReentryLimit()))
	} else {
		logf(fmt.Sprintf("손절 후 재진입 제한: %s 오늘 %d번째 손절, %d분 쿨다운 후 재진입 1회까지 허용합니다",
			label, count, coolMin))
	}
}

// 오늘 손절 횟수가 재진입 허용 횟수를 초과했으면 신호를 막습니다.
func stopLossReentryBlocked(st *State, symbol string, set TradingSettings) bool {
	return st.StopLossCount[symbol] > set.stopLossReentryLimit()
}

const openingDevCap = 0.015

// Only the historical 1% setting is eligible. Explicit custom limits stay fixed.
func (t TradingSettings) openingEnabled() bool {
	return t.reviewBuys() && !t.DisableOpeningExtension && t.avg30DeviationCap() == defaultAvg30DeviationCapPct/100
}

func (t TradingSettings) openingExtension(at int64, dev float64) bool {
	if !t.openingEnabled() || !(dev > t.avg30DeviationCap() && dev <= openingDevCap) {
		return false
	}
	now := time.Unix(at, 0).In(kst)
	day := krxDay(now)
	elapsed := now.Sub(day.open)
	return day.active(now) && elapsed >= br.MinSessionBars*time.Minute && elapsed < time.Hour
}

func openingStrength(rv, roc5, roc15 float64, set TradingSettings) bool {
	return rv >= max(1.0, set.minRelVolume()) && roc5 > 0 && roc15 > 0
}

func openingIndicators(q *Indicators, now int64, set TradingSettings) bool {
	return q != nil && q.Bar == now/60*60-60 && openingStrength(q.Values["rvol5"], q.Values["roc5_pct"], q.Values["roc15_pct"], set)
}

func openingDispatchOK(set TradingSettings, p PendingDecision, pair br.Pair, price float64, now int64) bool {
	if !p.OpeningExtension && !pair.Data.Signal.OpeningExtension {
		return true
	}
	if !p.OpeningExtension || !pair.Data.Signal.OpeningExtension || !positive(p.Avg30) || !positive(price) || !set.openingExtension(p.CreatedAt, p.Avg30Deviation) || !set.openingExtension(now, p.Avg30Deviation) || len(pair.Votes) != 3 {
		return false
	}
	for _, vote := range pair.Votes {
		if vote.Action != br.Buy {
			return false
		}
	}
	return (price-p.Avg30)/p.Avg30 <= openingDevCap && openingStrength(pair.Data.Signal.RVOL, pair.Data.ROC[5], pair.Data.ROC[15], set)
}
