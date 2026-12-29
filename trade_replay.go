package main

import (
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
	"time"
)

// The comparison is reconstructed from immutable inputs, without a second
// trading account, order queue, or dashboard-triggered model requests.
type tradeComparison struct {
	ID, Mode          string
	Qty               int64
	ActualPnL, SimPnL *float64
	Status, Note      string
	Events            []stockEvent
	Stops             [][2]float64
}

type replayQuote struct {
	T, Qt  int64
	S      string
	P, Hi  float64
	IndAge int64 `json:"ind_age"`
	Ind    struct {
		ATR  float64 `json:"atr_pct"`
		RVOL float64 `json:"rvol5"`
	}
}

// Snapshot only numeric strategy inputs. A later settings change must not
// rewrite an earlier comparison. Pre-deployment days have no snapshot.
type replayRules struct {
	Activation, Drop, Loss, Protection, ATRMult, MinStop float64
	LossWon                                              int64
	EntryEnd                                             string
}

func replaySettings(t TradingSettings) replayRules {
	return replayRules{Activation: t.TrailingActivationPct, Drop: t.TrailingDropPct, Loss: -100 * t.stopLossRate(), Protection: t.profitProtectRate() * 100, ATRMult: t.StopAtrMult, MinStop: t.stopLossMinPct(), LossWon: t.StopLossAmount, EntryEnd: t.entryEndHM()}
}

func (s *store) observeReplay(now time.Time) {
	defer func() {
		if err := recover(); err != nil {
			log.Printf("모의 비교 수집 중단: %v", err)
		}
	}()
	if !krxDay(now).beforeForce(now) {
		return
	}
	path := s.path("replay-rules-" + now.Format(time.DateOnly) + ".json")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		var cfg Config
		if s.flowRead("config.json", &cfg) && cfg.TradingSet {
			if err := writeJSONAtomic(path, replaySettings(cfg.settings())); err != nil {
				log.Printf("모의 비교 설정 저장 실패: %v", err)
			}
		}
	}
	s.reviewFlow(now)
}

func (s *store) compareTimeline(day string, charts map[string]*stockTimeline, paths map[string][]replayQuote, trades []todayTradeView, signals []*SignalRecord) {
	start, err := time.ParseInLocation(time.DateOnly, day, kst)
	if err != nil {
		return
	}
	var rules replayRules
	source := "조회일 최초 저장 설정"
	if !readJSON(s.path("replay-rules-"+day+".json"), &rules) || rules.Drop <= 0 || rules.Activation <= 0 || rules.Loss <= 0 {
		var cfg Config
		s.flowRead("config.json", &cfg)
		rules = replaySettings(cfg.settings())
		source = "과거 설정 미저장 · 조회 시 설정"
	}
	buys := map[string]*SignalRecord{}
	exits := map[string]map[int64]flowVote{}
	votes := s.flowVotes(day)
	for _, sig := range signals {
		if sig == nil || sig.Date != day || sig.ID == "" {
			continue
		}
		if sig.Side != "SELL" {
			buys[sig.ID] = sig
			continue
		}
		if v, ok := votes[sig.ID]; ok && sig.EntryID != "" {
			if exits[sig.EntryID] == nil {
				exits[sig.EntryID] = map[int64]flowVote{}
			}
			exits[sig.EntryID][sig.CreatedAt/60] = v
		}
	}
	for sym, path := range paths {
		// First observation per minute only. An administrative tick must not
		// count as an additional minute of trend confirmation.
		sort.SliceStable(path, func(i, j int) bool { return path[i].T < path[j].T })
		clean := path[:0]
		for _, q := range path {
			if n := len(clean); n > 0 && (clean[n-1].T/60 == q.T/60 || clean[n-1].Qt >= q.Qt) {
				continue
			}
			clean = append(clean, q)
		}
		paths[sym] = clean
	}
	session := krxDay(start)
	for _, t := range trades {
		c := charts[t.Symbol]
		if c == nil {
			continue
		}
		r := tradeReplay{tradeComparison: tradeComparison{ID: t.ID, Mode: t.Mode, Qty: t.Qty}, midnight: start.Unix(), rules: rules,
			force: session.force().Unix(), path: paths[t.Symbol], t: t, exitVotes: exits[t.EntryID]}
		if t.Status == "CLOSED" {
			r.ActualPnL = floatPtr(t.PnL)
		}
		r.Note = fmt.Sprintf("%s · 고점 부근 급등 시 3분 관찰 · +%.2f%%부터 추적 폭 %.2f~%.2f%% · 개별 거래 기준", source, rules.Activation, rules.Drop, rules.Drop*1.35)
		sig := buys[t.EntryID]
		if session.reason() != "" || t.Date != day || t.Qty <= 0 || !positive(t.BuyPrice) || sig == nil || sig.Symbol != t.Symbol || sig.CreatedAt > t.BuyTimeUnix || !positive(sig.SignalPrice) {
			r.Status = "비교 불가 · 당일 진입 신호 또는 체결 정보 부족"
		} else {
			r.run(sig, votes[t.EntryID])
		}
		sort.SliceStable(r.Events, func(i, j int) bool { return r.Events[i].At < r.Events[j].At })
		c.Comparisons = append(c.Comparisons, r.tradeComparison)
	}
}

type tradeReplay struct {
	tradeComparison
	midnight, force int64
	rules           replayRules
	t               todayTradeView
	path            []replayQuote
	exitVotes       map[int64]flowVote
	buy             float64
	delayed         bool
}

func (r *tradeReplay) event(at int64, price float64, kind, label, detail string) {
	r.Events = append(r.Events, stockEvent{at - r.midnight, price, kind, label, detail})
}
func (r *tradeReplay) skip(at int64, why string) {
	r.Status = "미진입"
	r.SimPnL = floatPtr(0)
	r.event(at, 0, "simWatch", "모의 매수 취소", why)
}

// No action is allowed to use an answer received after its decision.
func (r *tradeReplay) opinion(v flowVote, from, until int64, side string) string {
	if v.At < from || v.Done < v.At || v.Done > until || v.Done-from > 90 || v.Action == "" || v.Action == "error" || v.Action == "pending" {
		return ""
	}
	r.event(v.Done, 0, "simAI", "모의 AI · "+v.Model+" · "+signalVerdict(v.Action, side), v.Reason+" · "+v.Detail)
	return v.Action
}

func (r *tradeReplay) run(sig *SignalRecord, v flowVote) {
	a := r.path
	i := sort.Search(len(a), func(i int) bool { return a[i].T >= sig.CreatedAt })
	if i == len(a) || a[i].T/60 != sig.CreatedAt/60 || a[i].P != sig.SignalPrice {
		r.Status = "비교 불가 · 신호 시점 시세 부족"
		return
	}
	q := a[i]
	near := positive(q.Hi) && q.P >= q.Hi*0.997
	if !positive(q.Hi) || near && (i < 3 || a[i-3].T/60+3 != q.T/60) {
		r.Status = "비교 불가 · 고점 또는 직전 3분 시세 부족"
		return
	}
	hot := near && (q.P >= a[i-3].P*1.005 || q.P >= a[i-1].P*1.0035)
	at := r.t.BuyTimeUnix
	if hot {
		r.event(q.T, q.P, "simWatch", "고점 접근 · 3분 관찰", fmt.Sprintf("관측 고점 대비 %+.2f%% · 3분 변화 %+.2f%%", 100*(q.P/q.Hi-1), 100*(q.P/a[i-3].P-1)))
	}
	until := at
	if hot && i+3 < len(a) {
		until = a[i+3].T
	}
	action := r.opinion(v, sig.CreatedAt, until, "BUY")
	if action == "" {
		r.Note += " · 추가 매수 AI 기록 없음(규칙 적용)"
	}
	if action == "reject" {
		r.skip(v.Done, "단기 흐름 검토에서 모의 AI가 매수를 거절했습니다.")
		return
	}
	r.buy = r.t.BuyPrice
	if hot {
		if !r.hasMinute(i, 3) {
			return
		}
		p1, p2, p3 := a[i+1].P, a[i+2].P, a[i+3].P
		now := a[i+3].T
		rising := p3 > p2 && p2 >= p1 && p3 > q.P
		rebound := math.Min(p1, p2) < q.P && p3 > p2 && p3 >= q.P && p3 >= math.Min(p1, p2)*1.002
		why := ""
		switch {
		case p3 > q.P*1.008:
			why = "추격 상한(+0.8%) 초과"
		case !rising && !rebound:
			why = "상승 지속 또는 신호가 회복 미확인"
		case (p1 < q.P || p2 < p1) && a[i+3].Ind.RVOL > 0 && a[i+3].Ind.RVOL < q.Ind.RVOL:
			why = "눌림 이후 상대 거래량 감소"
		}
		if why != "" {
			r.skip(now, fmt.Sprintf("3분 뒤 %s원 · %s", fmtNum(p3), why))
			return
		}
		r.event(now, p3, "simWatch", "상승 확인", "다음 분 시세와 추격 상한을 확인합니다.")
		if !r.hasMinute(i, 4) {
			return
		}
		fill := a[i+4]
		if fill.Qt <= now {
			r.Status = "비교 불가 · 진입 전 새 시세 없음"
			return
		}
		if fill.P < q.P || fill.P > q.P*1.008 || fill.T >= r.force || time.Unix(fill.T, 0).In(kst).Format("15:04") >= r.rules.EntryEnd || r.t.SellUnix > 0 && r.t.SellUnix <= fill.T {
			r.skip(fill.T, "진입 전 가격 범위 이탈 또는 거래 종료")
			return
		}
		if fill.T > at {
			r.buy = paperBuyPrice(fill.P)
			at = fill.T
			r.delayed = true
		}
	}
	label := "기존 매수가·수량 적용"
	if r.delayed {
		label = "관찰 후 다음 분 시세 · 매수 미끄러짐 반영"
	}
	r.event(at, r.buy, "simBuy", fmt.Sprintf("모의 매수 · %d주", r.Qty), label)
	r.hold(at, sig)
}

func (r *tradeReplay) hasMinute(i, n int) bool {
	if i+n >= len(r.path) {
		r.Status = "관찰 중"
		if time.Now().Unix() > r.path[i].T+int64(n+2)*60 {
			r.Status = "비교 불가 · 관찰 시세 부족"
		}
		return false
	}
	if r.path[i+n].T/60 != r.path[i].T/60+int64(n) {
		r.Status = "비교 불가 · 관찰 구간 누락"
		return false
	}
	return true
}

// Use a fresh ATR if available, plus the mean absolute return of the last
// five minute intervals. Never loosen an already established price floor.
func trailWidth(a []replayQuote, i int, base float64) float64 {
	var vol float64
	if a[i].IndAge >= 0 && a[i].IndAge <= 120 {
		vol = a[i].Ind.ATR
	}
	if i >= 5 && a[i].T/60-a[i-5].T/60 == 5 {
		var sum float64
		for j := i - 4; j <= i; j++ {
			sum += math.Abs(a[j].P/a[j-1].P - 1)
		}
		vol = math.Max(vol, sum*100/5)
	}
	return math.Max(base, math.Min(base*1.35, 2*vol))
}

func (r *tradeReplay) hold(at int64, sig *SignalRecord) {
	set := TradingSettings{StopLossPct: r.rules.Loss, StopLossAmount: r.rules.LossWon, StopAtrMult: r.rules.ATRMult, StopLossMinPct: r.rules.MinStop}
	pos := &Position{EntryPrice: r.buy, Qty: r.Qty, StopPct: set.atrStopPct(sig.Indicators)}
	hard := r.buy * (1 + set.stopRateFor(pos))
	peak, stop := r.buy, 0.0
	prev := at
	var pending replayQuote
	deferred := false
	// Existing non-trailing exits (including forced, manual, periodic and
	// partial exits) stay in force for this slice of the actual position.
	other := r.t.Status == "CLOSED" && r.t.SellUnix >= at && !strings.HasPrefix(r.t.SellReason, "트레일링 매도")
	for i, q := range r.path {
		if q.T < at || q.Qt < at {
			continue
		}
		if q.T-prev > 125 {
			r.Status = "비교 불가 · 보유 중 시세 공백"
			return
		}
		if other && q.T >= r.t.SellUnix {
			r.existingExit()
			return
		}
		prev = q.T
		peak = math.Max(peak, q.P)
		if r.rules.Protection > 0 && peak >= r.buy*(1+r.rules.Protection/100) {
			hard = math.Max(hard, r.buy*(1+roundTripCostRate))
		}
		if q.T >= r.force || q.P <= hard {
			reason := "손절"
			if q.T >= r.force {
				reason = "장 마감 전 강제 청산"
			} else if hard >= r.buy {
				reason = "본전 보호"
			}
			r.sell(q.T, paperSellPrice(q.P), reason)
			return
		}
		if peak < r.buy*(1+r.rules.Activation/100) {
			continue
		}
		width := trailWidth(r.path, i, r.rules.Drop)
		if stop == 0 {
			r.event(q.T, q.P, "simWatch", "변동성 추적 시작", fmt.Sprintf("최고가 %s원 · 최초 추적 폭 %.2f%% · 기준선 하향 금지", fmtNum(peak), width))
		}
		stop = math.Max(math.Max(stop, hard), peak*(1-width/100))
		r.Stops = append(r.Stops, [2]float64{float64(q.T - r.midnight), stop})
		if pending.T > 0 {
			if q.T/60 != pending.T/60+1 || q.Qt <= pending.T {
				r.Status = "비교 불가 · 재검증 시세 누락"
				return
			}
			action := r.opinion(r.exitVotes[pending.T/60], pending.T, q.T, "SELL")
			buffer := 0.001
			if action == "hold" {
				buffer = 0
			} else if action == "sell" {
				buffer = 0.002
			}
			if q.P > stop*(1+buffer) && q.P > pending.P {
				deferred = true
				pending = replayQuote{}
				r.event(q.T, q.P, "simWatch", "기준선 회복 · 매도 1회 유예", fmt.Sprintf("기준선 %s원 · 회복 여유 %.2f%% 충족 · 재이탈 시 청산", fmtNum(stop), buffer*100))
				continue
			}
			r.sell(q.T, paperSellPrice(q.P), "기준선 회복 미충족")
			return
		}
		if q.P <= stop {
			if deferred {
				r.sell(q.T, paperSellPrice(q.P), "유예 후 기준선 재이탈")
				return
			}
			pending = q
			r.event(q.T, q.P, "simWatch", "매도선 도달 · 다음 분 재검증", fmt.Sprintf("기준선 %s원 · 단기 흐름 AI 의견이 없으면 회복 여유 0.10%% 적용", fmtNum(stop)))
		}
	}
	if other && r.t.SellUnix-prev <= 125 {
		r.existingExit()
		return
	}
	switch {
	case time.Now().Unix()-prev > 180:
		r.Status = "비교 불가 · 이후 시세 부족"
	case pending.T > 0:
		r.Status = "매도 재검증 중"
	default:
		r.Status = "모의 보유 중"
	}
}

func (r *tradeReplay) existingExit() {
	if !positive(r.t.SellPrice) {
		r.Status = "비교 불가 · 매도가 없음"
		return
	}
	r.sell(r.t.SellUnix, r.t.SellPrice, "기존 청산 유지 · "+r.t.SellReason)
	if !r.delayed {
		r.SimPnL = r.ActualPnL
	}
}

func (r *tradeReplay) sell(at int64, fill float64, why string) {
	r.Status = "모의 청산"
	net := (fill*(1-sellTaxRate-commissionRate) - r.buy*(1+commissionRate)) * float64(r.Qty)
	r.SimPnL = floatPtr(math.Round(net))
	r.event(at, fill, "simSell", fmt.Sprintf("모의 매도 · %d주", r.Qty), why)
}
