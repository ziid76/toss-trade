package main

import "testing"

// 활성화 시점 익절 검토: +2% 도달 시 검토 신호가 생기고, hold 후에는
// 재신호 억제 없이 고점 대비 -1% 기준선에서 매도 신호가 다시 발생합니다.
func TestTrailingActivationReviewFlow(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	set.RequireMuse = true
	pos := &Position{Symbol: "058470", Qty: 2, EntryPrice: 53900, Date: "2026-12-17", Mode: "live"}

	dir := t.TempDir()
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	st.Positions = []*Position{pos}
	now := int64(1797480000)

	// 고점 55,300원(+2.6%): 활성화 + 익절 검토 신호 생성, 즉시 매도 아님
	dec, _ := evaluateExit(pos, 55300, set)
	if !pos.TrailingActive || dec.Reason != trailingActivationReason || dec.Qty != 2 {
		t.Fatalf("activation review decision: %+v active=%v", dec, pos.TrailingActive)
	}
	if e.gateSell(st, pos, 55300, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("활성화 검토 대기 중에는 즉시 매도하면 안 됩니다")
	}
	if st.PendingSell == nil || st.PendingSell.Reason != trailingActivationReason {
		t.Fatalf("활성화 검토 PendingSell이 생성돼야 합니다: %+v", st.PendingSell)
	}
	if signals := s.loadSignals(); len(signals) != 1 || signals[0].Side != "SELL" {
		t.Fatalf("활성화 검토 시그널 기록 오류: %+v", signals)
	}
	// 검토 대기 중 다음 틱: 중복 신호 없이 계속 대기
	dec, _ = evaluateExit(pos, 55200, set)
	if dec.Reason != trailingActivationReason {
		t.Fatalf("검토 완료 전에는 활성화 판정이 이어져야 합니다: %+v", dec)
	}
	if e.gateSell(st, pos, 55200, dec.Qty, dec.Reason, dec.Detail, set, now+60) {
		t.Fatal("검토 대기 중 매도하면 안 됩니다")
	}
	if signals := s.loadSignals(); len(signals) != 1 {
		t.Fatalf("활성화 검토 신호가 중복 생성됐습니다: %+v", signals)
	}

	// Muse hold: 트레일링 계속, 재신호 억제 없음
	st.PendingSell.MuseAction = "hold"
	if e.gateSell(st, pos, 55200, dec.Qty, dec.Reason, dec.Detail, set, now+120) {
		t.Fatal("hold 판단 시 매도하면 안 됩니다")
	}
	if st.PendingSell != nil || !pos.TrailingReviewDone || pos.SellHoldUntil != 0 {
		t.Fatalf("hold 후 상태 오류: pending=%+v done=%v holdUntil=%d", st.PendingSell, pos.TrailingReviewDone, pos.SellHoldUntil)
	}
	// 기준선(55,300×0.99=54,747) 위: 신호 없음
	if dec, _ := evaluateExit(pos, 55000, set); dec.Qty != 0 {
		t.Fatalf("기준선 위에서는 신호가 없어야 합니다: %+v", dec)
	}
	// 기준선 도달: 억제 없이 곧바로 트레일링 매도 검토 신호
	dec, _ = evaluateExit(pos, 54700, set)
	if dec.Reason != "트레일링 매도" || dec.Qty != 2 {
		t.Fatalf("기준선 도달 시 트레일링 매도 판정: %+v", dec)
	}
	if e.gateSell(st, pos, 54700, dec.Qty, dec.Reason, dec.Detail, set, now+180) {
		t.Fatal("기준선 신호도 Muse 검토를 기다려야 합니다")
	}
	if st.PendingSell == nil || st.PendingSell.Reason != "트레일링 매도" {
		t.Fatalf("기준선 PendingSell이 생성돼야 합니다: %+v", st.PendingSell)
	}
	// 10분 경과: 기계 매도
	if !e.gateSell(st, pos, 54600, dec.Qty, dec.Reason, dec.Detail, set, now+180+601) {
		t.Fatal("검토 기한 초과 시 기계 매도가 실행돼야 합니다")
	}
}

// 이미 활성화된 기존 포지션(검토 완료 플래그 없음)도 첫 틱에 검토 신호가
// 한 번 발생하고, sell 판단이면 매도합니다.
func TestTrailingActivationReviewExistingPosition(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	set.RequireMuse = true
	pos := &Position{Symbol: "058470", Qty: 1, EntryPrice: 53900, HighPrice: 55300,
		TrailingActive: true, Date: "2026-12-17", Mode: "live"}
	e, s := testEngine(t)
	st := newState()
	st.Positions = []*Position{pos}
	now := int64(1797480000)

	dec, _ := evaluateExit(pos, 55200, set)
	if dec.Reason != trailingActivationReason {
		t.Fatalf("기존 활성화 포지션도 검토 신호가 필요합니다: %+v", dec)
	}
	if e.gateSell(st, pos, 55200, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("검토 대기 중 매도하면 안 됩니다")
	}
	if st.PendingSell == nil || len(s.loadSignals()) != 1 {
		t.Fatalf("검토 신호가 한 번 기록돼야 합니다: pending=%+v signals=%+v", st.PendingSell, s.loadSignals())
	}
	st.PendingSell.MuseAction = "sell"
	if !e.gateSell(st, pos, 55200, dec.Qty, dec.Reason, dec.Detail, set, now+60) {
		t.Fatal("Muse sell 판단 시 매도해야 합니다")
	}
}

// 활성화 검토도 10분 무검토 시 기계 매도(익절 확정)를 유지합니다.
func TestTrailingActivationReviewExpiry(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	set.RequireMuse = true
	pos := &Position{Symbol: "005930", Qty: 1, EntryPrice: 100000, Mode: "live"}
	e, _ := testEngine(t)
	st := newState()
	st.Positions = []*Position{pos}
	now := int64(1797480000)

	dec, _ := evaluateExit(pos, 102500, set)
	if e.gateSell(st, pos, 102500, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("검토 대기 중 매도하면 안 됩니다")
	}
	dec, _ = evaluateExit(pos, 102400, set)
	if !e.gateSell(st, pos, 102400, dec.Qty, dec.Reason, dec.Detail, set, now+601) {
		t.Fatal("활성화 검토 기한 초과 시 기계 매도가 실행돼야 합니다")
	}
}

// Muse 검토가 꺼진 기계 모드에서는 활성화만으로 익절하지 않고
// 트레일링을 이어가며, 기준선 도달 시 기존대로 기계 매도합니다.
func TestTrailingActivationReviewMechanicalMode(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	set.RequireMuse = false
	pos := &Position{Symbol: "005930", Qty: 1, EntryPrice: 100000, Mode: "live"}
	e, _ := testEngine(t)
	st := newState()
	st.Positions = []*Position{pos}
	now := int64(1797480000)

	dec, _ := evaluateExit(pos, 103000, set)
	if dec.Reason != trailingActivationReason {
		t.Fatalf("activation decision: %+v", dec)
	}
	if e.gateSell(st, pos, 103000, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("기계 모드에서 활성화만으로 매도하면 안 됩니다")
	}
	if !pos.TrailingReviewDone || st.PendingSell != nil {
		t.Fatalf("기계 모드 활성화 후 상태 오류: done=%v pending=%+v", pos.TrailingReviewDone, st.PendingSell)
	}
	dec, _ = evaluateExit(pos, 101900, set) // 고점 103,000 대비 -1% 아래
	if dec.Reason != "트레일링 매도" {
		t.Fatalf("trigger decision: %+v", dec)
	}
	if !e.gateSell(st, pos, 101900, dec.Qty, dec.Reason, dec.Detail, set, now+60) {
		t.Fatal("기계 모드 기준선 도달 시 매도해야 합니다")
	}
}

// 다른 종목의 매도 검토가 대기 중이면 활성화 신호가 이를 덮어쓰지 않습니다.
func TestTrailingActivationReviewAlongsideOtherPending(t *testing.T) {
	set := defaultTrading()
	set.SellMode = sellModeTrailing
	set.TrailingPartialPct = floatPtr(0) // 분할 익절은 TestTrailingPartialSell에서 봅니다
	set.RequireMuse = true
	pos := &Position{Symbol: "058470", Qty: 1, EntryPrice: 53900, Mode: "live"}
	e, s := testEngine(t)
	st := newState()
	st.Positions = []*Position{pos}
	st.PendingSell = &PendingSell{ID: "sell-other", Symbol: "005930", Reason: "트레일링 매도",
		CreatedAt: 1797480000, ExpiresAt: 1797480600}
	now := int64(1797480000)

	dec, _ := evaluateExit(pos, 55300, set)
	if e.gateSell(st, pos, 55300, dec.Qty, dec.Reason, dec.Detail, set, now) {
		t.Fatal("다른 종목 검토 대기 중 매도하면 안 됩니다")
	}
	if st.sellByID("sell-other") == nil || len(st.sells()) != 2 || len(s.loadSignals()) != 1 {
		t.Fatalf("다른 종목 PendingSell을 덮어쓰면 안 됩니다: %+v", st.PendingSell)
	}
	// 다음 틱에서도 두 요청이 중복 없이 유지된다.
	dec, _ = evaluateExit(pos, 55300, set)
	if e.gateSell(st, pos, 55300, dec.Qty, dec.Reason, dec.Detail, set, now+60) {
		t.Fatal("검토 대기 중 매도하면 안 됩니다")
	}
	if len(st.sells()) != 2 || len(s.loadSignals()) != 1 || st.PendingSell == nil || st.PendingSell.Reason != trailingActivationReason {
		t.Fatalf("활성화 신호 누락: %+v", st.PendingSell)
	}
}
