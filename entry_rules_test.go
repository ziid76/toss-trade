package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStopLossReentryRule(t *testing.T) {
	set := defaultTrading()
	st := newState()
	var logs []string
	logf := func(m string) { logs = append(logs, m) }
	now := int64(1000000)

	// 첫 손절: 60분 쿨다운, 재진입은 아직 허용
	applyStopLossReentryRule(st, "267260", set, now, logf, "HD현대일렉트릭(267260)")
	if st.Cooldown["267260"] != now+3600 {
		t.Fatalf("cooldown = %d, want %d", st.Cooldown["267260"], now+3600)
	}
	if stopLossReentryBlocked(st, "267260", set) {
		t.Fatal("first stop-loss must still allow one reentry")
	}
	// 두 번째 손절: 당일 재진입 금지
	applyStopLossReentryRule(st, "267260", set, now+7200, logf, "HD현대일렉트릭(267260)")
	if !stopLossReentryBlocked(st, "267260", set) {
		t.Fatal("second stop-loss must block reentry for the day")
	}
	if stopLossReentryBlocked(st, "005930", set) {
		t.Fatal("other symbol must not be blocked")
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "60분 쿨다운") || !strings.Contains(joined, "당일 재진입을 금지") {
		t.Fatalf("logs missing rule messages: %s", joined)
	}
}

func TestStopLossReasonDetection(t *testing.T) {
	for _, r := range []string{"손절", "손절 (모의)", "본전 손절", "본전 손절 (모의)"} {
		if !isStopLossReason(r) {
			t.Fatalf("%q must be stop-loss", r)
		}
	}
	for _, r := range []string{"익절", "트레일링 매도", "부분 익절", "15:15 강제 청산", "전일 포지션 청산"} {
		if isStopLossReason(r) {
			t.Fatalf("%q must not be stop-loss", r)
		}
	}
}

func TestEntryRuleSettingsDefaultsAndCompat(t *testing.T) {
	// 구버전 설정 JSON(새 필드 없음) → 기본값
	var old TradingSettings
	if err := json.Unmarshal([]byte(`{"mode":"paper","budget":1000000}`), &old); err != nil {
		t.Fatal(err)
	}
	n := normalizeTrading(old)
	if n.stopLossCooldownMin() != 60 || n.stopLossReentryLimit() != 1 || n.avg30DeviationCap() != 0.01 {
		t.Fatalf("defaults wrong: %d %d %v", n.stopLossCooldownMin(), n.stopLossReentryLimit(), n.avg30DeviationCap())
	}
	// 0 설정은 기본값으로 바뀌지 않음(재진입 0회 = 손절 후 재진입 금지)
	zero := 0
	n2 := normalizeTrading(TradingSettings{StopLossCooldownMin: &zero, StopLossReentryLimit: &zero, Avg30DeviationCapPct: 2.5})
	if n2.stopLossReentryLimit() != 0 || n2.avg30DeviationCap() != 0.025 {
		t.Fatalf("explicit values not kept: %d %v", n2.stopLossReentryLimit(), n2.avg30DeviationCap())
	}
	st := newState()
	applyStopLossReentryRule(st, "005930", n2, 1000, func(string) {}, "삼성전자")
	if !stopLossReentryBlocked(st, "005930", n2) {
		t.Fatal("limit 0 must block reentry after first stop-loss")
	}
	// 구버전 상태 JSON 호환
	var stOld State
	if err := json.Unmarshal([]byte(`{"date":"2026-12-16","cooldown":{}}`), &stOld); err != nil {
		t.Fatal(err)
	}
	if stopLossReentryBlocked(&stOld, "005930", n) {
		t.Fatal("old state must not block")
	}
}

func TestOpeningExtensionWindow(t *testing.T) {
	set := defaultTrading()
	for _, row := range []struct {
		at  string
		dev float64
		ok  bool
	}{
		{"2026-12-30 09:15", .012, false}, {"2026-12-30 09:16", .01, false},
		{"2026-12-30 09:16", .01001, true}, {"2026-12-30 09:59", .015, true},
		{"2026-12-30 09:30", .015001, false}, {"2026-12-30 10:00", .012, false},
		{"2027-01-04 09:30", .012, false}, {"2027-01-04 10:16", .012, true},
		{"2026-12-25 09:30", .012, false},
	} {
		if got := set.openingExtension(krxTime(t, row.at).Unix(), row.dev); got != row.ok {
			t.Fatal(row, got)
		}
	}
	for _, cap := range []float64{.8, 1.2, 2} {
		set.Avg30DeviationCapPct = cap
		if set.openingEnabled() {
			t.Fatal("changed explicit cap", cap)
		}
	}
	set = defaultTrading()
	set.DisableOpeningExtension = true
	if set.openingEnabled() {
		t.Fatal("disabled")
	}
	set = defaultTrading()
	set.SkipBuyReview = true
	if set.openingEnabled() {
		t.Fatal("no AI")
	}
	set = defaultTrading()
	set.MinRelVolume = floatPtr(.9)
	if openingStrength(.99, 1, 1, set) || openingStrength(1, 0, 1, set) || openingStrength(1, 1, -1, set) || !openingStrength(1, 1, 1, set) {
		t.Fatal("strength")
	}
	set.MinRelVolume = floatPtr(1.2)
	if openingStrength(1.1, 1, 1, set) {
		t.Fatal("configured minimum")
	}
}
