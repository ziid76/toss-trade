package main

import "testing"

func sellSettings(mode string) TradingSettings {
	return normalizeTrading(TradingSettings{Mode: "paper", SellMode: mode})
}

// 전량거래(기본값): 익절 +2% / 손절 -1.2% 전량, 그 사이는 보유.
func TestSellModeFull(t *testing.T) {
	set := sellSettings("") // 설정 없으면 전량거래
	if set.SellMode != sellModeFull {
		t.Fatalf("default sell mode = %s", set.SellMode)
	}
	pos := &Position{Symbol: "005930", Qty: 3, EntryPrice: 100000}
	if dec, _ := evaluateExit(pos, 101500, set); dec.Qty != 0 {
		t.Fatalf("should hold at +1.5%%: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 102000, set); dec.Reason != "익절" || dec.Qty != 3 {
		t.Fatalf("take profit: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 98800, set); dec.Reason != "손절" || dec.Qty != 3 {
		t.Fatalf("stop loss: %+v", dec)
	}
}

// 부분거래: +1%에서 절반 매도, 잔여분은 본전 손절 보호 후 +2% 익절.
func TestSellModePartial(t *testing.T) {
	set := sellSettings(sellModePartial)
	pos := &Position{Symbol: "005930", Qty: 5, EntryPrice: 100000}
	if dec, _ := evaluateExit(pos, 100900, set); dec.Qty != 0 {
		t.Fatalf("should hold below +1%%: %+v", dec)
	}
	dec, _ := evaluateExit(pos, 101000, set)
	if dec.Reason != "부분 익절" || dec.Qty != 2 { // 5주 절반 내림 = 2주
		t.Fatalf("partial sell: %+v", dec)
	}

	// 체결 반영: 잔여 3주, 본전 손절선 = 진입가
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	st.Positions = []*Position{pos}
	e.finalizeSell(st, "005930", "부분 익절 (모의)", dec.Qty, 101000, 0, 0)
	if pos.Qty != 3 || !pos.PartialSold || pos.StopPrice != 100000 {
		t.Fatalf("after partial fill: %+v", pos)
	}
	if st.investedAmount() != 300000 {
		t.Fatalf("invested after partial = %v", st.investedAmount())
	}

	// 잔여분: 본전 위에서는 보유, 본전 도달 시 본전 손절, +2%면 익절
	if dec, _ := evaluateExit(pos, 100500, set); dec.Qty != 0 {
		t.Fatalf("remainder should hold above breakeven: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 102000, set); dec.Reason != "익절" || dec.Qty != 3 {
		t.Fatalf("remainder take profit: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 100000, set); dec.Reason != "본전 손절" || dec.Qty != 3 {
		t.Fatalf("remainder breakeven stop: %+v", dec)
	}
}

// 부분거래에서 부분 매도 전 손절, 그리고 1주 보유 시 전량 방식 동작.
func TestSellModePartialStopAndSingleShare(t *testing.T) {
	set := sellSettings(sellModePartial)

	pos := &Position{Symbol: "005930", Qty: 4, EntryPrice: 100000}
	if dec, _ := evaluateExit(pos, 98800, set); dec.Reason != "손절" || dec.Qty != 4 {
		t.Fatalf("stop before partial: %+v", dec)
	}

	single := &Position{Symbol: "267260", Qty: 1, EntryPrice: 500000}
	dec, note := evaluateExit(single, 505000, set) // +1%: 부분 불가, 보유
	if dec.Qty != 0 || note == "" || !single.PartialSkipped {
		t.Fatalf("single share at +1%%: dec=%+v note=%q", dec, note)
	}
	if _, note2 := evaluateExit(single, 506000, set); note2 != "" {
		t.Fatalf("note should be logged once, got %q", note2)
	}
	if dec, _ := evaluateExit(single, 510000, set); dec.Reason != "익절" || dec.Qty != 1 {
		t.Fatalf("single share take profit: %+v", dec)
	}
	if dec, _ := evaluateExit(single, 494000, set); dec.Reason != "손절" || dec.Qty != 1 {
		t.Fatalf("single share stop loss: %+v", dec)
	}
}

// 트레일링: 활성화 전 손절 유지, +2% 활성화 시 익절 검토 신호,
// 검토 완료 후에는 최고가 대비 -1%에서 매도.
func TestSellModeTrailing(t *testing.T) {
	set := sellSettings(sellModeTrailing)
	set.TrailingRecheckPct = floatPtr(0) // 추가 상승 재검토는 TestTrailingRecheckOnFurtherRise에서 따로 봅니다
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	pos := &Position{Symbol: "005930", Qty: 2, EntryPrice: 100000}

	if dec, _ := evaluateExit(pos, 98800, set); dec.Reason != "손절" || dec.Qty != 2 {
		t.Fatalf("stop before activation: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 101500, set); dec.Qty != 0 || pos.TrailingActive {
		t.Fatalf("should not activate below +2%%: %+v active=%v", dec, pos.TrailingActive)
	}
	// +3% 도달: 활성화 + 익절 검토 신호, 최고가 103,000, 기준선 101,970
	if dec, _ := evaluateExit(pos, 103000, set); dec.Reason != trailingActivationReason || dec.Qty != 2 || !pos.TrailingActive || pos.HighPrice != 103000 {
		t.Fatalf("activation: %+v pos=%+v", dec, pos)
	}
	// 검토 완료(hold) 후에는 기준선 위에서 신호 없음
	pos.TrailingReviewDone = true
	// 고점 갱신: 최고가 105,000, 기준선 103,950
	if dec, _ := evaluateExit(pos, 105000, set); dec.Qty != 0 || pos.HighPrice != 105000 {
		t.Fatalf("new high: %+v pos=%+v", dec, pos)
	}
	if dec, _ := evaluateExit(pos, 104000, set); dec.Qty != 0 {
		t.Fatalf("above trigger should hold: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 103950, set); dec.Reason != "트레일링 매도" || dec.Qty != 2 {
		t.Fatalf("trailing sell at trigger: %+v", dec)
	}
}

// 트레일링 기준선 하한: 추적 폭이 커도 진입가 아래로 내려가지 않습니다.
func TestSellModeTrailingFloor(t *testing.T) {
	set := normalizeTrading(TradingSettings{
		Mode: "paper", SellMode: sellModeTrailing,
		TrailingActivationPct: 0.5, TrailingDropPct: 5,
	})
	pos := &Position{Symbol: "005930", Qty: 1, EntryPrice: 100000}
	// +0.5% 활성화 + 익절 검토 신호, 최고가 100,500, 기준선 계산값 95,475 -> 하한 진입가 100,000
	if dec, _ := evaluateExit(pos, 100500, set); dec.Reason != trailingActivationReason || !pos.TrailingActive {
		t.Fatalf("activation: %+v", dec)
	}
	pos.TrailingReviewDone = true
	if dec, _ := evaluateExit(pos, 100100, set); dec.Qty != 0 {
		t.Fatalf("above entry should hold: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 100000, set); dec.Reason != "트레일링 매도" {
		t.Fatalf("floor at entry price: %+v", dec)
	}
}

// 설정 정규화: 잘못된 방식은 전량거래, 파라미터 기본값/범위 제한, 저장 후 유지.
func TestSellModeSettingsNormalizeAndPersist(t *testing.T) {
	if got := normalizeTrading(TradingSettings{SellMode: "unknown"}).SellMode; got != sellModeFull {
		t.Fatalf("unknown mode = %s", got)
	}
	set := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, TrailingDropPct: 99})
	if set.TrailingDropPct != 5 || set.PartialTakeProfitPct != defaultPartialTakeProfitPct ||
		set.TrailingActivationPct != defaultTrailingActivationPct {
		t.Fatalf("param normalize: %+v", set)
	}

	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TradingSet: true, Trading: TradingSettings{
		Mode: "paper", SellMode: sellModePartial, PartialTakeProfitPct: 1.5,
	}}
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	loaded := s.loadConfig().settings()
	if loaded.SellMode != sellModePartial || loaded.PartialTakeProfitPct != 1.5 {
		t.Fatalf("persisted settings: %+v", loaded)
	}

	// 포지션 매도 상태(최고가·부분 매도·손절선·트레일링)도 저장 후 유지
	st := newState()
	st.Positions = []*Position{{
		Symbol: "005930", Qty: 3, EntryPrice: 100000,
		HighPrice: 104000, PartialSold: true, StopPrice: 100000, TrailingActive: true,
	}}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	p := s.loadState().findPosition("005930")
	if p == nil || p.HighPrice != 104000 || !p.PartialSold || p.StopPrice != 100000 || !p.TrailingActive {
		t.Fatalf("persisted position: %+v", p)
	}
}
