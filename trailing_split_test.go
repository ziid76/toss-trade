package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 2026-12-22 마크로젠: 31주 @ 20,850원, 21,450원(+2.88%)에서 트레일링 활성화 검토 → 매도.
// 분할 익절이면 15주만 팔고 16주는 모델 검토 없이 넓힌 기준선(-1.5%)으로 따라갑니다.
func TestTrailingPartialSell(t *testing.T) {
	set := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, RequireMuse: true})
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	pos := &Position{Symbol: "038290", Qty: 31, EntryPrice: 20850, Date: "2026-12-22", Mode: "live"}
	st.Positions = []*Position{pos}
	now := int64(1797908942)

	dec, _ := evaluateExit(pos, 21450, set)
	if dec.Reason != trailingActivationReason || dec.Qty != 15 || !strings.Contains(dec.Detail, "31주 중 15주만 매도") || !strings.Contains(dec.Detail, "확보 수익률") {
		t.Fatalf("activation review must sell half: %+v", dec)
	}
	if e.gateSell(st, pos, 21450, dec.Qty, dec.Reason, dec.Detail, set, now) || st.PendingSell == nil {
		t.Fatal("review must wait")
	}
	st.PendingSell.MuseAction = "sell"
	if !e.gateSell(st, pos, 21450, dec.Qty, dec.Reason, dec.Detail, set, now+60) {
		t.Fatal("sell verdict must sell")
	}
	e.finalizeSell(st, pos.Symbol, trailingActivationReason, 15, 21866, 0, 0)
	if pos.Qty != 16 || !pos.PartialSold || !pos.TrailingReviewDone || st.findPosition("038290") == nil {
		t.Fatalf("remainder state: %+v", pos)
	}
	// 잔여분: 최고가 21,900원 → 기준선 21,571.5원. 더 올라도 재검토 없이 따라갑니다.
	if dec, _ := evaluateExit(pos, 21900, set); dec.Qty != 0 {
		t.Fatalf("remainder above line: %+v", dec)
	}
	if dec, _ := evaluateExit(pos, 22300, set); dec.Qty != 0 || pos.ReviewCount != 0 { // +6.95%: 재검토 없음
		t.Fatalf("remainder must not be re-reviewed: %+v count=%d", dec, pos.ReviewCount)
	}
	if dec, _ := evaluateExit(pos, 22000, set); dec.Qty != 0 { // 기준선 22,300×0.985=21,965.5 위
		t.Fatalf("remainder above widened line: %+v", dec)
	}
	dec, _ = evaluateExit(pos, 21960, set)
	if dec.Reason != trailingRestReason || dec.Qty != 16 {
		t.Fatalf("remainder line: %+v", dec)
	}
	if periodicEnabled(set, pos, time.Unix(now, 0).In(kst)) {
		t.Fatal("periodic review must skip the remainder")
	}
	if !e.gateSell(st, pos, 21960, dec.Qty, dec.Reason, dec.Detail, set, now+600) {
		t.Fatal("remainder sell must be mechanical")
	}

	// 1주 보유는 나눌 수 없어 전량, 분할을 끄면 전량.
	one := &Position{Symbol: "000001", Qty: 1, EntryPrice: 100}
	if dec, _ := evaluateExit(one, 103, set); dec.Qty != 1 {
		t.Fatalf("single share: %+v", dec)
	}
	off := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, TrailingPartialPct: floatPtr(0)})
	full := &Position{Symbol: "000002", Qty: 31, EntryPrice: 20850}
	if dec, _ := evaluateExit(full, 21450, off); dec.Qty != 31 {
		t.Fatalf("partial off: %+v", dec)
	}
	if q := trailingReviewQty(&Position{Qty: 3}, normalizeTrading(TradingSettings{TrailingPartialPct: floatPtr(90)})); q != 2 {
		t.Fatalf("90%% of 3 must keep one share: %d", q)
	}
}

// 급등 직후 지표가 이전 분봉 기준이면 그 움직임이 담긴 분봉이 나올 때까지 검토를 미룹니다.
func TestTrailingReviewWaitsForFreshBar(t *testing.T) {
	set := normalizeTrading(TradingSettings{SellMode: sellModeTrailing, RequireMuse: true})
	s, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{store: s}
	st := newState()
	pos := &Position{Symbol: "038290", Qty: 31, EntryPrice: 20850, Mode: "live"}
	st.Positions = []*Position{pos}
	now := int64(1797909002) // 12:10:02
	minute := now / 60 * 60
	s.quant.Store(pos.Symbol, &Indicators{At: now - 60, Bar: minute - 120, Values: map[string]float64{"close": 20700}})

	dec, _ := evaluateExit(pos, 21450, set)
	if e.gateSell(st, pos, 21450, dec.Qty, dec.Reason, dec.Detail, set, now) || st.PendingSell != nil || pos.ReviewWait != now {
		t.Fatalf("stale indicators must delay the review: pending=%+v wait=%d", st.PendingSell, pos.ReviewWait)
	}
	if e.gateSell(st, pos, 21450, dec.Qty, dec.Reason, dec.Detail, set, now+30) || st.PendingSell != nil {
		t.Fatal("still waiting for the bar")
	}
	// 12:09 분봉(급등 포함)이 반영된 표본이 들어오면 검토를 엽니다.
	s.quant.Store(pos.Symbol, &Indicators{At: now + 58, Bar: minute - 60, Values: map[string]float64{"close": 21400}})
	if e.gateSell(st, pos, 21450, dec.Qty, dec.Reason, dec.Detail, set, now+60) || st.PendingSell == nil || pos.ReviewWait != 0 {
		t.Fatalf("fresh bar must open the review: pending=%+v wait=%d", st.PendingSell, pos.ReviewWait)
	}

	// 새 표본이 오지 않아도 최대 대기 후에는 검토를 엽니다.
	st2 := newState()
	p2 := &Position{Symbol: "038291", Qty: 31, EntryPrice: 20850, Mode: "live"}
	st2.Positions = []*Position{p2}
	s.quant.Store(p2.Symbol, &Indicators{At: now - 60, Bar: minute - 120, Values: map[string]float64{"close": 20700}})
	dec, _ = evaluateExit(p2, 21450, set)
	e.gateSell(st2, p2, 21450, dec.Qty, dec.Reason, dec.Detail, set, now)
	if e.gateSell(st2, p2, 21450, dec.Qty, dec.Reason, dec.Detail, set, now+reviewWaitMax-1) || st2.PendingSell != nil {
		t.Fatal("must wait up to the limit")
	}
	if e.gateSell(st2, p2, 21450, dec.Qty, dec.Reason, dec.Detail, set, now+reviewWaitMax) || st2.PendingSell == nil {
		t.Fatal("must open the review after the limit")
	}

	// 지표와 현재가가 가까우면 기다리지 않습니다.
	st3 := newState()
	p3 := &Position{Symbol: "038292", Qty: 31, EntryPrice: 20850, Mode: "live"}
	st3.Positions = []*Position{p3}
	s.quant.Store(p3.Symbol, &Indicators{At: now - 30, Bar: minute - 120, Values: map[string]float64{"close": 21400}})
	dec, _ = evaluateExit(p3, 21450, set)
	if e.gateSell(st3, p3, 21450, dec.Qty, dec.Reason, dec.Detail, set, now) || st3.PendingSell == nil || p3.ReviewWait != 0 {
		t.Fatal("fresh indicators must not delay")
	}
}

// 트레일링 검토 요청에는 보유 기본 지침, 확보 수익률, 지표 시차 경고가 들어갑니다.
func TestTrailingReviewPromptInput(t *testing.T) {
	var sent map[string]any
	client := &http.Client{Transport: mockGPT(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &sent)
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	ps := PendingSell{Symbol: "038290", Price: 21450, EntryPrice: 20850, HighPrice: 21450, Qty: 15,
		Reason: trailingActivationReason, Detail: "매도 기준선 21,236원(확보 수익률 +1.85%) - 31주 중 15주만 매도",
		Indicators: &Indicators{Values: map[string]float64{"close": 20700, "roc1_pct": -0.72, "rvol5": 0.07}}}
	requestSellOpinion(client, gptSettings{Key: "sk-test", Model: "gpt-6-luna"}, ps)
	if sent["instructions"] != trailingReviewInstructions {
		t.Fatalf("instructions: %v", sent["instructions"])
	}
	var input map[string]any
	json.Unmarshal([]byte(sent["input"].(string)), &input)
	note, _ := input["indicator_note"].(string)
	if !strings.Contains(note, "+3.62%") || input["price_vs_bar_close_pct"] != "+3.62%" || !strings.Contains(input["holding_context"].(string), "확보 수익률") {
		t.Fatalf("input: %v", input)
	}
	// 지표가 현재가와 맞으면 경고가 없습니다.
	ps.Indicators.Values["close"] = 21430
	requestSellOpinion(client, gptSettings{Key: "sk-test", Model: "gpt-6-luna"}, ps)
	input = nil
	json.Unmarshal([]byte(sent["input"].(string)), &input)
	if _, ok := input["indicator_note"]; ok {
		t.Fatalf("no note expected: %v", input)
	}
}
