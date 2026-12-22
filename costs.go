package main

import "math"

// 거래 비용 가정. 모의 체결, 가상 비교(백테스트·신호 추적), 포지션 크기 계산이 같은 값을 씁니다.
// 실거래 손익은 증권사가 돌려준 수수료·세금을 그대로 쓰므로 이 값의 영향을 받지 않습니다.
const (
	commissionRate = 0.00015 // 매매 수수료(편도). 계좌 조건에 따라 다를 수 있습니다.
	// 매도 시 증권거래세(+농어촌특별세). 2026-01-01 체결분부터 코스피 0.05%+농특세 0.15%, 코스닥 0.20%.
	sellTaxRate = 0.0020
	// 시장가 주문의 호가 차이·미끄러짐 가정(편도). 현재가보다 이만큼 불리하게 체결된다고 봅니다.
	slippageRate = 0.0005
	// 왕복 비용률: 매수·매도 수수료 + 매도세 + 양쪽 미끄러짐. 진입 금액 대비 약 0.33%.
	roundTripCostRate = 2*commissionRate + sellTaxRate + 2*slippageRate
)

// 모의 매수 체결가: 현재가보다 불리하게.
func paperBuyPrice(last float64) float64 { return last * (1 + slippageRate) }

// 모의 매도 체결가: 현재가보다 불리하게.
func paperSellPrice(last float64) float64 { return last * (1 - slippageRate) }

// 가상 수익률(가격 변화율)에서 왕복 비용을 뺀 값. 미끄러짐은 가격에 이미 반영하지 않았으므로 여기서 뺍니다.
func netOfCosts(rate float64) float64 { return rate - roundTripCostRate }

// 한 종목에 넣을 수 있는 금액 상한.
// 관리 화면에서 종목당 상한을 직접 정하면 그 값을 쓰고, 비워 두면(0) 다음 둘 중 작은 값입니다.
//   - 총 한도 ÷ 최대 보유 종목 수 (첫 종목이 한도를 다 쓰지 않도록)
//   - 하루 손실 한도 ÷ (손절폭 + 왕복 비용): 손절 한 번의 예상 손실이 하루 손실 한도를 넘지 않는 금액
func positionLimit(set TradingSettings) float64 {
	budget := float64(set.Budget)
	if set.PerPositionLimit > 0 {
		return math.Min(float64(set.PerPositionLimit), budget)
	}
	per := budget / maxPositions
	if byRisk := float64(set.DailyLossLimit) / (-set.stopLossRate() + roundTripCostRate); byRisk < per {
		per = byRisk
	}
	return per
}

// 이번 진입에 쓸 수 있는 금액: 잔여 총 한도, 종목당 상한, 남은 손실 여유 중 가장 작은 값.
// 손실 여유 = 하루 손실 한도 - 오늘 실현손실 - 보유 중인 종목이 모두 손절될 때의 손실.
// 새 포지션까지 손절돼도 하루 손실 한도를 넘지 않는 금액만 넣습니다.
func entryBudget(set TradingSettings, st *State) float64 { return entryBudgetFor(set, st, 0) }

// stopPct는 이번 종목에 적용할 손절 폭(%)입니다. 0이면 설정의 손절선.
// 손절 폭이 좁은 종목은 같은 손실 여유로 더 많이, 넓은 종목은 더 적게 삽니다.
func entryBudgetFor(set TradingSettings, st *State, stopPct float64) float64 {
	remaining := float64(set.Budget) - st.investedAmount()
	amount := math.Min(remaining, positionLimit(set))
	room := float64(set.DailyLossLimit) + math.Min(0, st.RealizedToday)
	for _, p := range st.positions() {
		room -= p.EntryPrice * float64(p.Qty) * (-set.stopRateFor(p) + roundTripCostRate)
	}
	width := -set.stopLossRate()
	if set.StopAtrMult > 0 && stopPct > 0 && stopPct/100 < width {
		width = stopPct / 100
	}
	return math.Max(0, math.Min(amount, room/(width+roundTripCostRate)))
}

// 오늘 실현손익과 보유분 평가손익의 합이 하루 손실 한도에 닿았는지.
func dailyLossHit(set TradingSettings, st *State, prices map[string]float64) bool {
	return set.DailyLossLimit > 0 && st.RealizedToday+unrealizedPnL(st, prices) <= -float64(set.DailyLossLimit)
}

const lossLimitReason = "하루 손실 한도 청산"

// 손절 한 번의 예상 손실(원). 종목당 상한을 직접 크게 잡았을 때 경고하는 데 씁니다.
func stopLossEstimate(set TradingSettings, amount float64) float64 {
	loss := amount * (-set.stopLossRate() + roundTripCostRate)
	if set.StopLossAmount > 0 {
		loss = math.Min(loss, math.Max(float64(set.StopLossAmount), amount*minStopRate)+amount*roundTripCostRate)
	}
	return loss
}

// 보유 포지션의 미실현 손익 합계(매도 비용 반영). 시세가 없는 종목은 0으로 봅니다.
func unrealizedPnL(st *State, prices map[string]float64) float64 {
	total := 0.0
	for _, p := range st.positions() {
		price := prices[p.Symbol]
		if price <= 0 || p.EntryPrice <= 0 {
			continue
		}
		exit := paperSellPrice(price)
		total += (exit-p.EntryPrice)*float64(p.Qty) - exit*float64(p.Qty)*(commissionRate+sellTaxRate) - p.BuyFee
	}
	return total
}
