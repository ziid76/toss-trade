package main

import (
	"fmt"
	"slices"
	"sort"
	"time"
)

const retryWorkers = 3

func retryScheduleText(p *PendingDecision) string {
	if p.RetryDue >= p.ExpiresAt {
		return "정기 재판단 전 만료 예정"
	}
	return fmt.Sprintf("%d차 예정 %s", p.Round+1, dashboardTime(p.RetryDue))
}

type retryJob struct {
	signal  PendingDecision
	trigger string
}
type retryData struct {
	price   float64
	stamp   string
	index   *IndexQuote
	metrics *Indicators
	delay   string
}

func (p retryPolicy) due(last entryRound, n int) int64 {
	minutes := p.Every
	if n == 1 {
		minutes = p.First
	}
	return last.At + int64(minutes*60)
}
func (e *engine) retryStatus(p *PendingDecision, due int64, delay string) {
	if p.RetryDue == due && p.RetryDelay == delay {
		return
	}
	p.RetryDue, p.RetryDelay = due, delay
	if due == 0 {
		return
	}
	note := "예약"
	if delay != "" {
		note = "지연 · " + delay
	}
	e.log(fmt.Sprintf("GPT 재판단 %s · %s · %s · 만료 %s · %s", note, p.Symbol, retryScheduleText(p), dashboardTime(p.ExpiresAt), p.ID))
}
func (e *engine) runRetryScheduler() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	e.log("GPT 재판단 스케줄러 시작 · 10초 간격 · 최대 3종목 병렬 수집")
	for range t.C {
		func() {
			defer func() {
				if recover() != nil {
					e.log("재판단 스케줄러 오류 · 다음 주기 재시도")
				}
			}()
			e.dispatchRetries(time.Now, e.collectRetry)
		}()
	}
}

func (e *engine) dispatchRetries(clock func() time.Time, collect func(*Config, retryJob) retryData) {
	reloadKRX()
	cfg, jobs := e.planRetries(clock)
	for _, job := range jobs {
		go e.runRetryJob(cfg, job, clock, collect)
	}
}

// Reserve work under the same lock as the entry tick. No network I/O here.
func (e *engine) planRetries(clock func() time.Time) (*Config, []retryJob) {
	s := e.store
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.loadState()
	if len(st.Rechecks) == 0 && st.PendingDecision == nil {
		return nil, nil
	}
	cfg := s.loadConfig()
	if cfg == nil {
		return nil, nil
	}
	set, c := cfg.settings(), s.gptSettings()
	now := clock().In(kst)
	type status struct {
		id, delay    string
		due, attempt int64
		round        int
	}
	snapshot := func() []status {
		out := make([]status, 0, len(st.Rechecks))
		for _, p := range st.Rechecks {
			if p == nil {
				out = append(out, status{})
				continue
			}
			out = append(out, status{p.ID, p.RetryDelay, p.RetryDue, p.RetryAttempt, p.Round})
		}
		return out
	}
	before := snapshot()
	pending := st.PendingDecision
	e.pruneWatches(st, c, set, now)
	var jobs []retryJob
	if st.Date == now.Format("2006-01-02") && set.RequireMuse && krxDay(now).beforeForce(now) {
		jobs = e.processWatches(st, c, set, s.effectiveUniverse(st.Date), now.Unix(), false)
	}
	if e.retryBusy == nil {
		e.retryBusy = map[string]bool{}
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].signal.RetryAttempt < jobs[j].signal.RetryAttempt })
	slots := max(0, retryWorkers-len(e.retryBusy))
	for i, j := range jobs {
		for _, p := range st.Rechecks {
			if p.ID == j.signal.ID {
				if i >= slots {
					e.retryStatus(p, p.RetryDue, "다른 종목 데이터 수집 중")
				} else {
					p.RetryAttempt = now.Unix()
				}
				break
			}
		}
	}
	jobs = jobs[:min(slots, len(jobs))]
	if !slices.Equal(before, snapshot()) || pending != st.PendingDecision {
		if err := s.saveState(st); err != nil {
			e.log("재판단 예약 저장 실패 · 다음 주기 재시도")
			return nil, nil
		}
	}
	for _, j := range jobs {
		e.retryBusy[j.signal.ID] = true
	}
	return cfg, jobs
}
func (e *engine) collectRetry(cfg *Config, j retryJob) retryData {
	p := j.signal
	if e.toss == nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return retryData{delay: "증권사 연결 설정 확인 필요"}
	}
	prices, times := e.fetchPrices(cfg, []string{p.Symbol})
	d := retryData{price: prices[p.Symbol], stamp: times[p.Symbol]}
	if !positive(d.price) || !freshRetryQuote(d.stamp, time.Now().Unix()) {
		d.delay = "현재가 미수신 또는 시세 지연"
		return d
	}
	market := normalizeMarket(p.Market)
	if market == "" {
		market, _ = marketForSymbol(p.Symbol, e.store.candidateMarkets())
	}
	d.index, _ = e.fetchIndexQuote(cfg, newState(), market)
	if d.index == nil || !d.index.OK {
		d.delay = "시장 지수 수집 실패"
		return d
	}
	d.metrics = e.sample(cfg, p.Symbol)
	return d
}
func (e *engine) runRetryJob(cfg *Config, j retryJob, clock func() time.Time, collect func(*Config, retryJob) retryData) {
	defer func() {
		e.store.mu.Lock()
		delete(e.retryBusy, j.signal.ID)
		e.store.mu.Unlock()
		if recover() != nil {
			e.log("재판단 처리 오류 · 다음 주기 재시도 " + j.signal.Symbol)
		}
	}()
	if now := clock(); !krxDay(now).beforeForce(now) {
		return
	}
	d := collect(cfg, j)
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.completeRetry(j, d, clock().In(kst))
}

// Reload after collection: the tick, model callback or administrator may have changed the signal.
func (e *engine) completeRetry(j retryJob, d retryData, now time.Time) {
	s := e.store
	st := s.loadState()
	c := s.gptSettings()
	cfg := s.loadConfig()
	if cfg == nil || !c.rechecksEnabled() || c.Revision != j.signal.ReviewRevision {
		return
	}
	set := cfg.settings()
	at := now.Unix()
	for i, p := range st.Rechecks {
		if p == nil || p.ID != j.signal.ID || p.Round != j.signal.Round || p.ReviewRevision != c.Revision {
			continue
		}
		r := s.comparisons().find(p.ID)
		if !validSignal(p, now, set) || !buyRole(p).matches(r, at) || r.Revision != c.Revision || r.Used != "" || r.FinalDecision != "" || r.Human != "" || c.pick(r, at).Verdict != "" || p.Round != len(r.Rounds) || p.Round < 1 || !r.hasAbstention() || r.awaiting(at, c.Wait) {
			return
		}
		if !set.RequireMuse || set.Mode != p.Mode || st.findPosition(p.Symbol) != nil || st.Cooldown[p.Symbol] > at || stopLossReentryBlocked(st, p.Symbol, set) || !slices.Contains(s.effectiveUniverse(now.Format("2006-01-02")), p.Symbol) {
			return
		}
		last := r.Rounds[p.Round-1]
		q := d.metrics
		delay := d.delay
		end := ""
		switch {
		case delay != "":
		case !positive(d.price) || !freshRetryQuote(d.stamp, at):
			delay = "현재가 미수신 또는 시세 지연"
		case d.index == nil || !d.index.OK || at-d.index.FetchedAt > 120:
			delay = "시장 지수 수집 실패"
		case q == nil || q.Bar <= 0:
			delay = "완성 분봉 미수신"
		case q.At <= last.At || q.At > at || q.Bar > at || at-q.Bar > 180 || (last.Indicators != nil && q.Bar <= last.Indicators.Bar):
			delay = "새 분봉 또는 최신 지표 대기"
		case !retryHistoryReady(st.Snapshots[p.Symbol], at):
			delay = "모멘텀·평균가 계산용 시세 부족"
		default:
			m, avg, ok := retryPrice(st, p, set, c.retryPolicy(), d.price, at)
			if pass, _ := evaluateIndexFilter(d.index, set); !pass {
				end = "시장 지수 진입 제한"
			} else if !ok {
				end = "추격 제한 또는 진입 조건 이탈"
			} else {
				req := *p
				req.Price, req.Avg30, req.Momentum, req.Avg30Deviation = d.price, avg, m, d.price/avg-1
				req.IndexChangeRate, req.IndexRecoveryPP, req.IndexTrend15m, req.IndexFetchedAt = d.index.ChangeRate, d.index.RecoveryPP, d.index.Trend15mRate, d.index.FetchedAt
				req.Indicators = q
				if s.launchRecheck(c, req, at, j.trigger) {
					p.Round++
					p.RetryAttempt = 0
					e.retryStatus(p, 0, "")
					e.log(fmt.Sprintf("GPT 매수 재판단 %d차 · %s · %s · %s", p.Round, p.Symbol, j.trigger, p.ID))
				} else {
					delay = "재판단 요청 등록 실패"
				}
			}
		}
		if end != "" {
			e.finishWatch(st, p, end, at)
			st.Rechecks = slices.Delete(st.Rechecks, i, i+1)
		} else if delay != "" {
			if p.RetryDelay == delay {
				return
			}
			e.retryStatus(p, p.RetryDue, delay)
		}
		if err := s.saveState(st); err != nil {
			e.log("재판단 상태 저장 실패 " + p.Symbol)
		}
		return
	}
}
