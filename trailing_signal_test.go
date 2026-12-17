package main

import "testing"

// 재현: 오전 매수 포지션이 +2%를 넘은 뒤 고점 대비 -1% 밀릴 때 매도 신호가 생기는지.
func TestReproTrailingSellSignal(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.RequireMuse = true
	pos := &Position{Symbol: "005930", Qty: 2, EntryPrice: 100000, Date: "2026-12-17", Mode: "live"}

	// +2.5% 도달: 트레일링 활성화만 되고 매도 신호는 없어야 함(설계)
	dec, _ := evaluateExit(pos, 102500, set)
	if !pos.TrailingActive {
		t.Fatal("+2.5%에서 트레일링이 활성화돼야 합니다")
	}
	if dec.Qty != 0 {
		t.Fatalf("활성화 시점에 매도 판정이 나오면 안 됩니다: %+v", dec)
	}
	// 고점 갱신 +3%
	dec, _ = evaluateExit(pos, 103000, set)
	if dec.Qty != 0 || pos.HighPrice != 103000 {
		t.Fatalf("고점 갱신 구간 매도 판정 오류: %+v high=%v", dec, pos.HighPrice)
	}
	// 고점 대비 -0.5%: 아직 매도 아님
	dec, _ = evaluateExit(pos, 102485, set)
	if dec.Qty != 0 {
		t.Fatalf("-0.5%%에서 매도 판정이 나오면 안 됩니다: %+v", dec)
	}
	// 고점 대비 -1.02%: 트레일링 매도 판정
	dec, _ = evaluateExit(pos, 101950, set)
	if dec.Reason != "트레일링 매도" || dec.Qty != 2 {
		t.Fatalf("고점 대비 -1%%에서 트레일링 매도 판정이 나와야 합니다: %+v", dec)
	}

	// gateSell: PendingSell 생성 + Muse 검토 대기
	dir := t.TempDir()
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	st.Positions = []*Position{pos}
	now := int64(1797480000)
	if e.gateSell(st, pos, 101950, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("Muse 검토 대기 중에는 즉시 매도하면 안 됩니다")
	}
	if st.PendingSell == nil || st.PendingSell.Reason != "트레일링 매도" {
		t.Fatalf("PendingSell이 생성돼야 합니다: %+v", st.PendingSell)
	}
	// 10분 경과: 기계 매도
	if !e.gateSell(st, pos, 101900, dec.Qty, dec.Reason, dec.Detail, set, now+601) {
		t.Fatal("검토 기한 초과 시 기계 매도가 실행돼야 합니다")
	}
}
