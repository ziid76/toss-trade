package main

import (
	"math"
	"testing"
	"time"
)

// 2026-12-24 포스코인터내셔널: 15주 @ 52,833원, 53,900원(+2.02%)에서 활성화됐지만 검토가 보유로 끝나
// 분할 없이 53,500원에 전량 매도됐습니다. 자동 분할이면 활성화 틱에 7주를 바로 팝니다.
func TestTrailingAutoSplit(t *testing.T) {
	set := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, RequireMuse: true, TrailingAutoSplit: true})
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	pos := &Position{Symbol: "047050", Qty: 15, EntryPrice: 52833, Date: "2026-12-24", Mode: "live"}
	st.Positions = []*Position{pos}
	now := int64(1798076582)

	if dec, _ := evaluateExit(pos, 53700, set); dec.Qty != 0 {
		t.Fatalf("below activation: %+v", dec)
	}
	dec, _ := evaluateExit(pos, 53900, set)
	if dec.Reason != trailingSplitReason || dec.Qty != 7 || !mechanicalSellReason(dec.Reason) || isStopLossReason(dec.Reason) {
		t.Fatalf("activation must split without review: %+v", dec)
	}
	if !e.gateSell(st, pos, 53900, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("auto split must not wait for a model")
	}
	e.finalizeSell(st, pos.Symbol, trailingSplitReason, 7, 53900, 0, 0)
	if pos.Qty != 8 || !pos.PartialSold || !pos.TrailingReviewDone || st.findPosition("047050") == nil {
		t.Fatalf("remainder state: %+v", pos)
	}
	if periodicEnabled(set, pos, time.Unix(now, 0).In(kst)) {
		t.Fatal("periodic review must skip the remainder")
	}
	// 잔여 8주: 최고가 54,000원 → 기준선 53,190원. 그 위에서는 보유, 닿으면 기계적 매도.
	if dec, _ := evaluateExit(pos, 54000, set); dec.Qty != 0 {
		t.Fatalf("remainder at high: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 53500, set); dec.Qty != 0 {
		t.Fatalf("remainder above line: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 53100, set); dec.Reason != trailingRestReason || dec.Qty != 8 {
		t.Fatalf("remainder line: %+v", dec)
	}

	// 활성화 뒤 수익률이 활성화선 아래로 내려와 있으면 분할하지 않고, 다시 올라오면 분할합니다.
	dip := &Position{Symbol: "000001", Qty: 10, EntryPrice: 10000, TrailingActive: true, TrailingReviewDone: true, HighPrice: 10210}
	if dec, _ := evaluateExit(dip, 10150, set); dec.Qty != 0 {
		t.Fatalf("below activation after activation: %+v", dec)
	}
	if dec, _ := evaluateExit(dip, 10200, set); dec.Reason != trailingSplitReason || dec.Qty != 5 {
		t.Fatalf("back above activation: %+v", dec)
	}
	// 1주 보유와 옵션 끔은 기존 익절 검토 그대로입니다.
	if dec, _ := evaluateExit(&Position{Symbol: "000002", Qty: 1, EntryPrice: 100}, 103, set); dec.Reason != trailingActivationReason || dec.Qty != 1 {
		t.Fatalf("single share: %+v", dec)
	}
	off := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, RequireMuse: true})
	if dec, _ := evaluateExit(&Position{Symbol: "000003", Qty: 15, EntryPrice: 52833}, 53900, off); dec.Reason != trailingActivationReason {
		t.Fatalf("option off: %+v", dec)
	}
	// 손절선은 자동 분할보다 먼저입니다.
	if dec, _ := evaluateExit(&Position{Symbol: "000004", Qty: 10, EntryPrice: 10000}, 9700, set); dec.Reason != "손절" || dec.Qty != 10 {
		t.Fatalf("stop first: %+v", dec)
	}
}

// 손절 뒤 가상 시나리오: 절반을 더 들고 있었을 때와 반등 확인 뒤 재매수했을 때.
func TestStopSim(t *testing.T) {
	if newStopSim("익절") != nil || newStopSim("손절 (모의)") == nil || newStopSim("본전 손절") == nil {
		t.Fatal("only stop-loss exits are simulated")
	}
	mk := func() *TradeRecord {
		return &TradeRecord{Status: "CLOSED", Qty: 35, BuyPrice: 13860, PnL: -8448, SellReason: "손절",
			Follow: &followUp{At: 1000, Base: 13650}, StopSim: newStopSim("손절")}
	}
	// 반등: 저점 13,540 → 13,700(+1.18%, 매도가 위)에서 재매수, 13,870에서 잔여분 본전 회복, 13,980에서 재매수분 익절.
	up := mk()
	for i, p := range []float64{13600, 13540, 13640, 13700, 13870, 13980} {
		if !up.StopSim.observe(up, 1060+int64(i)*60, p) {
			t.Fatalf("observe %d", i)
		}
	}
	if up.StopSim.observe(up, 1060, 14000) {
		t.Fatal("stale quote must be ignored")
	}
	d, exit, why, ok := up.StopSim.restDelta(up)
	if !ok || why != "본전 회복" || exit != 13870 || math.Abs(d-220*18*(1-commissionRate-sellTaxRate)) > 1e-6 {
		t.Fatalf("split stop on rebound: %v %v %v %v", d, exit, why, ok)
	}
	p, exit, why, bought := up.StopSim.rebuyPnL(up)
	if !bought || up.StopSim.Rebuy != 13700 || why != "익절" || exit != 13980 || math.Abs(p-netOfCosts(13980.0/13700-1)*13700*35) > 1e-6 {
		t.Fatalf("rebuy on rebound: %v %v %v %v", p, exit, why, bought)
	}
	// 추가 하락: 잔여분은 -1% 선(13,513.5)에서 정리, 반등이 없어 재매수 없음.
	down := mk()
	for i, p := range []float64{13600, 13500, 13400, 13450} {
		down.StopSim.observe(down, 1060+int64(i)*60, p)
	}
	d, exit, why, _ = down.StopSim.restDelta(down)
	if why != "추가 하락" || exit != 13500 || d >= 0 {
		t.Fatalf("split stop on further drop: %v %v %v", d, exit, why)
	}
	if _, _, _, bought := down.StopSim.rebuyPnL(down); bought {
		t.Fatal("no rebound above the stop price, no rebuy")
	}
	// 관측 종료: 선에 닿지 않으면 마지막 관측가로 평가합니다. 1주는 분할할 수 없습니다.
	flat := mk()
	flat.StopSim.observe(flat, 1060, 13620)
	if _, exit, why, ok := flat.StopSim.restDelta(flat); !ok || why != "관측 종료" || exit != 13620 {
		t.Fatalf("open at window end: %v %v", exit, why)
	}
	one := mk()
	one.Qty = 1
	one.StopSim.observe(one, 1060, 13900)
	if _, _, _, ok := one.StopSim.restDelta(one); ok {
		t.Fatal("single share cannot be split")
	}
	sum := stopSimSummary([]*TradeRecord{up, down, flat, one, {Status: "CLOSED", SellReason: "익절"}})
	split, rebuy := sum["splitStop"].(map[string]any), sum["reboundRebuy"].(map[string]any)
	if sum["stopLossExits"] != 4 || split["trades"] != 3 || split["better"] != 1 || rebuy["rebuys"] != 1 || rebuy["wins"] != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	j := stopSimJSON(up)
	if j["splitStop"].(map[string]any)["restQty"] != int64(18) || j["reboundRebuy"].(map[string]any)["bought"] != true || stopSimJSON(&TradeRecord{Status: "CLOSED"}) != nil {
		t.Fatalf("json: %+v", j)
	}
}
