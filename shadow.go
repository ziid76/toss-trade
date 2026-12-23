package main

import (
	"fmt"
	"strings"
	"time"
)

func (st *State) markEntered(mode, symbol string) {
	if st.Entered == nil {
		st.Entered = map[string]bool{}
	}
	st.Entered[mode+":"+symbol] = true
}

func (e *engine) restoreEntries(st *State) {
	// 이전 버전 상태에서 장중 업그레이드한 경우에도 체결 이력을 복원한다.
	if st.Entered == nil {
		st.Entered = map[string]bool{}
		for _, t := range e.store.loadTrades() {
			if t != nil && t.Date == st.Date && t.Qty > 0 {
				st.markEntered(t.Mode, t.Symbol)
			}
		}
	}
}
func (e *engine) reentryBlocked(st *State, set TradingSettings, mode, symbol string) bool {
	if set.AllowSameDayReentry {
		return false
	}
	e.restoreEntries(st)
	return st.Entered[mode+":"+symbol]
}

const shadowReason = "수익 보호 모의 재평가"

type shadowQuote struct {
	At    int64
	Price float64
}
type shadowVote struct {
	At, Done                                int64
	Model, Revision, Action, Reason, Detail string
	Price                                   float64
	Usage                                   *tokenUsage
}
type shadowReview struct {
	High   float64
	Quotes []shadowQuote
	Votes  []shadowVote
	Streak int
	Fill   *shadowQuote
}

// Only a later market observation may fill a simulated exit. Never create a PendingSell in State.
func (r *shadowReview) sample(t *TradeRecord, q shadowQuote, now int64, capRate float64) string {
	if r.Fill != nil || q.At < t.BuyTime || !positive(q.Price) || !positive(t.BuyPrice) {
		return ""
	}
	n := len(r.Quotes)
	if n > 0 {
		prev := r.Quotes[n-1]
		if q.At/60 <= prev.At/60 {
			return ""
		}
		if q.At-prev.At > 100 {
			r.Quotes = nil
			r.Streak = 0
		}
	}
	if q.Price > r.High {
		r.High = q.Price
		r.Streak = 0
	}
	r.Quotes = append(r.Quotes, q)
	if len(r.Quotes) > 6 {
		r.Quotes = r.Quotes[1:]
	}
	peak := r.High/t.BuyPrice - 1
	ret := q.Price/t.BuyPrice - 1
	if peak+1e-10 >= capRate {
		r.Streak = 0
		return ""
	}
	var last shadowVote
	if k := len(r.Votes); k > 0 {
		last = r.Votes[k-1]
	}
	if now-last.At > 180 {
		r.Streak = 0
	}
	if r.Streak >= 2 {
		if q.At <= last.Done {
			return ""
		}
		r.Fill = &shadowQuote{q.At, paperSellPrice(q.Price)}
		return ""
	}
	if len(r.Quotes) < 6 || q.At-t.BuyTime < 600 || peak < 0.008-1e-10 || ret < 0.005-1e-10 || netOfCosts(ret) <= 0 || peak-ret < 0.0035-1e-10 {
		r.Streak = 0
		return ""
	}
	a := r.Quotes
	var avg float64
	for _, v := range a[1:] {
		avg += v.Price / 5
	}
	weak := 0
	if q.Price < a[0].Price {
		weak++
	}
	if q.Price < avg {
		weak++
	}
	if q.Price < a[4].Price && a[4].Price < a[3].Price {
		weak++
	}
	if weak < 2 {
		r.Streak = 0
		return ""
	}
	interval := int64(180)
	if last.Action == "watch" {
		interval = 120
	}
	if r.Streak > 0 {
		interval = 60
	}
	if now-last.At < interval || (last.Action == "pending" && now-last.At < 180) {
		return ""
	}
	return fmt.Sprintf("보유 %d분, 최고 수익률 %.2f%%, 고점 반납 %.2f%%p, 예상 순수익률 %.2f%%, 최근 약 5분 변화 %.2f%%, 5분 평균 대비 %.2f%%, 최근 2분 변화 %.2f%%", (q.At-t.BuyTime)/60, 100*peak, 100*(peak-ret), 100*netOfCosts(ret), 100*(q.Price/a[0].Price-1), 100*(q.Price/avg-1), 100*(q.Price/a[3].Price-1))
}

func (s *store) reviewShadow(st *State, set TradingSettings, prices map[string]float64, times map[string]string, now time.Time) {
	if set.DisableShadowReview || now.Format("15:04") >= forceCloseTime || now.Format("15:04") < "09:00" {
		s.observeTrades(prices)
		return
	}
	rows := s.loadTrades()
	c := s.gptSettings()
	models := c.reviewModels()
	sec := now.Unix()
	changed := false
	var jobs []PendingSell
	for _, t := range rows {
		if t == nil {
			continue
		}
		if t.Status == "OPEN" && t.observe(prices[t.Symbol]) {
			changed = true
		}
		if t.Status != "OPEN" || t.Date != st.Date || t.Mode != set.Mode {
			continue
		}
		p := st.findPosition(t.Symbol)
		if p == nil || p.TrailingActive || p.EntryTime != t.BuyTime || p.Qty != t.Qty {
			continue
		}
		raw := times[t.Symbol]
		if !freshRetryQuote(raw, sec) || !positive(prices[t.Symbol]) {
			continue
		}
		at := indexTime(map[string]any{"timestamp": raw}).Unix()
		if sec-at > 75 {
			continue
		}
		if at < t.BuyTime {
			continue
		}
		if t.Shadow == nil {
			t.Shadow = &shadowReview{}
		}
		r := t.Shadow
		if r.Fill != nil || (len(r.Quotes) > 0 && r.Quotes[len(r.Quotes)-1].At/60 >= at/60) {
			continue
		}
		capRate := set.takeProfitRate()
		switch set.SellMode {
		case sellModeTrailing:
			capRate = set.TrailingActivationPct / 100
		case sellModePartial:
			capRate = set.PartialTakeProfitPct / 100
		}
		if k := len(r.Votes); k > 0 && r.Votes[k-1].Action == "pending" && sec-r.Votes[k-1].At > 90 {
			r.resolve(opinion{"error", "응답 기한 만료"}, nil, sec)
		}
		if k := len(r.Votes); k > 0 && (r.Votes[k-1].Revision != c.Revision || c.Key == "" || len(models) == 0) {
			r.Streak = 0
		}
		detail := r.sample(t, shadowQuote{at, prices[t.Symbol]}, sec, capRate)
		changed = true
		if detail == "" || c.Key == "" || len(models) == 0 {
			continue
		}
		c.Model = models[0]
		r.Votes = append(r.Votes, shadowVote{At: sec, Price: prices[t.Symbol], Action: "pending", Detail: detail, Model: c.Model, Revision: c.Revision})
		jobs = append(jobs, PendingSell{ID: t.ID, Symbol: t.Symbol, Price: prices[t.Symbol], EntryPrice: t.BuyPrice, HighPrice: r.High, Reason: shadowReason, Detail: detail, CreatedAt: sec})
	}
	if changed && s.saveTrades(rows) != nil {
		s.engineLog("모의 재평가 저장 실패")
		return
	}
	for _, job := range jobs {
		go s.runShadow(c, job)
	}
}

func (s *store) runShadow(c gptSettings, job PendingSell) {
	result, usage := requestSellOpinion(gptHTTP, c, job)
	done := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.loadTrades()
	for _, t := range rows {
		if t == nil || t.ID != job.ID || t.Shadow == nil || len(t.Shadow.Votes) == 0 {
			continue
		}
		r := t.Shadow
		v := &r.Votes[len(r.Votes)-1]
		if v.At != job.CreatedAt || v.Action != "pending" {
			return
		}
		if t.Status != "OPEN" || s.gptSettings().Revision != c.Revision || s.tradingSettings().DisableShadowReview || done-v.At > 90 || r.High != job.HighPrice {
			result = opinion{"hold", "만료 또는 상태 변경"}
		}
		r.resolve(result, usage, done)
		if s.saveTrades(rows) != nil {
			s.engineLog("모의 판단 저장 실패")
		}
		return
	}
}

func (r *shadowReview) resolve(o opinion, usage *tokenUsage, done int64) {
	v := &r.Votes[len(r.Votes)-1]
	v.Done, v.Usage, v.Action, v.Reason = done, usage, o.Verdict, o.Reason
	if v.Action == "abstain" {
		v.Action = "watch"
	}
	if v.Action == "sell" {
		r.Streak++
	} else {
		r.Streak = 0
	}
}

func (r *shadowReview) pnl(t *TradeRecord) float64 {
	if r.Fill == nil {
		return t.PnL
	}
	return (r.Fill.Price*(1-commissionRate-sellTaxRate) - t.BuyPrice*(1+commissionRate)) * float64(t.Qty)
}

type shadowSummary struct {
	Closed, Fills, Better, Worse, BaseWins, SimWins int
	BasePnL, SimPnL, Delta, Saved, Missed           float64
}

func compareShadow(rows []*TradeRecord, mode string) shadowSummary {
	var x shadowSummary
	for _, t := range rows {
		if t == nil || t.Mode != mode || t.Shadow == nil || t.Status != "CLOSED" {
			continue
		}
		x.Closed++
		alt := t.Shadow.pnl(t)
		x.BasePnL += t.PnL
		x.SimPnL += alt
		if t.PnL > 0 {
			x.BaseWins++
		}
		if alt > 0 {
			x.SimWins++
		}
		if t.Shadow.Fill != nil {
			x.Fills++
			if alt > t.PnL {
				x.Better++
				x.Saved += alt - t.PnL
			} else if alt < t.PnL {
				x.Worse++
				x.Missed += t.PnL - alt
			}
		}
	}
	x.Delta = x.SimPnL - x.BasePnL
	return x
}
func (s *store) shadowPanel() string {
	rows := s.loadTrades()
	var b strings.Builder
	b.WriteString(s.bePanel())
	b.WriteString(`<section class="card ai"><h2 class="card-title">수익 보호 · 모의 재평가</h2><p class="card-sub">주문 없음 · 관찰한 종료 거래 기준 (부분 청산은 수량별 별도 집계). 괄호 안은 승률. 연속 SELL 2회 후 다음 시세에 매도 미끄러짐·수수료·세금 반영. 가상 체결이 없으면 기존 손익 유지. 차이 = 모의 − 기존.</p>`)
	c := s.gptSettings()
	if s.tradingSettings().DisableShadowReview {
		b.WriteString("재평가 꺼짐")
	} else if c.Key == "" || len(c.reviewModels()) == 0 {
		b.WriteString("GPT 비활성 · 시세 관찰만 진행")
	}
	for _, mode := range []string{"live", "paper"} {
		x := compareShadow(rows, mode)
		base := totals{n: x.Closed, wins: x.BaseWins, sum: x.BasePnL}
		sim := totals{n: x.Closed, wins: x.SimWins, sum: x.SimPnL}
		fmt.Fprintf(&b, "<p>%s · 종료 %d건 · 가상 매도 %d건 (개선 %d / 악화 %d) · 기존 %+.0f원 (%s) → 모의 %+.0f원 (%s) · 차이 %+.0f원 (개선액 %.0f원 / 기회손실 %.0f원)</p>", mode, base.n, x.Fills, x.Better, x.Worse, base.sum, base.win(), sim.sum, sim.win(), x.Delta, x.Saved, x.Missed)
	}
	b.WriteString(`<details><summary>최근 판단 거래 30건</summary><div style="overflow:auto"><table><tr><th>매수일 / 종목</th><th>판단 (KST)</th><th>가상 체결</th><th>기존 / 모의 / 차이</th></tr>`)
	count := 0
	for i := len(rows) - 1; i >= 0 && count < 30; i-- {
		t := rows[i]
		if t == nil {
			continue
		}
		r := t.Shadow
		if r == nil || len(r.Votes) == 0 {
			continue
		}
		count++
		fmt.Fprintf(&b, "<tr><td>%s %s %s %s</td><td>", h(t.Date), h(t.Mode), h(t.Symbol), h(t.Name))
		for _, v := range r.Votes {
			fmt.Fprintf(&b, "%s %s %s %.0f원 · %s<br>", time.Unix(v.At, 0).In(kst).Format("15:04"), h(v.Model), h(v.Action), v.Price, h(v.Reason))
		}
		b.WriteString("</td><td>")
		if r.Fill != nil {
			fmt.Fprintf(&b, "%s %.2f원", time.Unix(r.Fill.At, 0).In(kst).Format("15:04"), r.Fill.Price)
		}
		b.WriteString("</td><td>")
		if t.Status == "CLOSED" {
			alt := r.pnl(t)
			fmt.Fprintf(&b, "%+.0f / %+.0f / %+.0f원", t.PnL, alt, alt-t.PnL)
		} else {
			b.WriteString("보유 중")
		}
		b.WriteString("</td></tr>")
	}
	b.WriteString("</table></div></details></section>")
	return b.String()
}
