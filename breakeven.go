package main

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// One trial per position. A shadow trial lives on the signal, independently
// of the position, so it continues after the original sell fills.
const beReason = "본전 손절"
const beTimeout = 5 * time.Second

type beTrial struct {
	Last     int64   `json:"last,omitempty"`
	Start    int64   `json:"start"`
	Until    int64   `json:"until"`
	Floor    float64 `json:"floor"`
	Base     float64 `json:"basePrice"`
	Buy      float64 `json:"entryPrice"`
	Qty      int64   `json:"qty"`
	Model    string  `json:"model"`
	Revision string  `json:"revision"`
	Applied  bool    `json:"applied"`
	Verdict  string  `json:"verdict"`
	End      int64   `json:"end,omitempty"`
	Exit     float64 `json:"exitPrice,omitempty"`
	Result   string  `json:"result,omitempty"`
}

// One-time upgrade for the existing live engine. An explicit policy (including
// shadow-only) always wins on future restarts. Fresh installations stay off.
func (s *store) migrateLiveBE() error {
	cfg := s.loadConfig()
	if cfg == nil || !cfg.TradingSet || cfg.Trading.BEPolicy != "" {
		return nil
	}
	cfg.Trading.BEPolicy = "entry"
	if cfg.Trading.Mode == "live" && cfg.Trading.RequireMuse {
		cfg.Trading.BEPolicy = "50"
		cfg.Trading.BEApply = true
	}
	if err := s.saveConfig(cfg); err != nil {
		return err
	}
	if cfg.Trading.BEApply {
		s.engineLog("본전 손절 GPT 보유 연장 적용 · 매수가 대비 −0.5% 하한 · 최대 5분 · Shadow 비교")
	}
	return nil
}

func selectedBE(value, option string) string {
	if value == option {
		return " selected"
	}
	return ""
}
func (t TradingSettings) bePolicy() (int64, float64) {
	switch t.BEPolicy {
	case "30":
		return 300, 0.003
	case "50":
		return 300, 0.005
	default:
		return 180, 0
	}
}

func beLossPct(t TradingSettings) float64 { _, loss := t.bePolicy(); return loss * 100 }
func beMinutes(t TradingSettings) int64   { sec, _ := t.bePolicy(); return sec / 60 }

func newBETrial(p *Position, set TradingSettings, c gptSettings, price float64, now int64) *beTrial {
	duration, loss := set.bePolicy()
	floor := p.EntryPrice * (1 + math.Max(-loss, set.stopRateFor(p)))
	if p.BEUsed || !set.RequireMuse || set.Mode != p.Mode || c.Mode != "internal" || c.Key == "" || c.Model == "" || c.Revision == "" || price <= floor || p.Qty <= 0 || p.EntryPrice <= 0 {
		return nil
	}
	at := time.Unix(now, 0).In(kst)
	if at.Format("2006-01-02") != p.Date || at.Add(time.Minute).Format("15:04") >= forceCloseTime {
		return nil
	}
	return &beTrial{Start: now, Until: now + duration, Floor: floor, Base: price, Buy: p.EntryPrice, Qty: p.Qty, Model: c.Model, Revision: c.Revision}
}

// Ordinary stops, forced liquidation and other exit rules always take priority.
// When the grace period ends, exit even if price recovered: both paths have
// a finite, comparable liquidation point.
func (b *beTrial) stop(now int64, price float64) string {
	if price <= b.Floor {
		return "하한 도달"
	}
	if now >= b.Until {
		return "관찰 기한 종료"
	}
	return ""
}

func (e *engine) enforceBE(p *Position, set TradingSettings, dec exitDecision, price float64, now int64, fresh bool) exitDecision {
	b := p.BEHold
	if b == nil {
		return dec
	}
	if dec.Reason != "" && dec.Reason != beReason && mechanicalSellReason(dec.Reason) {
		b.Until = min(b.Until, now)
		return dec
	}
	why := b.stop(now, price)
	if why == "" {
		c := e.store.gptSettings()
		if floor := p.EntryPrice * (1 + set.stopRateFor(p)); price <= floor {
			why = "일반 손절 하한"
		} else if !fresh || !set.BEApply || !set.RequireMuse || set.Mode != p.Mode || c.Mode != "internal" || c.Key == "" || c.Revision != b.Revision || c.Model != b.Model || p.Qty != b.Qty || p.EntryPrice != b.Buy {
			why = "관찰 조건 종료"
		}
	}
	if why == "" && dec.Reason != "" && dec.Reason != beReason {
		return dec
	}
	if why == "" {
		return exitDecision{}
	}
	// Retain the exit intent across rejected orders, restarts and price bounces.
	b.Until = min(b.Until, now)
	return exitDecision{Reason: beReason, Qty: p.Qty, Detail: fmt.Sprintf("GPT 추가 관찰 종료 · %s (하한 %.2f원)", why, b.Floor)}
}

func (b *beTrial) finish(now int64, price float64, why string) {
	b.End, b.Exit, b.Result = now, price, why
}

func (b *beTrial) advance(r *comparison, sig *SignalRecord, now int64, price float64, quoteAt int64, force bool) {
	if b.End != 0 || now <= b.Start {
		return
	}
	if now < b.Start+int64(beTimeout/time.Second) && (r == nil || r.PrimaryAt == 0) {
		return
	}
	if b.Verdict == "" {
		if r == nil || r.ID != sig.ID || r.Symbol != sig.Symbol || r.Side != "SELL" || r.Mode != sig.Mode || r.Created != b.Start || r.QtyEst != b.Qty || r.Model != b.Model || r.Revision != b.Revision || r.PrimaryAt < b.Start || r.PrimaryAt > b.Start+int64(beTimeout/time.Second) || r.PrimaryAt > now {
			b.Verdict = "timeout"
		} else {
			b.Verdict = r.Verdict
		}
		if b.Verdict != "hold" {
			b.finish(b.Start, b.Base, "즉시 매도")
			return
		}
	}
	if now > b.Until+90 || now-b.lastSample() > 100 || !positive(price) || quoteAt <= b.lastSample() || quoteAt > now+2 || now-quoteAt > 75 {
		b.finish(now, 0, "시세 누락")
		return
	}
	b.Last = now
	why := b.stop(now, price)
	if force {
		why = "강제 청산"
	}
	if why != "" {
		b.finish(now, price, why)
	}
}

func (b *beTrial) lastSample() int64 { return max(b.Start, b.Last) }

func (b *beTrial) pnl(price float64) float64 {
	return (paperSellPrice(price)*(1-commissionRate-sellTaxRate) - b.Buy*(1+commissionRate)) * float64(b.Qty)
}

type beSummary struct {
	Total, Pending, Missing, Holds, Compared, Better, Worse int
	ImmediatePnL, ObservedPnL, Delta                        float64
}

func compareBE(rows []*SignalRecord, from, to, mode string) beSummary {
	var z beSummary
	for _, x := range rows {
		if x == nil || x.BE == nil || x.Date < from || x.Date > to || mode != "" && x.Mode != mode {
			continue
		}
		b := x.BE
		z.Total++
		if b.Verdict == "hold" {
			z.Holds++
		}
		if b.End == 0 {
			z.Pending++
			continue
		}
		if !positive(b.Exit) {
			z.Missing++
			continue
		}
		z.Compared++
		z.ImmediatePnL += b.pnl(b.Base)
		z.ObservedPnL += b.pnl(b.Exit)
		if b.Exit > b.Base {
			z.Better++
		} else if b.Exit < b.Base {
			z.Worse++
		}
	}
	z.Delta = z.ObservedPnL - z.ImmediatePnL
	return z
}

func (s *store) bePanel() string {
	var out strings.Builder
	rows := s.loadSignals()
	now := time.Now().In(kst)
	from, to := now.AddDate(0, 0, -29).Format("2006-01-02"), now.Format("2006-01-02")
	out.WriteString(`<section class="card"><h2 class="card-title">본전 손절 · 즉시 매도와 GPT 관찰 비교</h2><p class="card-sub">최근 30일 저장된 신호 기준입니다. 양쪽 모두 같은 수량과 비용, 매도 미끄러짐을 적용한 추정 손익입니다. 미완료·시세 누락은 제외합니다.</p>`)
	for _, m := range []string{"live", "paper"} {
		z := compareBE(rows, from, to, m)
		fmt.Fprintf(&out, "<p>%s · 대상 %d건 · 보유 의견 %d건 · 비교 완료 %d건 · 진행 %d건 · 누락 %d건<br>즉시 매도 %+.0f원 → 관찰 전략 %+.0f원 · 차이 %+.0f원 (개선 %d건 / 악화 %d건)</p>", map[string]string{"live": "실거래 신호", "paper": "모의투자 신호"}[m], z.Total, z.Holds, z.Compared, z.Pending, z.Missing, z.ImmediatePnL, z.ObservedPnL, z.Delta, z.Better, z.Worse)
	}
	out.WriteString("<details><summary>최근 비교 내역</summary>")
	for i, n := len(rows)-1, 0; i >= 0 && n < 30; i-- {
		x := rows[i]
		if x == nil || x.BE == nil || x.Date < from {
			continue
		}
		b := x.BE
		n++
		detail := "진행 중"
		if b.End > 0 {
			detail = b.Result
		}
		if b.Exit > 0 {
			detail += fmt.Sprintf(" · %.0f원 → %.0f원 (%+.0f원)", b.Base, b.Exit, b.pnl(b.Exit)-b.pnl(b.Base))
		}
		fmt.Fprintf(&out, "<p>%s · %s · %s · %s</p>", unixText(b.Start), h(s.symbolLabel(x.Symbol)), h(b.Verdict), h(detail))
	}
	return out.String() + "</details></section>"
}

func (e *engine) applyBE(st *State, p *Position, b *beTrial, id string) bool {
	now := e.now().Unix()
	c := e.store.gptSettings()
	r := e.store.comparisons().find(id)
	if r == nil || r.Side != "SELL" || r.Mode != p.Mode || r.Symbol != p.Symbol || r.QtyEst != p.Qty || r.Created != b.Start || r.Model != b.Model || r.Revision != b.Revision || r.PrimaryAt < b.Start || r.PrimaryAt > now || now > b.Start+int64(beTimeout/time.Second) || r.Verdict != "hold" || c.Mode != "internal" || c.Key == "" || c.Model != b.Model || c.Revision != b.Revision {
		return false
	}
	// Persist the single-use deadline before allowing the order to be deferred.
	b.Verdict = "hold"
	p.BEHold = b
	if e.store.saveState(st) != nil {
		p.BEHold = nil
		e.log("본전 손절 관찰 저장 실패 · 즉시 매도")
		return false
	}
	e.store.updateSignalResult(id, "hold", 0, false)
	e.store.upsertModelJudgment(id, b.Model, "hold", r.Reason, p.Symbol, "SELL", b.Base, p.Qty, true)
	e.log(fmt.Sprintf("본전 손절 GPT 보유 적용: %s · 하한 %.2f원 · %s까지 1회 관찰", p.Symbol, b.Floor, unixText(b.Until)))
	return true
}
