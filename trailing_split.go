package main

// 트레일링 익절 검토 보완 (2026-12-22 마크로젠 거래 검토 반영).
//
// 마크로젠은 1분 만에 +2.88%로 뛰어 트레일링이 활성화됐는데, 검토에 넘긴 지표는 급등 직전
// 분봉(종가 20,700원, 직전 1분 -0.72%, 거래량 0.07배) 기준이었습니다. 현재가는 21,450원이었고,
// GPT 3개와 Muse가 모두 "약한 지표"를 근거로 매도해 이후 상승분을 놓쳤습니다.
//  1. 지표 시차 보정: 현재가가 지표의 분봉 종가와 크게 다르면 다음 분봉이 완성될 때까지(최대
//     reviewWaitMax초) 검토를 미루고, 검토 입력에 현재가 대비 차이와 경고를 함께 넘깁니다.
//  2. 분할 익절: 트레일링 익절 검토의 매도 판단은 보유 수량의 일부(기본 50%)만 팝니다.
//     나머지는 모델 검토 없이 넓힌 기준선(기본 고점 대비 -1.5%)으로 기계적으로 따라갑니다.
//  3. 트레일링 검토 프롬프트는 보유를 기본으로 하고 구체적 반전 근거가 있을 때만 매도합니다.

import (
	"fmt"
	"math"
)

const (
	defaultTrailingPartialPct  = 50.0
	defaultTrailingRestDropPct = 1.5
	// 현재가와 지표 분봉 종가의 차이가 이 비율 이상이면 지표가 급변 이전 값이라고 봅니다.
	staleBarRate = 0.005
	// 지표 시차로 익절 검토를 미루는 최대 시간(초). 그 사이에도 기준선·손절선은 동작합니다.
	reviewWaitMax = 150
	// 분할 익절 뒤 잔여분의 기계적 트레일링 매도 사유(판단 대기 없이 실행).
	trailingRestReason = "잔여분 트레일링 매도"
	// 활성화선 도달 시 모델 판단 없이 일부를 파는 자동 분할 익절의 사유(판단 대기 없이 실행).
	trailingSplitReason = "트레일링 자동 분할 익절"
)

// 트레일링 익절 검토에서 매도할 비율(%). 0이면 분할하지 않고 전량 매도.
func (t TradingSettings) trailingPartialPct() float64 {
	if t.TrailingPartialPct == nil {
		return defaultTrailingPartialPct
	}
	return *t.TrailingPartialPct
}

func (t TradingSettings) trailingRestDropPct() float64 {
	return pctOr(t.TrailingRestDropPct, defaultTrailingRestDropPct)
}

// 트레일링 익절 검토가 매도로 끝날 때 팔 수량. 1주이거나 분할이 꺼져 있으면 전량.
func trailingReviewQty(pos *Position, set TradingSettings) int64 {
	pct := set.trailingPartialPct()
	if pct <= 0 || pos.Qty < 2 || pos.PartialSold {
		return pos.Qty
	}
	q := int64(math.Floor(float64(pos.Qty) * pct / 100))
	return max(1, min(q, pos.Qty-1))
}

// 자동 분할 익절로 지금 팔 수량. 꺼져 있거나, 이미 분할했거나, 나눌 수 없거나(1주·비율 0),
// 수익률이 활성화선 아래로 내려와 있으면 0입니다(그때는 기준선·손절선이 전량을 지킵니다).
func trailingAutoSplitQty(pos *Position, rate float64, set TradingSettings) int64 {
	if !set.TrailingAutoSplit || pos.PartialSold || pos.Qty < 2 || set.trailingPartialPct() <= 0 || rate < set.TrailingActivationPct/100 {
		return 0
	}
	return trailingReviewQty(pos, set)
}

// 검토 안내에 붙일 매도 수량 설명.
func trailingPortionNote(pos *Position, qty int64, set TradingSettings) string {
	if qty >= pos.Qty {
		return fmt.Sprintf("매도 판단 시 %d주 전량 매도", pos.Qty)
	}
	return fmt.Sprintf("매도 판단 시 %d주 중 %d주만 매도하고 나머지 %d주는 기준선(최고가 대비 -%.1f%%)으로 기계적 트레일링",
		pos.Qty, qty, pos.Qty-qty, set.trailingRestDropPct())
}

// 분할 익절 뒤 잔여분: 모델 검토 없이 넓힌 기준선만으로 매도합니다(본전 아래로는 내려가지 않음).
func evaluateTrailingRest(pos *Position, price, rate float64, set TradingSettings) exitDecision {
	if rate <= set.stopRateFor(pos) {
		return exitDecision{Reason: "손절", Qty: pos.Qty,
			Detail: fmt.Sprintf("트레일링 잔여분 손절선 %+.1f%% 도달", set.stopRateFor(pos)*100)}
	}
	drop := set.trailingRestDropPct()
	trigger := math.Max(pos.HighPrice*(1-drop/100), pos.EntryPrice)
	if price <= trigger {
		return exitDecision{Reason: trailingRestReason, Qty: pos.Qty,
			Detail: fmt.Sprintf("잔여분 기준선 %s원 도달(최고가 %s원 대비 -%.1f%%, 진입가 %s원)",
				fmtNum(trigger), fmtNum(pos.HighPrice), drop, fmtNum(pos.EntryPrice))}
	}
	return exitDecision{}
}

// 현재가가 지표의 분봉 종가와 얼마나 다른지(비율). 지표가 없으면 ok=false.
func barGap(q *Indicators, price float64) (float64, bool) {
	if q == nil || !positive(price) {
		return 0, false
	}
	c := q.Values["close"]
	if !positive(c) {
		return 0, false
	}
	return price/c - 1, true
}

// 지표가 급변 이전 분봉 기준일 때 모델에 줄 경고. 차이가 작으면 빈 문자열.
func staleBarNote(q *Indicators, price float64) string {
	gap, ok := barGap(q, price)
	if !ok || math.Abs(gap) < staleBarRate {
		return ""
	}
	return fmt.Sprintf("지표는 직전 완성 분봉(종가 %s원) 기준이고 현재가는 그 뒤 %+.2f%% 움직였다. roc·거래량·EMA는 이 급변을 반영하지 않으므로 그 약세·강세를 지금 흐름의 근거로 쓰지 않는다.",
		fmtNum(q.Values["close"]), gap*100)
}

// 트레일링 익절 검토를 미룰지. 지표가 현재가보다 늦으면(급등·급락 직후) 그 움직임이 담긴
// 분봉이 완성될 때까지 최대 reviewWaitMax초 기다립니다. true면 이번 틱은 검토를 열지 않습니다.
func (e *engine) awaitFreshBar(pos *Position, price float64, now int64) bool {
	q := e.store.latestIndicators(pos.Symbol, now)
	if pos.ReviewWait == 0 {
		if staleBarNote(q, price) == "" {
			return false
		}
		pos.ReviewWait = now
		gap, _ := barGap(q, price)
		e.log(fmt.Sprintf("익절 검토 대기: %s 현재가 %s원이 지표 분봉 종가 %s원과 %+.2f%% 달라, 이 움직임이 담긴 분봉이 완성된 뒤 검토합니다(최대 %d초, 그 사이 기준선·손절선은 동작)",
			e.label(pos.Symbol), fmtNum(price), fmtNum(q.Values["close"]), gap*100, reviewWaitMax))
		return true
	}
	start := pos.ReviewWait
	if now-start >= reviewWaitMax || q != nil && q.At > start && q.Bar >= start/60*60-60 {
		pos.ReviewWait = 0
		return false
	}
	return true
}
