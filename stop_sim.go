package main

// 손절 뒤 가상 시나리오 기록 (2026-12-24).
//
// 손절(본전 손절 포함)로 전량 청산한 거래마다, 주문 없이 두 가지를 같은 시세로 따라가 기록합니다.
//  1. 분할 손절: 손절선에서 절반만 팔고 나머지 절반을 더 들고 있었다면. 나머지는 매도가 대비
//     stopSimDropPct 더 내리면 정리, 진입가를 회복하면 본전에 정리, 그 밖에는 관측 종료 가격.
//  2. 반등 재매수: 전량 손절 뒤 매도 후 저점에서 stopSimReboundPct 이상 오르고 손절 매도가도
//     넘으면 같은 수량을 다시 샀다면. 재매수분은 +stopSimTakePct 익절, -stopSimStopPct 손절,
//     그 밖에는 관측 종료 가격.
//
// 관측은 매도 사후 추적(followUp)과 같은 창(매도 후 60분, 당일 장중)입니다. 실제 주문·포지션·
// 재진입 제한에는 영향을 주지 않으며, 실거래 적용 여부를 정하기 위한 비교 자료입니다.

const (
	stopSimDropPct    = 1.0 // 분할 손절 잔여분의 최종 손절: 손절 매도가 대비 추가 하락(%)
	stopSimReboundPct = 0.7 // 반등 확인: 매도 후 저점 대비 상승(%)
	stopSimTakePct    = 2.0 // 재매수분 익절(%)
	stopSimStopPct    = 1.2 // 재매수분 손절(%)
)

type stopSim struct {
	Last   float64 `json:"last,omitempty"` // 마지막 관측가(관측 종료 시 평가 기준)
	LastAt int64   `json:"last_at,omitempty"`
	Low    float64 `json:"low,omitempty"` // 매도 후 저점(반등 확인 기준)
	// 분할 손절 잔여분
	RestExit float64 `json:"rest_exit,omitempty"`
	RestAt   int64   `json:"rest_at,omitempty"`
	RestWhy  string  `json:"rest_why,omitempty"` // 추가 하락 | 본전 회복
	// 반등 재매수
	Rebuy     float64 `json:"rebuy,omitempty"`
	RebuyAt   int64   `json:"rebuy_at,omitempty"`
	RebuyExit float64 `json:"rebuy_exit,omitempty"`
	RebuyEnd  int64   `json:"rebuy_end,omitempty"`
	RebuyWhy  string  `json:"rebuy_why,omitempty"` // 익절 | 손절
}

// 손절 계열 청산일 때만 가상 기록을 시작합니다.
func newStopSim(reason string) *stopSim {
	if !isStopLossReason(reason) {
		return nil
	}
	return &stopSim{}
}

// 새 시세 한 건을 반영합니다. 바뀐 것이 있으면 true.
func (m *stopSim) observe(t *TradeRecord, ts int64, price float64) bool {
	f := t.Follow
	if m == nil || f == nil || !positive(price) || !positive(f.Base) || ts <= f.At || ts <= m.LastAt {
		return false
	}
	m.Last, m.LastAt = price, ts
	if m.RestExit == 0 {
		switch {
		case price <= f.Base*(1-stopSimDropPct/100):
			m.RestExit, m.RestAt, m.RestWhy = price, ts, "추가 하락"
		case price >= t.BuyPrice:
			m.RestExit, m.RestAt, m.RestWhy = price, ts, "본전 회복"
		}
	}
	switch {
	case m.Rebuy == 0:
		if m.Low == 0 || price < m.Low {
			m.Low = price
		}
		if price >= m.Low*(1+stopSimReboundPct/100) && price > f.Base {
			m.Rebuy, m.RebuyAt = price, ts
		}
	case m.RebuyExit == 0:
		switch {
		case price >= m.Rebuy*(1+stopSimTakePct/100):
			m.RebuyExit, m.RebuyEnd, m.RebuyWhy = price, ts, "익절"
		case price <= m.Rebuy*(1-stopSimStopPct/100):
			m.RebuyExit, m.RebuyEnd, m.RebuyWhy = price, ts, "손절"
		}
	}
	return true
}

// 분할 손절에서 더 들고 있었을 수량(절반, 올림). 1주 거래는 나눌 수 없어 0.
func stopSimRestQty(qty int64) int64 {
	if qty < 2 {
		return 0
	}
	return qty - qty/2
}

// 분할 손절의 손익 차이(원): 잔여분을 손절 매도가 대신 가상 매도가에 팔았을 때. ok=false면 관측 없음.
func (m *stopSim) restDelta(t *TradeRecord) (delta, exit float64, why string, ok bool) {
	rest := stopSimRestQty(t.Qty)
	if m == nil || t.Follow == nil || rest == 0 || !positive(m.Last) {
		return 0, 0, "", false
	}
	exit, why = m.RestExit, m.RestWhy
	if exit == 0 {
		exit, why = m.Last, "관측 종료"
	}
	return (exit - t.Follow.Base) * float64(rest) * (1 - commissionRate - sellTaxRate), exit, why, true
}

// 반등 재매수의 가상 손익(원, 왕복 비용 반영). bought=false면 반등 조건이 나오지 않아 재매수하지 않은 것입니다.
func (m *stopSim) rebuyPnL(t *TradeRecord) (pnl, exit float64, why string, bought bool) {
	if m == nil || !positive(m.Rebuy) {
		return 0, 0, "", false
	}
	exit, why = m.RebuyExit, m.RebuyWhy
	if exit == 0 {
		exit, why = m.Last, "관측 종료"
	}
	return netOfCosts(exit/m.Rebuy-1) * m.Rebuy * float64(t.Qty), exit, why, true
}

// 거래 한 건의 가상 기록을 API용으로 정리합니다. 관측이 없으면 nil.
func stopSimJSON(t *TradeRecord) map[string]any {
	m := t.StopSim
	if m == nil || t.Status != "CLOSED" || !positive(m.Last) {
		return nil
	}
	out := map[string]any{"lastPrice": m.Last, "lastTime": unixText(m.LastAt)}
	if delta, exit, why, ok := m.restDelta(t); ok {
		out["splitStop"] = map[string]any{"restQty": stopSimRestQty(t.Qty), "restExitPrice": exit, "restExitReason": why, "pnlDelta": delta}
	}
	if pnl, exit, why, bought := m.rebuyPnL(t); bought {
		out["reboundRebuy"] = map[string]any{"bought": true, "buyPrice": m.Rebuy, "buyTime": unixText(m.RebuyAt), "exitPrice": exit, "exitReason": why, "pnl": pnl}
	} else {
		out["reboundRebuy"] = map[string]any{"bought": false}
	}
	return out
}

// 손절 건 전체의 가상 시나리오 집계.
func stopSimSummary(closed []*TradeRecord) map[string]any {
	var n, splitN, splitBetter, rebuyN, rebuyWin int
	var actual, splitDelta, rebuyPnL float64
	for _, t := range closed {
		m := t.StopSim
		if m == nil || !positive(m.Last) {
			continue
		}
		n++
		actual += t.PnL
		if d, _, _, ok := m.restDelta(t); ok {
			splitN++
			splitDelta += d
			if d > 0 {
				splitBetter++
			}
		}
		if p, _, _, bought := m.rebuyPnL(t); bought {
			rebuyN++
			rebuyPnL += p
			if p > 0 {
				rebuyWin++
			}
		}
	}
	return map[string]any{
		"stopLossExits": n, "actualPnl": actual,
		"splitStop":    map[string]any{"trades": splitN, "better": splitBetter, "pnlDelta": splitDelta},
		"reboundRebuy": map[string]any{"rebuys": rebuyN, "wins": rebuyWin, "pnl": rebuyPnL},
		"note":         "주문 없는 가상 비교입니다. 2026-12-24 이후 손절·본전 손절 전량 청산만 포함하며 매도 후 60분(당일 장중)까지 관측합니다. splitStop.pnlDelta는 손절선에서 절반만 팔고 나머지를 더 들고 있었을 때 실제 대비 손익 차이(양수면 분할이 유리, 나머지는 매도가 대비 -1% 추가 하락 또는 진입가 회복 시 정리). reboundRebuy.pnl은 매도 후 저점 대비 +0.7% 오르고 손절 매도가를 넘었을 때 같은 수량을 재매수했을 경우의 손익(+2% 익절, -1.2% 손절, 왕복 비용 반영)이며 실제 손익에 더해지는 값입니다.",
	}
}
