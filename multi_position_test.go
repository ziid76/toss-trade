package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 구버전 단일 포지션 상태 파일(position 필드만)이 목록으로 마이그레이션되는지 확인합니다.
func TestLegacyStateMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"date":"2026-12-14","position":{"symbol":"012330","qty":1,"entry_price":381000,"entry_time":1,"date":"2026-12-14","mode":"live"}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := s.loadState()
	if len(st.positions()) != 1 || st.positions()[0].Symbol != "012330" {
		t.Fatalf("migration failed: %+v", st.positions())
	}
	if st.investedAmount() != 381000 {
		t.Fatalf("invested = %v", st.investedAmount())
	}
}

// 잔여 한도 안에서 두 번째 종목을 추가 보유하고, 하나만 청산해도 나머지가 남는지 확인합니다.
func TestMultiPositionBuySell(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()

	e.finalizeBuy(st, "012330", "paper", "", 1, 500000) // 고가 종목 1주, 절반 남음
	e.finalizeBuy(st, "005930", "paper", "", 2, 180000) // 잔여 한도로 추가 진입
	if len(st.positions()) != 2 {
		t.Fatalf("positions = %d", len(st.positions()))
	}
	if st.investedAmount() != 860000 {
		t.Fatalf("invested = %v", st.investedAmount())
	}
	if st.TradesToday != 2 {
		t.Fatalf("trades = %d", st.TradesToday)
	}

	e.finalizeSell(st, "012330", "익절 (모의)", 1, 510000, 0, 0)
	if len(st.positions()) != 1 || st.findPosition("005930") == nil {
		t.Fatalf("after sell: %+v", st.positions())
	}
	if st.investedAmount() != 360000 {
		t.Fatalf("invested after sell = %v", st.investedAmount())
	}

	// 저장 후 다시 읽어도 목록이 유지되고, 구버전 position 필드에는 첫 포지션이 복사됩니다.
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	reloaded := s.loadState()
	if len(reloaded.positions()) != 1 || reloaded.Position == nil || reloaded.Position.Symbol != "005930" {
		t.Fatalf("reload: %+v / %+v", reloaded.positions(), reloaded.Position)
	}
}
