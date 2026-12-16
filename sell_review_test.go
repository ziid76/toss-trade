package main

import (
	"testing"
	"time"
)

func testEngine(t *testing.T) (*engine, *store) {
	t.Helper()
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &engine{store: s}, s
}

func TestGateSellTrailingWaitsForMuse(t *testing.T) {
	e, s := testEngine(t)
	set := defaultTrading()
	set.RequireMuse = true
	set.SellMode = sellModeTrailing
	pos := &Position{Symbol: "005930", Qty: 2, EntryPrice: 100000, HighPrice: 103000, Mode: "paper"}
	st := newState()
	st.Positions = []*Position{pos}
	now := time.Now().Unix()

	// 첫 트레일링 신호: GPT 기록 + Muse 검토 대기로 매도 보류
	if e.gateSell(st, pos, 101900, 2, "트레일링 매도", "", set, now) {
		t.Fatal("첫 매도 신호에서 바로 매도하면 안 됩니다")
	}
	if st.PendingSell == nil {
		t.Fatal("PendingSell이 기록돼야 합니다")
	}
	signals := s.loadSignals()
	if len(signals) != 1 || signals[0].Side != "SELL" || signals[0].QtyEst != 2 {
		t.Fatalf("매도 시그널 기록 오류: %+v", signals)
	}
	// 대기 중 재호출도 보류
	if e.gateSell(st, pos, 101800, 2, "트레일링 매도", "", set, now+60) {
		t.Fatal("검토 대기 중 매도하면 안 됩니다")
	}
	// Muse sell 승인 시 실행
	st.PendingSell.MuseAction = "sell"
	if !e.gateSell(st, pos, 101800, 2, "트레일링 매도", "", set, now+120) {
		t.Fatal("Muse sell 승인 시 매도해야 합니다")
	}
}

func TestGateSellHoldSuppressesUntilNewHigh(t *testing.T) {
	e, _ := testEngine(t)
	set := defaultTrading()
	set.RequireMuse = true
	pos := &Position{Symbol: "005930", Qty: 1, EntryPrice: 100000, HighPrice: 103000, Mode: "paper"}
	st := newState()
	st.Positions = []*Position{pos}
	now := time.Now().Unix()
	e.gateSell(st, pos, 101900, 1, "트레일링 매도", "", set, now)
	st.PendingSell.MuseAction = "hold"
	if e.gateSell(st, pos, 101900, 1, "트레일링 매도", "", set, now+60) {
		t.Fatal("hold 판단 시 매도하면 안 됩니다")
	}
	if st.PendingSell != nil || pos.SellHoldUntil == 0 {
		t.Fatal("hold 후 억제 상태가 기록돼야 합니다")
	}
	// 억제 중 같은 가격대에서는 재신호 없음
	if e.gateSell(st, pos, 101900, 1, "트레일링 매도", "", set, now+120) {
		t.Fatal("억제 중 재신호하면 안 됩니다")
	}
	if st.PendingSell != nil {
		t.Fatal("억제 중 새 PendingSell이 생기면 안 됩니다")
	}
	// 새 고점 이후에는 다시 신호 발생(검토 대기)
	pos.HighPrice = 104000
	if e.gateSell(st, pos, 102900, 1, "트레일링 매도", "", set, now+180) {
		t.Fatal("새 신호는 검토를 기다려야 합니다")
	}
	if st.PendingSell == nil {
		t.Fatal("새 고점 후 재신호가 기록돼야 합니다")
	}
}

func TestGateSellMechanicalAndExpiry(t *testing.T) {
	e, _ := testEngine(t)
	set := defaultTrading()
	set.RequireMuse = true
	pos := &Position{Symbol: "005930", Qty: 1, EntryPrice: 100000, HighPrice: 100000, Mode: "paper"}
	st := newState()
	st.Positions = []*Position{pos}
	now := time.Now().Unix()
	// 손절은 판단 대기 없이 즉시 실행
	if !e.gateSell(st, pos, 98700, 1, "손절", "", set, now) {
		t.Fatal("손절은 기계적으로 실행돼야 합니다")
	}
	// 트레일링 검토 기한 초과 시 기계적 실행
	st.PendingSell = &PendingSell{ID: "sell-test", Symbol: "005930", Price: 101900, EntryPrice: 100000, Qty: 1, Reason: "트레일링 매도", CreatedAt: now - 700, ExpiresAt: now - 100}
	if !e.gateSell(st, pos, 101800, 1, "트레일링 매도", "", set, now) {
		t.Fatal("검토 기한 초과 시 기계적으로 매도해야 합니다")
	}
}

func TestReviewActionMuseDecides(t *testing.T) {
	_, s := testEngine(t)
	now := time.Now().Unix()
	p := &PendingDecision{ID: "dec-test", Symbol: "005930", Price: 100000, QtyEst: 2, Mode: "live", CreatedAt: now, ExpiresAt: now + 1200, TwoStage: true}
	rows := comparisons{{ID: p.ID, Symbol: p.Symbol, SignalPrice: p.Price, QtyEst: 2, Created: now, Mode: "live", Model: "gpt-6-luna", Side: "BUY", opinion: opinion{"reject", "위험"}}}
	s.saveComparisons(rows)
	// Muse 판단 전에는 대기(백업 모드 아님)
	if got := s.reviewAction(p, now); got != "" {
		t.Fatalf("Muse 판단 전 대기해야 합니다: %q", got)
	}
	// GPT가 reject여도 Muse approve가 최종 결정
	rows = s.comparisons()
	rows[0].Muse = "approve"
	rows[0].MuseReason = "방향성 확인"
	s.saveComparisons(rows)
	if got := s.reviewAction(p, now); got != "approve" {
		t.Fatalf("Muse 승인이 최종 결정이어야 합니다: %q", got)
	}
	judgments := s.loadModelJudgments()
	found := map[string]bool{}
	for _, j := range judgments {
		found[j.Model+"/"+j.Action+"/"+j.Side] = true
		if j.SignalPrice != 100000 || j.Qty != 2 {
			t.Fatalf("판단 기록에 시그널 금액·수량이 있어야 합니다: %+v", j)
		}
	}
	if !found["gpt-6-luna/reject/BUY"] || !found["muse/approve/BUY"] {
		t.Fatalf("모델별 판단이 모두 기록돼야 합니다: %v", found)
	}
}

func TestUpdateSignalResultPnL(t *testing.T) {
	e, s := testEngine(t)
	e.recordSignal(&SignalRecord{ID: "dec-pnl", Date: "2026-12-16", Symbol: "005930", Side: "BUY", SignalPrice: 100000, QtyEst: 2, Outcome: "PENDING"})
	s.updateSignalResult("dec-pnl", "approve", 3500, true)
	signals := s.loadSignals()
	if len(signals) != 1 || signals[0].FinalDecision != "approve" || !signals[0].HasResult || signals[0].ResultPnL != 3500 {
		t.Fatalf("시그널 결과 기록 오류: %+v", signals)
	}
}
