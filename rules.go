package main

// 관리 화면에서 조정하는 손절·익절 기준과 진입 신호 조건.
// 값이 비어 있으면(구버전 설정 포함) 아래 기본값을 쓰고, 범위를 벗어나면 경계값으로 맞춥니다.

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

const (
	defaultDailyLossLimit   = 30000 // 하루 손실 한도 기본값(원). 상한은 hardDailyLossLimit
	defaultStopLossPct      = 1.2   // 손절선(%)
	defaultTakeProfitPct    = 2.0   // 익절선(%)
	defaultMomentumMinPct   = 0.3   // 15분 모멘텀 하한(%)
	defaultMomentumMaxPct   = 3.0   // 15분 모멘텀 상한(%)
	defaultApprovalDriftPct = 1.5   // 승인 후 진입 직전 허용 가격 이탈(%)
	defaultIndexCrashPct    = 2.0   // 지수 급락 기준(전일 대비 하락 %, 양수로 입력)
	defaultIndexRecoveryPP  = 0.3   // 급락 구간에서 진입을 허용하는 저점 대비 회복(%p)
	minStopRate             = 0.002 // 손절 금액 기준이 만드는 손절선의 최소 폭(0.2%)
)

var hmRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// 시각(HH:MM)을 [min, max] 안으로 맞춥니다. 형식이 틀리면 기본값.
func normalizeHM(v, def, min, max string) string {
	if !hmRe.MatchString(v) {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func normalizeRules(t TradingSettings) TradingSettings {
	t.StopLossPct = normalizeSellPct(t.StopLossPct, defaultStopLossPct, 0.3, 10)
	t.TakeProfitPct = normalizeSellPct(t.TakeProfitPct, defaultTakeProfitPct, 0.3, 20)
	if t.StopLossAmount < 0 {
		t.StopLossAmount = 0
	}
	if t.StopLossAmount > hardDailyLossLimit {
		t.StopLossAmount = hardDailyLossLimit
	}
	t.MomentumMinPct = normalizeSellPct(t.MomentumMinPct, defaultMomentumMinPct, 0.05, 5)
	t.MomentumMaxPct = normalizeSellPct(t.MomentumMaxPct, defaultMomentumMaxPct, 0.5, 30)
	if t.MomentumMaxPct <= t.MomentumMinPct {
		t.MomentumMaxPct = t.MomentumMinPct + 0.5
	}
	t.ApprovalDriftPct = normalizeSellPct(t.ApprovalDriftPct, defaultApprovalDriftPct, 0.3, 5)
	t.IndexCrashPct = normalizeSellPct(t.IndexCrashPct, defaultIndexCrashPct, 0.5, 10)
	t.IndexRecoveryPP = normalizeSellPct(t.IndexRecoveryPP, defaultIndexRecoveryPP, 0.05, 3)
	t = normalizeProtect(t)
	// 신규 신호는 09:00~15:00 사이에서만 만들 수 있습니다(15:15 강제 청산 전 여유).
	t.EntryStart = normalizeHM(t.EntryStart, entryStart, "09:00", "14:55")
	t.EntryEnd = normalizeHM(t.EntryEnd, entryEnd, "09:05", "15:00")
	if t.EntryEnd <= t.EntryStart {
		t.EntryStart, t.EntryEnd = entryStart, entryEnd
	}
	return t
}

func pctOr(v, def float64) float64 {
	if v <= 0 {
		return def
	}
	return v
}

// 손절선(음수 비율, 예: -0.012).
func (t TradingSettings) stopLossRate() float64 {
	return -pctOr(t.StopLossPct, defaultStopLossPct) / 100
}

// 익절선(비율, 예: 0.02).
func (t TradingSettings) takeProfitRate() float64 {
	return pctOr(t.TakeProfitPct, defaultTakeProfitPct) / 100
}

// 포지션에 실제로 적용되는 손절선. 손절 금액(원)을 설정했으면 그 금액에 해당하는 비율과
// 손절선(%) 중 먼저 닿는 쪽(0에 가까운 쪽)을 씁니다.
func (t TradingSettings) stopRateFor(pos *Position) float64 {
	rate := t.stopLossRate()
	// 진입 때 변동성으로 정한 폭이 있으면 그 폭을 씁니다. 설정의 손절선보다 넓어지지는 않습니다.
	if pos != nil && pos.StopPct > 0 && t.StopAtrMult > 0 && -pos.StopPct/100 > rate {
		rate = -pos.StopPct / 100
	}
	if t.StopLossAmount > 0 && pos != nil && pos.Qty > 0 && pos.EntryPrice > 0 {
		byAmount := -float64(t.StopLossAmount) / (pos.EntryPrice * float64(pos.Qty))
		if byAmount > -minStopRate {
			byAmount = -minStopRate
		}
		if byAmount > rate {
			rate = byAmount
		}
	}
	return rate
}

func (t TradingSettings) momentumMin() float64 {
	return pctOr(t.MomentumMinPct, defaultMomentumMinPct) / 100
}
func (t TradingSettings) momentumMax() float64 {
	return pctOr(t.MomentumMaxPct, defaultMomentumMaxPct) / 100
}
func (t TradingSettings) approvalDrift() float64 {
	return pctOr(t.ApprovalDriftPct, defaultApprovalDriftPct) / 100
}

// 지수 급락 기준(전일 대비 %, 음수).
func (t TradingSettings) indexCrashRate() float64 {
	return -pctOr(t.IndexCrashPct, defaultIndexCrashPct)
}
func (t TradingSettings) indexRecoveryMin() float64 {
	return pctOr(t.IndexRecoveryPP, defaultIndexRecoveryPP)
}
func (t TradingSettings) entryStartHM() string {
	if !hmRe.MatchString(t.EntryStart) {
		return entryStart
	}
	return t.EntryStart
}
func (t TradingSettings) entryEndHM() string {
	if !hmRe.MatchString(t.EntryEnd) {
		return entryEnd
	}
	return t.EntryEnd
}

// 신규 신호 생성 가능 시간인지. deadline이 0이 아니면 이미 만들어진 신호의 유효 기한을 봅니다.
func (t TradingSettings) entryWindow(now time.Time, deadline int64) bool {
	day := krxDay(now)
	hm := now.In(kst).Format("15:04")
	if !day.beforeForce(now) || hm < day.entryStart(t) {
		return false
	}
	if deadline == 0 {
		return hm <= t.entryEndHM()
	}
	return now.Unix() < deadline
}

// 화면·API에 보여 줄 현재 규칙 요약.
func (t TradingSettings) rulesSummary() string {
	s := fmt.Sprintf("익절 +%.2g%%, 손절 -%.2g%%", t.takeProfitRate()*100, -t.stopLossRate()*100)
	if t.StopLossAmount > 0 {
		s += fmt.Sprintf(" 또는 종목당 손실 %s원", fmtNum(float64(t.StopLossAmount)))
	}
	if t.StopAtrMult > 0 {
		s += fmt.Sprintf(" (변동성 연동: ATR×%.2g, %.2g%%~%.2g%%)", t.StopAtrMult, t.stopLossMinPct(), -t.stopLossRate()*100)
	}
	if r := t.profitProtectRate(); r > 0 {
		s += fmt.Sprintf(", +%.2g%% 도달 시 본전 보호", r*100)
	}
	if v := t.minRelVolume(); v > 0 {
		s += fmt.Sprintf(", 진입 거래량 %.2g배 이상", v)
	}
	if v := t.minAtrPct(); v > 0 {
		s += fmt.Sprintf(", 1분 ATR %.2g%% 이상", v)
	}
	if !t.AllowFailedSignal {
		s += ", 당일 실패 신호 종목 차단"
	}
	if !t.AllowReversalSignal {
		s += ", 하락 중 반등 차단"
	}
	if !t.reviewBuys() {
		s += ", 매수는 모델 판단 없이 진입"
	}
	if t.TrailingAutoSplit && normalizeSellMode(t.SellMode) == sellModeTrailing {
		s += fmt.Sprintf(", 트레일링 활성화 시 %.0f%% 자동 분할 익절", t.trailingPartialPct())
	}
	if t.openingEnabled() {
		s += ", 개장 16~60분 미만 조건부 이격 1.5%"
	}
	return s + fmt.Sprintf(", 신규 신호 %s~%s, 15분 모멘텀 +%.2g%%~+%.2g%%, 30분 평균 이격 상한 %.2g%%",
		t.entryStartHM(), t.entryEndHM(), t.momentumMin()*100, t.momentumMax()*100, t.avg30DeviationCap()*100)
}

// 설정값을 입력란에 표시합니다(불필요한 0 없이).
func fnum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
