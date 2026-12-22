package main

import (
	"strings"
	"testing"
	"time"
)

func TestStrictVerdict(t *testing.T) {
	q := func(v map[string]float64) *Indicators { return &Indicators{Values: v} }
	if v, _ := strictVerdict(q(map[string]float64{"rs15_pp": 0.7, "vs_vwap_pct": 0.1}), 0.6, 0); v != "pass" {
		t.Fatal(v)
	}
	if v, note := strictVerdict(q(map[string]float64{"rs15_pp": 0.2, "vs_vwap_pct": 0.1}), 0.6, 0); v != "fail" || !strings.Contains(note, "시장 대비 강도") {
		t.Fatal(v, note)
	}
	if v, note := strictVerdict(q(map[string]float64{"rs15_pp": 0.7}), 0.6, 0); v != "unknown" || !strings.Contains(note, "VWAP 대비 없음") {
		t.Fatal(v, note)
	}
	if v, _ := strictVerdict(q(map[string]float64{"rs15_pp": 0.1}), 0.6, 0); v != "fail" { // 미달이 있으면 누락보다 우선
		t.Fatal(v)
	}
	if v, _ := strictVerdict(nil, 0.6, 0); v != "unknown" {
		t.Fatal(v)
	}
}

func TestForwardOf(t *testing.T) {
	sig := &SignalRecord{SignalPrice: 100, CreatedAt: 1000}
	path := [][2]float64{{940, 99}, {1000, 100}, {1060, 100.5}, {1300, 100.2}, {1900, 99.5}, {2800, 98.8}, {4600, 101.5}, {5000, 101}}
	f := forwardOf(sig, path)
	near := func(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }
	// 60분 창은 목표 시각(4600)까지 포함합니다.
	if !near(f.At[5], 0.2) || f.FirstHit != "down" || !near(*f.Close, 1) || !near(*f.MFE60, 1.5) || !near(*f.MAE60, -1.2) || !near(*f.MFE, 1.5) {
		t.Fatalf("%+v mfe60=%v mae60=%v", f, *f.MFE60, *f.MAE60)
	}
	if !near(f.At[15], -0.5) || !near(f.At[30], -1.2) || !near(f.At[60], 1.5) {
		t.Fatal(f.At)
	}
	gap := forwardOf(sig, [][2]float64{{1000, 100}, {1700, 101}}) // 15분 목표 1900, 1700 뒤 표본 없음
	if _, ok := gap.At[15]; ok || gap.FirstHit != "up" {
		t.Fatalf("%+v", gap)
	}
	if f := forwardOf(sig, nil); f.Close != nil {
		t.Fatal("no path")
	}
}

// 리포트: 경로 파일로 계산하고, 승인/거절·강화 조건·지표 구간별로 나눕니다(REST·MCP 공통).
func TestSignalQualityReport(t *testing.T) {
	srv, s := apiServer(t)
	day := time.Now().In(kst).Format("2006-01-02")
	base := time.Now().Unix() - 7200
	ind := func(rs, vw float64) *Indicators {
		return &Indicators{Values: map[string]float64{"rs15_pp": rs, "vs_vwap_pct": vw, "rvol5": 1.2}}
	}
	s.saveSignals([]*SignalRecord{
		{ID: "a", Date: day, Symbol: "005930", Side: "BUY", SignalPrice: 100, CreatedAt: base, Momentum: 0.004, FinalDecision: "approve", Mode: "live", Indicators: ind(0.1, -0.2)},
		{ID: "b", Date: day, Symbol: "000660", Side: "BUY", SignalPrice: 200, CreatedAt: base + 60, Momentum: 0.009, FinalDecision: "reject", Mode: "live", Indicators: ind(0.8, 0.3)},
		{ID: "c", Date: day, Symbol: "035420", Side: "BUY", SignalPrice: 50, CreatedAt: base, Mode: "live"},
		{ID: "s", Date: day, Symbol: "005930", Side: "SELL", SignalPrice: 100, CreatedAt: base},
	})
	paths := signalPaths{}
	for i := int64(0); i <= 70; i++ {
		at := float64(base + i*60)
		paths["a"] = append(paths["a"], [2]float64{at, 100 - float64(i)*0.03})      // 꾸준히 하락
		paths["b"] = append(paths["b"], [2]float64{at + 60, 200 + float64(i)*0.02}) // +0.7%까지: ±1% 미도달
	}
	writeJSONAtomic(s.pathFile(day), paths)

	w, out := apiGet(srv, "/toss-proxy/api/signal_quality?rows=true", "analysis-token-secret")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	all := out["all"].(map[string]any)
	if all["signals"].(float64) != 2 || out["signalsWithoutPath"].(float64) != 1 {
		t.Fatalf("%v", out)
	}
	fh := all["firstHit"].(map[string]any)
	if fh["up"].(float64) != 0 || fh["down"].(float64) != 1 || fh["none"].(float64) != 1 {
		t.Fatalf("firstHit %v", fh)
	}
	groups := out["groups"].(map[string]any)
	strict := groups["strictFilter"].(map[string]any)
	if strict["pass"].(map[string]any)["signals"].(float64) != 1 || strict["fail"].(map[string]any)["signals"].(float64) != 1 {
		t.Fatalf("strict %v", strict)
	}
	dec := groups["decision"].(map[string]any)
	if dec["approve"].(map[string]any)["ret60m"].(map[string]any)["avgPct"].(float64) != -1.8 {
		t.Fatalf("approve %v", dec["approve"])
	}
	if mom := groups["momentum15mPct"].(map[string]any); mom["<0.5"] == nil || mom["0.7~1.0"] == nil {
		t.Fatalf("momentum %v", mom)
	}
	if rows := out["rows"].([]any); len(rows) != 2 {
		t.Fatalf("rows %v", rows)
	}
	// 기준을 바꿔 가정해 볼 수 있습니다: rs15 하한 0이면 a는 VWAP만 미달.
	_, out = apiGet(srv, "/toss-proxy/api/signal_quality?minRs15=0", "analysis-token-secret")
	if out["strictFilter"].(map[string]any)["minRs15pp"].(float64) != 0 {
		t.Fatalf("%v", out["strictFilter"])
	}
	if w, _ := apiGet(srv, "/toss-proxy/api/signal_quality?minRs15=abc", "analysis-token-secret"); w.Code != 400 {
		t.Fatal("bad number accepted", w.Code)
	}
	_, mcp := mcpCall(srv, "analysis-token-secret", `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
	if !strings.Contains(toolNames(mcp), "get_signal_quality") {
		t.Fatal(toolNames(mcp))
	}
}

// 매수 신호를 기록할 때 강화 조건 모의 판정을 함께 남깁니다(진입에는 영향 없음).
func TestRecordSignalStrictVerdict(t *testing.T) {
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	e.recordSignal(&SignalRecord{ID: "x", Date: "2026-12-22", Symbol: "005930", Side: "BUY", SignalPrice: 100,
		Indicators: &Indicators{Values: map[string]float64{"rs15_pp": 0.1, "vs_vwap_pct": 0.5}}})
	sig := s.loadSignals()[0]
	if sig.Strict != "fail" || !strings.Contains(sig.StrictNote, "시장 대비 강도 +0.10%p") {
		t.Fatalf("%+v", sig)
	}
}
