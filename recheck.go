package main

import (
	"fmt"
	"math"
	"slices"
	"time"
)

type retryPolicy struct {
	Count, First, Every, TTL int // additional attempts and minutes
	Events                   bool
	ChasePct                 float64
}

func (c gptSettings) retryPolicy() retryPolicy {
	if c.Retry != nil {
		return *c.Retry
	}
	return retryPolicy{2, 3, 3, 10, true, 1}
}
func (p retryPolicy) valid() bool {
	return p.Count >= 0 && p.Count <= 4 && p.First >= 1 && p.First <= 18 && p.Every >= 1 && p.Every <= 18 && p.TTL >= 3 && p.TTL <= 20 && p.ChasePct > 0 && p.ChasePct <= 1.5 && (p.Count == 0 || p.First+(p.Count-1)*p.Every+2 <= p.TTL)
}
func (c gptSettings) rechecksEnabled() bool {
	v := c.retryPolicy()
	return c.Mode == "internal" && c.Key != "" && v.valid() && v.Count > 0
}

type entryRound struct {
	At                               int64
	Trigger                          string
	Price, Momentum, Avg30, IndexPct float64
	Indicators                       *Indicators
	Votes                            []modelReview
	MFE, MAE, Return                 float64
	Observed                         int64
}

func newEntryRound(p PendingDecision, now int64, why string, votes []modelReview) entryRound {
	return entryRound{At: now, Trigger: why, Price: p.Price, Momentum: p.Momentum, Avg30: p.Avg30, IndexPct: p.IndexChangeRate, Indicators: p.Indicators, Votes: votes}
}
func (r *entryRound) observe(price float64, now int64) bool {
	age := now - r.At
	if r.Observed != 0 || !positive(price) || !positive(r.Price) || age <= 0 || age >= 1020 {
		return false
	}
	rate := price/r.Price - 1
	changed := rate > r.MFE || rate < r.MAE
	r.MFE = max(r.MFE, rate)
	r.MAE = min(r.MAE, rate)
	if age >= 900 {
		r.Observed = now
		r.Return = rate
		return true
	}
	return changed
}
func (r *comparison) hasAbstention() bool {
	return r.Verdict == "abstain"
}
func (r *comparison) awaiting(now int64, wait int) bool {
	if r.hasAbstention() {
		return false
	}
	if now >= r.Rounds[len(r.Rounds)-1].At+int64(wait) {
		return false
	}
	for _, v := range r.reviews() {
		if (v.Model == r.Model || v.Model == r.BackupModel) && v.Verdict == "pending" {
			return true
		}
	}
	return false
}
func (st *State) watching(sym string) bool {
	for _, p := range st.Rechecks {
		if p != nil && p.Symbol == sym {
			return true
		}
	}
	return false
}
func (p retryPolicy) trigger(last entryRound, n int, latest *Indicators, now int64) string {
	age := now - last.At
	if age < 60 {
		return ""
	}
	if now >= p.due(last, n) {
		return "시간 경과"
	}
	if !p.Events || latest == nil || last.Indicators == nil || latest.Bar <= last.Indicators.Bar || latest.At <= last.At {
		return ""
	}
	a, b := last.Indicators.Values, latest.Values
	if a["rvol5"] > 0 && b["rvol5"] >= 1.5*a["rvol5"] {
		return "거래량 증가"
	}
	if x, ok := a["rs15_pp"]; ok {
		if y, ok := b["rs15_pp"]; ok && y-x >= 0.5 {
			return "상대강도 개선"
		}
	}
	if x, ok := a["vs_vwap_pct"]; ok && x <= 0 && b["vs_vwap_pct"] > 0 {
		return "VWAP 회복"
	}
	x, xok := a["roc1_pct"]
	y, yok := a["roc5_pct"]
	if xok && yok && (x <= 0 || y <= 0) && b["roc1_pct"] > 0 && b["roc5_pct"] > 0 {
		return "모멘텀 회복"
	}
	return ""
}

// Same 12–25 minute lookback and 30-minute sample requirements as the initial scan.
func entryHistory(points [][2]float64, now int64) (float64, float64, bool) {
	var past, sum float64
	count := 0
	for _, pt := range points {
		ts := int64(pt[0])
		if ts <= now-720 && ts >= now-1500 {
			past = pt[1]
		}
		if ts >= now-1800 && ts <= now {
			sum += pt[1]
			count++
		}
	}
	if !positive(past) || count < 8 {
		return 0, 0, false
	}
	avg := sum / float64(count)
	return past, avg, positive(avg)
}
func retryHistoryReady(points [][2]float64, now int64) bool {
	_, _, ok := entryHistory(points, now)
	return ok
}
func entryMetrics(points [][2]float64, price float64, now int64) (float64, float64, bool) {
	past, avg, ready := entryHistory(points, now)
	if !ready || !positive(price) {
		return 0, 0, false
	}
	momentum := (price - past) / past
	return momentum, avg, positive(avg) && momentum >= 0.003 && momentum <= 0.03 && price > avg
}
func retryPrice(st *State, p *PendingDecision, set TradingSettings, policy retryPolicy, price float64, now int64) (float64, float64, bool) {
	m, avg, ok := entryMetrics(st.Snapshots[p.Symbol], price, now)
	if !ok || !positive(p.Price) {
		return 0, 0, false
	}
	drift := (price - p.Price) / p.Price
	return m, avg, drift <= policy.ChasePct/100 && math.Abs(drift) <= 0.015 && (price-avg)/avg <= set.avg30DeviationCap()
}

func (s *store) launchRecheck(c gptSettings, p PendingDecision, now int64, why string) bool {
	rows := s.comparisons()
	r := rows.find(p.ID)
	if r == nil || r.Revision != c.Revision || r.Used != "" || r.Human != "" || !c.rechecksEnabled() || p.Round != len(r.Rounds) || p.Round < 1 || p.Round > c.retryPolicy().Count || now >= p.ExpiresAt || !r.hasAbstention() || c.pick(r, now).Verdict != "" {
		return false
	}
	last := r.Rounds[p.Round-1]
	if r.FinalDecision != "" || now-last.At < 60 || r.awaiting(now, c.Wait) {
		return false
	}
	var requests []modelReview
	pending := opinion{"pending", "재판단 중"}
	if r.Verdict == "abstain" {
		requests = append(requests, modelReview{Model: r.Model, opinion: pending})
		r.opinion = pending
		r.PrimaryAt = 0
		r.Usage = nil
	}
	for i, v := range r.Observers {
		// A failover must use the current round's price and indicators.
		if v.Verdict == "abstain" || v.Model == c.BackupModel {
			next := modelReview{Model: v.Model, opinion: pending}
			r.Observers[i] = next
			requests = append(requests, next)
		}
	}
	if len(requests) == 0 {
		return false
	}
	r.Rounds = append(r.Rounds, newEntryRound(p, now, why, requests))
	if !s.saveComparisons(rows) {
		return false
	}
	p.Round++
	p.FinalRound = p.Round == c.retryPolicy().Count+1
	prior := map[string]string{}
	if last.Indicators != nil {
		last.Indicators.addRatios(prior)
	}
	client := gptHTTP
	for _, v := range requests {
		req := c
		req.Model = v.Model
		input := p
		reason := ""
		for _, old := range last.Votes {
			if old.Model == v.Model {
				reason = old.Verdict + " · " + old.Reason
			}
		}
		input.ReviewContext = fmt.Sprintf("%d차 · %s · 최초 대비 %s · 직전 대비 %s · 직전 판단 근거 %s · 직전 모멘텀 %s · 직전 지수 %s · 직전 지표 %v", p.Round, why, pctString(p.Price/r.SignalPrice-1), pctString(p.Price/last.Price-1), reason, pctString(last.Momentum), pctValueString(last.IndexPct), prior)
		go s.runReview(client, req, input)
	}
	return true
}

func (e *engine) finishWatch(st *State, p *PendingDecision, reason string, now int64) {
	if r := e.store.comparisons().find(p.ID); r != nil && (r.Used != "" || r.FinalDecision != "") {
		return
	}
	e.store.updateSignalResult(p.ID, "reject", 0, false)
	st.Cooldown[p.Symbol] = max(st.Cooldown[p.Symbol], now+600)
	e.log("GPT 재판단 종료 · 진입 거절 " + p.Symbol + " · " + reason)
}

func (e *engine) pruneWatches(st *State, c gptSettings, set TradingSettings, now time.Time) {
	kept := st.Rechecks[:0]
	for _, p := range st.Rechecks {
		if p == nil {
			continue
		}
		if c.Mode != "internal" || c.Key == "" || (!p.ConsentOnly && !c.rechecksEnabled()) || p.ReviewRevision != c.Revision || !set.RequireMuse || p.Mode != set.Mode || !validSignal(p, now) || st.findPosition(p.Symbol) != nil {
			e.finishWatch(st, p, "만료 또는 설정·보유 변경", now.Unix())
			continue
		}
		kept = append(kept, p)
	}
	st.Rechecks = kept
}

// Only the entry tick (consume=true) can move an approval into the order path.
func (e *engine) processWatches(st *State, c gptSettings, set TradingSettings, universe []string, now int64, consume bool) []retryJob {
	var jobs []retryJob
	if c.Mode != "internal" || c.Key == "" {
		return nil
	}
	if len(st.Rechecks) == 0 && st.PendingDecision == nil {
		return nil
	}
	policy := c.retryPolicy()
	rows := e.store.comparisons()
	if p := st.PendingDecision; p != nil && p.TwoStage && p.Mode == set.Mode && p.ReviewRevision == c.Revision {
		r := rows.find(p.ID)
		if p.Mode == "live" && c.reviewable(buyRole(p), r, now).Verdict == "approve" {
			p.ConsentOnly = true
			st.Rechecks = append(st.Rechecks, p)
			st.PendingDecision, st.Approved = nil, nil
			e.log("관리자 매수 승인 대기 · 신규 탐색 계속 · " + p.Symbol + " · " + p.ID)
		} else if buyRole(p).matches(r, now) && r.Revision == c.Revision && r.hasAbstention() && r.Used == "" && r.FinalDecision == "" {
			if !c.rechecksEnabled() || len(r.Rounds) == 0 {
				e.finishWatch(st, p, "주도 모델 유보 · 추가 재판단 없음", now)
				st.PendingDecision, st.Approved = nil, nil
			} else {
				p.ExpiresAt = min(p.ExpiresAt, p.CreatedAt+int64(policy.TTL*60))
				p.Round = len(r.Rounds)
				st.Rechecks = append(st.Rechecks, p)
				st.PendingDecision = nil
				st.Approved = nil
				e.log("GPT 유보 · 재판단 관찰 시작 " + p.Symbol)
			}
		}
	}
	kept := st.Rechecks[:0]

	for _, p := range st.Rechecks {
		r := rows.find(p.ID)
		if r != nil && (r.Used != "" || r.FinalDecision != "") {
			continue
		}
		if r == nil || !buyRole(p).matches(r, now) || r.Revision != c.Revision || (!p.ConsentOnly && len(r.Rounds) == 0) || !slices.Contains(universe, p.Symbol) || st.Cooldown[p.Symbol] > now || stopLossReentryBlocked(st, p.Symbol, set) {
			e.finishWatch(st, p, "유효 조건 종료", now)
			continue
		}
		if !p.ConsentOnly {
			p.Round = len(r.Rounds)
		}
		v := c.pick(r, now)
		if v.Verdict == "reject" || r.Human == "reject" {
			if e.store.internalBuy(c, p, now) == "reject" {
				st.Cooldown[p.Symbol] = now + 1800
			} else {
				e.finishWatch(st, p, "모델 또는 관리자 거절", now)
			}
			continue
		}
		if v.Verdict == "approve" {
			e.retryStatus(p, 0, "")
			if p.Mode == "live" && r.Human == "approve" && r.Leader != v.Model {
				e.finishWatch(st, p, "관리자 승인 모델 불일치", now)
				continue
			}
			if consume && st.PendingDecision == nil && (p.Mode == "paper" || r.Human == "approve") {
				st.PendingDecision = p
				continue
			}
			kept = append(kept, p)
			continue
		}
		if p.ConsentOnly {
			if !r.hasAbstention() || !c.rechecksEnabled() || len(r.Rounds) == 0 || r.Human != "" {
				e.finishWatch(st, p, "승인 대기 중 모델 판단 변경", now)
				continue
			}
			p.ConsentOnly = false
			p.Round = len(r.Rounds)
			p.ExpiresAt = min(p.ExpiresAt, p.CreatedAt+int64(policy.TTL*60))
			if p.ExpiresAt <= now {
				e.finishWatch(st, p, "재판단 만료", now)
				continue
			}
		}

		last := r.Rounds[p.Round-1]
		due := policy.due(last, p.Round)
		if r.awaiting(now, c.Wait) {
			reason := ""
			if !r.hasAbstention() || p.Round > policy.Count {
				due = 0
			} else if now >= due {
				reason = "주도·백업 모델 응답 대기"
			}
			e.retryStatus(p, due, reason)
			kept = append(kept, p)
			continue
		}
		if p.Round > policy.Count || !r.hasAbstention() {
			e.finishWatch(st, p, "최종 유보 또는 응답 실패", now)
			continue
		}
		kept = append(kept, p)
		if p.RetryDue != due || p.RetryDelay == "주도·백업 모델 응답 대기" {
			e.retryStatus(p, due, "")
		}
		if e.retryBusy[p.ID] && now-p.RetryAttempt >= 10 {
			e.retryStatus(p, due, "시세·지표 수집 응답 대기")
		}
		if consume || e.retryBusy[p.ID] {
			continue
		}
		why := policy.trigger(last, p.Round, e.store.latestIndicators(p.Symbol, now), now)
		if why != "" && now-p.RetryAttempt >= 10 {
			jobs = append(jobs, retryJob{*p, why})
		}
	}
	st.Rechecks = kept
	return jobs
}

func freshRetryQuote(raw string, now int64) bool {
	t := indexTime(map[string]any{"timestamp": raw})
	return !t.IsZero() && t.Unix() <= now+2 && t.Unix() >= now-120
}
