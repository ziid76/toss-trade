package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
	br "toss-aws-server/buyreview"
)

func (s *store) buys() *br.Journal {
	s.journalOnce.Do(func() { s.journal.Dir = s.path("buy-review"); s.shadowSlot = make(chan struct{}, 1) })
	return &s.journal
}

type buyRetry struct {
	Mode   string
	Last   string
	Start  int64
	Step   int
	Price  float64
	Reason string
}

func (st *State) revisit(p *PendingDecision, at int64, reason string) {
	if st.BuyRetry == nil {
		st.BuyRetry = map[string]buyRetry{}
	}
	st.BuyRetry[p.Symbol] = buyRetry{Mode: p.Mode, Start: at, Price: p.Price, Reason: reason}
}

// Observation only. Never release an account, index or stop cooldown.
func (e *engine) observeDenied(cfg *Config, st *State, prices map[string]float64, times map[string]string, now int64) {
	sampled := false
	for sym, r := range st.BuyRetry {
		if r.Mode != cfg.settings().Mode || r.Step < 0 || r.Step >= 3 || now-r.Start > 1200 || now < r.Start+[]int64{180, 300, 600}[r.Step] || !freshRetryQuote(times[sym], now) || !positive(prices[sym]) {
			continue
		}
		q := e.store.latestIndicators(sym, now)
		if (q == nil || q.Bar != now/60*60-60) && !sampled && e.quantMu.TryLock() {
			sampled = true
			q = e.sample(cfg, sym)
			e.quantMu.Unlock()
		}
		if q == nil || q.Bar != now/60*60-60 {
			continue
		}
		recovered := prices[sym] > r.Price && q.Values["rvol5"] >= 1 && q.Values["roc5_pct"] > 0
		r.Last = fmt.Sprintf("AI 거절 후 재검토 %s · %d차 · 거절가 대비 %+.2f%% · 거래량·추세 회복 %t · 기존 진입 제한 유지", sym, r.Step+1, 100*(prices[sym]/r.Price-1), recovered)
		e.log(r.Last)
		r.Step++
		st.BuyRetry[sym] = r
	}
}
func (s *store) buyHistory(st *State, mode, sym string, at int64, price float64) br.History {
	h := br.History{First: st.FirstBuy[mode+sym]}
	if h.First.At == 0 {
		h.First = br.Point{At: at, Price: price}
	}
	for _, v := range s.loadSignals() {
		if v == nil || v.Mode != mode || v.Symbol != sym || v.Side != "BUY" || v.Date != st.Date || v.CreatedAt > at {
			continue
		}
		if v.CreatedAt < h.First.At {
			h.First = br.Point{At: v.CreatedAt, Price: v.SignalPrice}
		}
		if v.FinalDecision == "reject" && v.DecisionAt < at && v.DecisionAt > h.Denied.At {
			h.Denied = br.Point{At: v.DecisionAt, Price: v.SignalPrice}
			h.DenialReason = "이전 검토 거절"
		}
	}
	if r := st.BuyRetry[sym]; r.Mode == mode && r.Start >= h.Denied.At-2 && r.Start > 0 && r.Start < at {
		h.Denied = br.Point{At: r.Start, Price: r.Price}
		h.DenialReason = r.Reason + " " + r.Last
	}
	var firstStop int64
	trades := s.loadTrades()
	for _, v := range trades {
		if v != nil && v.Date == st.Date && v.Symbol == sym && v.Mode == mode && isStopLossReason(v.SellReason) && v.SellTime > 0 && v.SellTime < at {
			if firstStop == 0 || v.SellTime < firstStop {
				firstStop = v.SellTime
			}
			if v.SellTime > h.Stop.At {
				h.Stop = br.Point{At: v.SellTime, Price: v.SellPrice}
			}
		}
	}
	if firstStop > 0 {
		for _, v := range trades {
			if v != nil && v.Symbol == sym && v.Mode == mode && v.BuyTime > firstStop && v.BuyTime < at {
				h.Reentries++
			}
		}
	}
	return h
}
func (e *engine) buyPair(st *State, set TradingSettings, c entrySignal, q *Indicators, name, mode string, index *IndexQuote, block string) br.Pair {
	cfg := br.Defaults()
	cfg.AllowReentry = set.AllowSameDayReentry && set.stopLossReentryLimit() > 0
	cfg.CooldownMinutes = max(cfg.CooldownMinutes, set.stopLossCooldownMin())
	stop := set.atrStopPct(q)
	if stop == 0 {
		stop = -set.stopLossRate() * 100
	}
	s := br.Signal{Mode: mode, Symbol: c.symbol, Name: name, ID: c.id, Session: krxDay(time.Unix(c.at, 0).In(kst)).open.Unix(), At: c.at, Price: c.price, StopPct: stop, VolumeOK: true, HardOK: block == "", BlockReason: block, History: e.store.buyHistory(st, mode, c.symbol, c.at, c.price)}
	s.DeviationPct = c.deviation * 100
	s.OpeningExtension = set.openingExtension(c.at, c.deviation)
	if index != nil {
		s.MarketPct = index.ChangeRate
		if index.Trend15mRate != nil {
			s.Market15Pct = *index.Trend15mRate
		}
	}
	t := br.Tape{}
	if q != nil && q.Bar == s.At/60*60-60 {
		s.RVOL = q.Values["rvol5"]
		for k, b := range q.bars {
			if k >= s.Session && k <= q.Bar {
				t[k] = [4]float64{b.h, b.l, b.c, b.v}
			}
		}
	}
	x, d := br.Prepare(s, t, cfg)
	if d.Action == br.Recheck && s.At >= s.FirstReviewAt() {
		switch {
		case q == nil || q.Bar == 0:
			d.Reason = "완료 분봉 지표 미수집"
		case q.Bar != s.At/60*60-60:
			d.Reason = fmt.Sprintf("완료 분봉 시각 불일치 · 필요 %s · 수집 %s", time.Unix(s.At-60, 0).In(kst).Format("15:04"), time.Unix(q.Bar, 0).In(kst).Format("15:04"))
		}
	}
	if d.Action == "" && !x.Breakout && x.RewardRisk != nil && *x.RewardRisk < cfg.MinRewardRisk {
		d = br.Decision{Action: br.Wait, Reason: "전고점까지 손익비 미달"}
	}
	if d.Action == "" && s.OpeningExtension && !openingStrength(s.RVOL, x.ROC[5], x.ROC[15], set) {
		d = br.Decision{Action: br.Wait, Reason: "개장 이격 예외 미달 · RVOL 1배 이상 및 5·15분 상승 필요"}
	}
	p := br.Pair{Version: "v2", Data: x, Config: cfg, Improved: d, Shadow: br.Decision{Action: br.Missing, Reason: "미수집"}}
	if s.OpeningExtension {
		p.Shadow = br.Decision{Action: br.Reject, Reason: fmt.Sprintf("기존 이격 상한 1%% 초과 (%+.3f%%)", s.DeviationPct)}
	} else if block != "" {
		p.Shadow = d
	} else if !set.reviewBuys() {
		p.Shadow = br.Decision{Action: br.Buy, Reason: "기계적 신호"}
	}
	return p
}
func (e *engine) filteredBuy(st *State, set TradingSettings, c entrySignal, q *Indicators, name, mode, status string) {
	if err := e.store.buys().Save(e.buyPair(st, set, c, q, name, mode, nil, status)); err != nil {
		e.log(err.Error())
	}
}
func keyFor(p PendingDecision) br.Signal {
	return br.Signal{ID: p.ID, Symbol: p.Symbol, Mode: p.Mode, Price: p.Price, At: p.CreatedAt}
}
func verdict(v opinion) br.Decision {
	a := map[string]br.Action{"approve": br.Buy, "reject": br.Reject, "abstain": br.Recheck}[v.Verdict]
	if a == "" || v.Reason == "" {
		return br.Decision{Action: br.Missing, Reason: "응답 없음"}
	}
	return br.Decision{Action: a, Reason: v.Reason}
}

// Same request schema and model selection as the engine. No account or order access.
func collectBuyVotes(c gptSettings, p PendingDecision, ctx *br.Context) []modelReview {
	models := c.reviewModels()
	tasks := []string{"추세 담당. 당일 고저점, 5~120분 ROC, 거래량과 지수로 추세 지속성 평가.", "위험 담당. 최초·거절 이후 급등, 고점 실패, 횡보와 손절 후 회복 평가.", "진입 담당. 전고점 여력/손절폭(RewardRisk), 돌파 지속과 추격 위험 평가. 손익비는 수익 예측이 아니다."}
	n := len(models)
	if n == 0 || c.Key == "" {
		return nil
	}
	if ctx != nil {
		n = len(tasks)
		data, err := json.Marshal(ctx)
		if err != nil {
			return nil
		}
		p.trendData = string(data)
	}
	out := make([]modelReview, n)
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func(i int, req gptSettings, pd PendingDecision) {
			defer wg.Done()
			req.Model = models[i%len(models)]
			if ctx != nil {
				pd.roleTask = tasks[i]
			}
			o, u := askGPT(gptHTTP, req, pd)
			out[i] = modelReview{Model: req.Model, opinion: o, Usage: u, ReceivedAt: time.Now().Unix()}
		}(i, c, p)
	}
	wg.Wait()
	return out
}
func (s *store) shadowBuy(c gptSettings, p PendingDecision) {
	j := s.buys()
	if !c.internal() || c.Mode == "paused" {
		return
	}
	select {
	case s.shadowSlot <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-s.shadowSlot }()
		start := time.Now()
		votes := collectBuyVotes(c, p, nil)
		if len(votes) == 0 {
			return
		}
		for _, v := range votes {
			if verdict(v.opinion).Action == br.Missing {
				return
			}
		}
		row := comparison{Revision: c.Revision, Side: "BUY", Created: p.CreatedAt, Model: votes[0].Model, PrimaryAt: votes[0].ReceivedAt, BackupModel: c.BackupModel, opinion: votes[0].opinion, Observers: votes[1:]}
		d := verdict(c.pick(&row, time.Now().Unix()).opinion)
		if votes[0].Verdict == "abstain" {
			d = verdict(votes[0].opinion)
		}
		if err := j.Update(keyFor(p), func(r *br.Pair) error {
			r.Shadow = d
			r.ShadowTokens = voteTokens(votes)
			r.ShadowMS = time.Since(start).Milliseconds()
			return nil
		}); err != nil {
			s.engineLog(err.Error())
		}
	}()
}
func (e *engine) panelBuy(c gptSettings, p PendingDecision, x br.Context) {
	start := time.Now()
	votes := collectBuyVotes(c, p, &x)
	err := e.store.buys().Update(keyFor(p), func(r *br.Pair) error {
		if r.Claimed || r.Panel.Action != "" || r.Improved.Action != "" {
			return br.ErrDuplicate
		}
		var v [3]br.Decision
		for i, m := range votes {
			v[i] = verdict(m.opinion)
			r.Votes = append(r.Votes, br.Vote{Role: []string{"추세", "위험", "진입"}[i] + " · " + m.Model, Decision: v[i]})
		}
		r.Panel = br.Decide(v)
		if r.Data.Signal.OpeningExtension && r.Panel.Action == br.Buy && v[0].Action != br.Buy {
			r.Panel = br.Decision{Action: br.Wait, Reason: "개장 이격 예외 · 추세 담당 승인 필요"}
		}
		r.PanelTokens = voteTokens(votes)
		r.ReviewMS = time.Since(start).Milliseconds()
		if r.Panel.Action != br.Buy {
			r.Improved = r.Panel
		}
		return nil
	})
	if err != nil {
		e.log(err.Error())
		return
	}
	// Wake only the matching pending review after both parallel paths finish.
	for i := 0; i < 55; i++ {
		e.store.mu.Lock()
		pending := e.store.loadState().PendingDecision
		current := pending != nil && pending.ID == p.ID && e.now().Unix()-p.CreatedAt <= 60
		ready := false
		if current {
			row := e.store.comparisons().find(p.ID)
			if row != nil {
				if c.internal() {
					ready = c.pick(row, e.now().Unix()).Verdict != "" || row.hasAbstention()
				} else {
					ready = row.Muse != "" || e.store.loadDecision() != nil
				}
			}
		}
		e.store.mu.Unlock()
		if !current {
			return
		}
		if ready {
			e.tickSafe("buy-review:" + p.ID)
			return
		}
		time.Sleep(time.Second)
	}
}
func (e *engine) verifyBuy(cfg *Config, st *State, set TradingSettings, p PendingDecision) (float64, error) {
	prices, times := e.fetchPrices(cfg, []string{p.Symbol})
	q := br.Point{Price: prices[p.Symbol], At: indexTime(map[string]any{"timestamp": times[p.Symbol]}).Unix()}
	now := e.now().Unix()
	var d br.Decision
	err := e.store.buys().Update(keyFor(p), func(r *br.Pair) error {
		if r.Claimed {
			return br.ErrDuplicate
		}
		risk := !stopLossReentryBlocked(st, p.Symbol, set) && st.Cooldown[p.Symbol] <= now && st.Pending == nil && st.Unknown == nil
		d = r.Verify(q, now, risk)
		if d.Action == br.Buy && (r.Data.Signal.OpeningExtension || p.OpeningExtension) && !openingDispatchOK(set, p, *r, q.Price, now) {
			d = br.Decision{Action: br.Wait, Reason: "개장 조건부 이격 상한 또는 유효시간 이탈"}
		}
		stop := st.StopPlan[p.Symbol]
		if stop == 0 {
			stop = -set.stopLossRate() * 100
		}
		if d.Action == br.Buy && (q.Price < p.Avg30*.998 || math.Abs(q.Price/p.Price-1) > set.approvalDrift() || (!r.Data.Breakout && 100*(r.Data.High/q.Price-1)/stop < r.Config.MinRewardRisk)) {
			d = br.Decision{Action: br.Wait, Reason: "주문 직전 이격 또는 손익비 미달"}
		}
		r.Quote = q
		if d.Action == br.Buy {
			d.Reason = "진입 조건·직전 시세 통과"
		}
		r.Improved = d
		r.Claimed = true
		return nil
	})
	if err != nil {
		return 0, err
	}
	if d.Action != br.Buy {
		return 0, errors.New("주문 보류 · " + d.Reason)
	}
	return q.Price, nil
}

func (e *engine) finishBuyReview(st *State, p *PendingDecision, action, reason string, now int64) error {
	if !p.V2 {
		return errors.New("이전 버전 신호 재검토 필요")
	}
	if reason == "" {
		reason = "필수 검토 " + action
	}
	d := verdict(opinion{action, reason})
	remember := func(reason string) {
		snapshot := *p
		if price, at := latestQuote(st, p.Symbol); at >= p.CreatedAt && at <= now && now-at <= 10 && positive(price) {
			snapshot.Price = price
		}
		st.revisit(&snapshot, now, reason)
	}
	if action == "reject" {
		remember(reason)
	}
	return e.store.buys().Update(keyFor(*p), func(r *br.Pair) error {
		if r.Claimed {
			return br.ErrDuplicate
		}
		if !r.Data.Signal.OpeningExtension {
			r.Shadow = d
		}
		if action != "approve" {
			r.Improved = d
		} else {
			r.Improved = r.Panel
		}
		if r.Improved.Action == br.Reject && action == "approve" {
			remember(r.Improved.Reason)
		}
		return nil
	})
}

func (e *engine) screenBuys(cfg *Config, st *State, set TradingSettings, found []entrySignal, names map[string]string, mode string, budget float64, now time.Time) (*entrySignal, *Indicators, *IndexQuote, br.Pair) {
	sort.SliceStable(found, func(i, j int) bool { return found[i].momentum > found[j].momentum })
	for i := 0; i < entryFilterProbes && i < len(found); i++ {

		c, q := e.screenSignals(cfg, st, set, found[i:i+1], names, mode, budget, now)
		if c == nil {
			continue
		}
		if c.price > budget*.995 {
			e.filteredBuy(st, set, *c, q, names[c.symbol], mode, "잔여 한도 초과")
			continue
		}
		index, ok := e.checkIndex(cfg, st, c.symbol, "", 0)
		if !ok {
			e.filteredBuy(st, set, *c, q, names[c.symbol], mode, "지수 필터")
			continue
		}
		pair := e.buyPair(st, set, *c, q, names[c.symbol], mode, index, "")
		if pair.Improved.Action == br.Recheck {
			pair.NextAt = now.Unix() + 180
			if first := pair.Data.Signal.FirstReviewAt(); c.at < first {
				pair.NextAt = first
			}
		}

		pass := pair.Improved.Action == ""
		if pass && !set.reviewBuys() {
			pair.Improved = br.Decision{Action: br.Buy, Reason: "기계적 조건 통과"}
		}
		if e.store.readFailure("trades.json") != "" || e.store.readFailure("signals.json") != "" {
			break
		}
		if err := e.store.buys().Save(pair); err != nil {
			e.log("매수 판정 저장 실패 " + err.Error())
			break
		}
		if pass {
			return c, q, index, pair
		}
		if pair.Improved.Action == br.Recheck {
			st.Cooldown[c.symbol] = max(st.Cooldown[c.symbol], pair.NextAt)
		}
		e.log("당일 추세 보류 " + c.symbol + " · " + pair.Improved.Reason)
		if set.reviewBuys() && !pair.Data.Signal.OpeningExtension {
			e.store.shadowBuy(e.store.gptSettings(), PendingDecision{ID: c.id, CreatedAt: c.at, Symbol: c.symbol, Mode: mode, Price: c.price, Avg30: c.avg30, Momentum: c.momentum, Indicators: q, IndexFetchedAt: index.FetchedAt, IndexChangeRate: index.ChangeRate, IndexRecoveryPP: index.RecoveryPP, IndexTrend15m: index.Trend15mRate})
		}
	}
	return nil, nil, nil, br.Pair{}
}

type buyComparison struct {
	ID, Time, Symbol, Mode, Phase, Order, Sent, Fill, Path string
	Improved, Shadow                                       br.Decision
	Votes                                                  []br.Vote
	Ratio                                                  *float64
	Price, Quote                                           float64
}

func (s *store) buyComparisons(from, to, mode string) ([]buyComparison, error) {
	rows := []buyComparison{}
	start, err := time.Parse(time.DateOnly, from)
	if err != nil {
		return nil, err
	}
	end, err := time.Parse(time.DateOnly, to)
	if err != nil {
		return nil, err
	}
	if end.Before(start) || end.Sub(start) >= signalPathKeepDays*24*time.Hour {
		return nil, errors.New("조회 기간 오류")
	}
	orders := map[string]string{}
	for _, v := range s.loadSignals() {
		if v != nil {
			orders[v.ID] = v.OrderStatus
		}
	}
	fills := map[string]int64{}
	for _, v := range s.loadTrades() {
		if v != nil && v.EntryID != "" {
			fills[v.EntryID] = v.BuyTime
		}
	}
	stamp := func(at int64) string {
		if at == 0 {
			return "—"
		}
		return time.Unix(at, 0).In(kst).Format("15:04:05")
	}
	for date := end; !date.Before(start); date = date.AddDate(0, 0, -1) {
		day := date.Format(time.DateOnly)
		pairs, err := s.buys().Day(day)
		if err != nil {
			return nil, err
		}
		if len(pairs) == 0 {
			continue
		}
		paths := s.loadPaths(day)
		for _, p := range pairs {
			x := p.Data.Signal
			if mode != "" && mode != x.Mode {
				continue
			}
			row := buyComparison{ID: x.ID, Time: day + " " + stamp(x.At), Symbol: x.Name + " " + x.Symbol, Mode: x.Mode, Phase: p.Data.Phase, Price: x.Price, Quote: p.Quote.Price, Ratio: p.Data.RewardRisk, Improved: p.Improved, Shadow: p.Shadow, Votes: p.Votes, Order: orders[x.ID], Sent: stamp(p.SentAt), Fill: stamp(fills[x.ID])}
			for _, m := range []int64{15, 30, 60} {
				for _, pt := range paths[x.ID] {
					if math.Abs(pt[0]-float64(x.At+60*m)) <= 20 && positive(pt[1]) {
						row.Path += fmt.Sprintf("%d분 %+.2f%% ", m, 100*(pt[1]/x.Price-1))
						break
					}
				}
			}
			if x.OpeningExtension {
				row.Phase = fmt.Sprintf("개장 예외 %+.3f%% · %s", x.DeviationPct, row.Phase)
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func voteTokens(votes []modelReview) int {
	total := 0
	for _, v := range votes {
		if v.Usage != nil {
			total += v.Usage.Input + v.Usage.Output
		}
	}
	return total
}

func (s *store) finishBuyAttempt(key br.Signal, status string) {
	s.recordOrderStatus(key.ID, status)
	// Capture pre-dispatch guard failures without replacing a more specific quote verdict.
	pair, err := s.buys().Lookup(key)
	if err != nil || pair.Claimed || pair.Improved.Action != br.Buy {
		return
	}
	if err := s.buys().Update(key, func(r *br.Pair) error {
		if !r.Claimed && r.Improved.Action == br.Buy {
			r.Improved = br.Decision{Action: br.Wait, Reason: status}
		}
		return nil
	}); err != nil {
		s.engineLog("매수 보류 기록 실패 " + err.Error())
	}
}
