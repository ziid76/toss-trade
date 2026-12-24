package main

// 매도 방식 선택: 전량거래(기존) / 부분거래 / 트레일링.
// 관리 화면에서 고르고, 기본값은 전량거래라 설정하지 않으면 기존 동작 그대로입니다.
// 강제 청산(15:15)·전일 포지션 청산·수동 강제 청산은 방식과 무관하게 전량 매도합니다.

import (
	"fmt"
	"math"
)

// 매도 방식 값. config.json의 trading.sell_mode에 저장됩니다.
const (
	sellModeFull     = "full"     // 전량거래: 익절 +2% / 손절 -1.2% 전량 매도
	sellModePartial  = "partial"  // 부분거래: +1%에서 절반 익절, 나머지는 본전 손절로 보호 후 +2% 익절
	sellModeTrailing = "trailing" // 트레일링: +2% 도달 후 최고가 대비 -1% 하락 시 전량 매도
)

// 트레일링 활성화 시점 익절 검토 신호의 사유. 기준선 도달 매도("트레일링 매도")와
// 구분되며, GPT 1차 판단과 Muse 검토(sell/hold)를 거칩니다(sell_review.go).
const trailingActivationReason = "트레일링 활성화(+2% 도달) 익절 검토"

// 매도 파라미터 기본값(% 단위). 관리 화면에서 바꿀 수 있고, 아래 범위로 제한됩니다.
// 익절선과 손절선도 관리 화면에서 조정합니다(rules.go, 기본 +2% / -1.2%).
const (
	defaultPartialTakeProfitPct  = 1.0 // 부분 익절 시작 수익률
	defaultTrailingActivationPct = 2.0 // 트레일링 활성화 수익률
	defaultTrailingDropPct       = 1.0 // 최고가 대비 하락 폭
)

func normalizeSellMode(s string) string {
	switch s {
	case sellModePartial, sellModeTrailing:
		return s
	default:
		return sellModeFull
	}
}

func sellModeLabel(mode string) string {
	switch normalizeSellMode(mode) {
	case sellModePartial:
		return "부분거래"
	case sellModeTrailing:
		return "트레일링"
	default:
		return "전량거래"
	}
}

// 파라미터 정규화: 비어 있거나(0 이하) 범위를 벗어나면 기본값/경계값으로 맞춥니다.
func normalizeSellPct(v, def, min, max float64) float64 {
	if v <= 0 {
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

// 청산 판정 결과. Qty가 0이면 매도하지 않습니다.
type exitDecision struct {
	Reason string // 익절 | 손절 | 부분 익절 | 본전 손절 | 트레일링 매도
	Qty    int64  // 매도 수량
	Detail string // 로그용 근거(최고가·기준선 등). 계좌 정보는 넣지 않습니다.
}

// 보유 포지션의 매도 여부를 판정합니다. 강제 청산류는 호출자가 먼저 처리합니다.
// 최고가·트레일링 활성화·부분 매도 안내 여부는 pos에 기록돼 상태 파일에 저장됩니다.
func evaluateExit(pos *Position, price float64, set TradingSettings) (exitDecision, string) {
	if pos == nil || pos.Qty <= 0 || pos.EntryPrice <= 0 || price <= 0 {
		return exitDecision{}, ""
	}
	// 최고가는 방식과 무관하게 기록해 둡니다(장중에 방식을 바꿔도 이어지도록).
	if price > pos.HighPrice {
		pos.HighPrice = price
	}
	rate := (price - pos.EntryPrice) / pos.EntryPrice
	protectNote := protectProfit(pos, set)

	var dec exitDecision
	note := ""
	switch normalizeSellMode(set.SellMode) {
	case sellModePartial:
		dec, note = evaluatePartialExit(pos, price, rate, set)
	case sellModeTrailing:
		dec, note = evaluateTrailingExit(pos, price, rate, set)
	default:
		dec = evaluateFullExit(pos, rate, set)
	}
	// 수익 보호: 한 번 보호선까지 올랐던 포지션이 본전선으로 되돌아오면 손실로 바뀌기 전에 정리합니다.
	// 부분 매도 후 잔여분은 부분거래 규칙이 이미 본전 손절로 보호합니다.
	if dec.Qty == 0 && pos.Protected && !pos.PartialSold && pos.StopPrice > 0 && price <= pos.StopPrice {
		dec = exitDecision{Reason: "본전 손절", Qty: pos.Qty,
			Detail: fmt.Sprintf("수익 보호선 %s원 도달(최고가 %s원 %+.2f%%까지 오른 뒤 되돌림, 진입가 %s원)",
				fmtNum(pos.StopPrice), fmtNum(pos.HighPrice), (pos.HighPrice/pos.EntryPrice-1)*100, fmtNum(pos.EntryPrice))}
	}
	if note == "" {
		note = protectNote
	}
	return dec, note
}

// 전량거래(기존 방식).
func evaluateFullExit(pos *Position, rate float64, set TradingSettings) exitDecision {
	switch {
	case rate >= set.takeProfitRate():
		return exitDecision{Reason: "익절", Qty: pos.Qty,
			Detail: fmt.Sprintf("전량거래 익절선 %+.1f%% 도달", set.takeProfitRate()*100)}
	case rate <= set.stopRateFor(pos):
		return exitDecision{Reason: "손절", Qty: pos.Qty,
			Detail: fmt.Sprintf("전량거래 손절선 %+.1f%% 도달", set.stopRateFor(pos)*100)}
	}
	return exitDecision{}
}

// 부분거래: 부분 익절선 도달 시 절반(내림, 최소 1주)을 팔고,
// 남은 수량은 본전 손절선(진입가)으로 보호한 뒤 익절선에서 전량 매도합니다.
// 보유 1주면 부분 매도가 불가능해 전량 방식과 동일하게 동작합니다.
func evaluatePartialExit(pos *Position, price, rate float64, set TradingSettings) (exitDecision, string) {
	if pos.PartialSold {
		stop := pos.StopPrice
		if stop <= 0 {
			stop = pos.EntryPrice
		}
		switch {
		case rate >= set.takeProfitRate():
			return exitDecision{Reason: "익절", Qty: pos.Qty,
				Detail: fmt.Sprintf("부분거래 잔여분 익절선 %+.1f%% 도달", set.takeProfitRate()*100)}, ""
		case price <= stop:
			return exitDecision{Reason: "본전 손절", Qty: pos.Qty,
				Detail: fmt.Sprintf("부분거래 잔여분 본전 손절선 %s원 도달", fmtNum(stop))}, ""
		}
		return exitDecision{}, ""
	}
	if rate <= set.stopRateFor(pos) {
		return exitDecision{Reason: "손절", Qty: pos.Qty,
			Detail: fmt.Sprintf("부분거래 손절선 %+.1f%% 도달(부분 매도 전)", set.stopRateFor(pos)*100)}, ""
	}
	if rate < set.PartialTakeProfitPct/100 {
		return exitDecision{}, ""
	}
	if pos.Qty < 2 {
		// 1주는 나눌 수 없어 전량 방식으로 동작합니다. 안내는 한 번만 로그로 남깁니다.
		note := ""
		if !pos.PartialSkipped {
			pos.PartialSkipped = true
			note = fmt.Sprintf("부분거래지만 보유 1주라 부분 매도가 불가능해 전량 방식으로 동작합니다: %s (익절 %+.1f%% / 손절 %+.1f%%)",
				pos.Symbol, set.takeProfitRate()*100, set.stopRateFor(pos)*100)
		}
		dec := evaluateFullExit(pos, rate, set)
		if dec.Qty > 0 {
			dec.Detail = "부분거래 1주 보유로 전량 방식 적용, " + dec.Detail
		}
		return dec, note
	}
	qty := pos.Qty / 2
	if qty < 1 {
		qty = 1
	}
	return exitDecision{Reason: "부분 익절", Qty: qty,
		Detail: fmt.Sprintf("부분거래 부분 익절선 %+.1f%% 도달, %d주 중 %d주 매도 후 잔여분 본전 손절로 보호",
			set.PartialTakeProfitPct, pos.Qty, qty)}, ""
}

// 트레일링: 활성화 수익률 도달 전에는 기존 손절을 유지하고,
// 활성화 후에는 진입 후 최고가 대비 하락 폭만큼 밀리면 전량 매도합니다.
// 기준선은 진입가 아래로 내려가지 않습니다(최소 본전 보장).
// 활성화 시점에는 익절 검토 신호를 만들어 GPT·Muse가 지금 익절할지
// 트레일링으로 더 끌고 갈지 판단하게 합니다. 검토가 끝날 때까지
// (TrailingReviewDone) 매 틱 같은 판정을 반환해 gateSell이 검토 결과를
// 처리하게 하며, 중복 신호 생성은 gateSell의 PendingSell 확인이 막습니다.
// 이미 활성화된 포지션(구버전 상태 파일 등)도 검토 완료 플래그가 없으면
// 첫 틱에 검토 신호가 한 번 발생합니다.
func evaluateTrailingExit(pos *Position, price, rate float64, set TradingSettings) (exitDecision, string) {
	note := ""
	if pos.PartialSold && pos.TrailingActive {
		// 분할 익절 뒤 잔여분은 모델 검토 없이 넓힌 기준선으로만 따라갑니다(trailing_split.go).
		return evaluateTrailingRest(pos, price, rate, set), ""
	}
	if !pos.TrailingActive {
		if rate >= set.TrailingActivationPct/100 {
			pos.TrailingActive = true
			pos.ReviewRate = rate
			trigger := pos.HighPrice * (1 - set.TrailingDropPct/100)
			if trigger < pos.EntryPrice {
				trigger = pos.EntryPrice
			}
			note = fmt.Sprintf("트레일링 활성화: %s 수익률 %+.2f%% (활성화선 %+.1f%%), 최고가 %s원, 매도 기준선 %s원(최고가 대비 -%.1f%%) - 익절 검토 신호 발생, 기준선 도달 시 매도 신호 발생",
				pos.Symbol, rate*100, set.TrailingActivationPct, fmtNum(pos.HighPrice), fmtNum(trigger), set.TrailingDropPct)
		} else if rate <= set.stopRateFor(pos) {
			return exitDecision{Reason: "손절", Qty: pos.Qty,
				Detail: fmt.Sprintf("트레일링 활성화 전 손절선 %+.1f%% 도달", set.stopRateFor(pos)*100)}, ""
		} else {
			return exitDecision{}, ""
		}
	}
	// 활성화 후에도 손절선은 유지합니다. 트레일링 매도는 모델 검토를 기다리거나 보유 판단으로
	// 미뤄질 수 있어, 그 사이 급락하면 판단 대기 없이 손절로 끊습니다.
	if rate <= set.stopRateFor(pos) {
		return exitDecision{Reason: "손절", Qty: pos.Qty,
			Detail: fmt.Sprintf("트레일링 활성화 후 손절선 %+.1f%% 도달", set.stopRateFor(pos)*100)}, note
	}
	trigger := pos.HighPrice * (1 - set.TrailingDropPct/100)
	if trigger < pos.EntryPrice {
		trigger = pos.EntryPrice
	}
	if price <= trigger {
		return exitDecision{Reason: "트레일링 매도", Qty: pos.Qty,
			Detail: fmt.Sprintf("트레일링 기준선 %s원 도달(최고가 %s원 대비 -%.1f%%, 진입가 %s원)",
				fmtNum(trigger), fmtNum(pos.HighPrice), set.TrailingDropPct, fmtNum(pos.EntryPrice))}, note
	}
	// 자동 분할 익절: 활성화선 위에서는 모델 검토를 열지 않고 정해진 비율을 바로 팝니다(trailing_split.go).
	if qty := trailingAutoSplitQty(pos, rate, set); qty > 0 {
		return exitDecision{Reason: trailingSplitReason, Qty: qty,
			Detail: fmt.Sprintf("트레일링 활성화선 %+.1f%% 도달(현재 수익률 %+.2f%%), 모델 판단 없이 %d주 중 %d주 매도, 나머지 %d주는 기준선(최고가 대비 -%.1f%%)으로 기계적 트레일링",
				set.TrailingActivationPct, rate*100, pos.Qty, qty, pos.Qty-qty, set.trailingRestDropPct())}, note
	}
	// 추가 상승 재검토: 직전 검토 때보다 설정 폭만큼 더 올랐으면 익절 검토를 다시 엽니다.
	if step := set.trailingRecheckRate(); step > 0 && pos.TrailingReviewDone {
		if last := math.Max(pos.ReviewRate, set.TrailingActivationPct/100); rate >= last+step {
			pos.TrailingReviewDone = false
			pos.ReviewRate = rate
			pos.ReviewCount++
			note = fmt.Sprintf("트레일링 추가 상승 재검토: %s 수익률 %+.2f%% (직전 검토 %+.2f%%에서 %.1f%%p 이상 상승), 최고가 %s원, 매도 기준선 %s원",
				pos.Symbol, rate*100, last*100, step*100, fmtNum(pos.HighPrice), fmtNum(trigger))
		}
	}
	if !pos.TrailingReviewDone {
		qty := trailingReviewQty(pos, set)
		// 보유를 이어가도 기준선이 지키는 최소 수익률. 검토 프롬프트가 하락 위험이 제한돼 있음을 알게 합니다.
		floor := fmt.Sprintf("매도 기준선 %s원(최고가 대비 -%.1f%%, 확보 수익률 %+.2f%%)",
			fmtNum(trigger), set.TrailingDropPct, (trigger/pos.EntryPrice-1)*100)
		head := fmt.Sprintf("트레일링 활성화선 %+.1f%% 도달(현재 수익률 %+.2f%%)", set.TrailingActivationPct, rate*100)
		if pos.ReviewCount > 0 {
			head = fmt.Sprintf("추가 상승 재검토 %d회차: 활성화 후에도 상승이 이어져 현재 수익률 %+.2f%%", pos.ReviewCount, rate*100)
		}
		return exitDecision{Reason: trailingActivationReason, Qty: qty,
			Detail: fmt.Sprintf("%s, 최고가 %s원, %s - 지금 익절할지 트레일링으로 보유를 이어갈지 검토(%s)",
				head, fmtNum(pos.HighPrice), floor, trailingPortionNote(pos, qty, set))}, note
	}
	return exitDecision{}, note
}
