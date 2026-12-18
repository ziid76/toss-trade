package main

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type dashboardQuote struct {
	Price       float64
	At, Checked int64
}
type dashboardQuotes struct {
	mu       sync.Mutex
	bySymbol map[string]dashboardQuote
}

func (d *dashboardQuotes) record(prices map[string]float64, times map[string]string, now int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bySymbol == nil {
		d.bySymbol = map[string]dashboardQuote{}
	}
	for sym, price := range prices {
		t := indexTime(map[string]any{"timestamp": times[sym]})
		old := d.bySymbol[sym]
		if !positive(price) || t.IsZero() || t.Unix() > now+5 || t.Unix() < old.At {
			continue
		}
		d.bySymbol[sym] = dashboardQuote{price, t.Unix(), max(old.Checked, now)}
	}
}

// Supplement only missing quotes on today's screen. Never feed these into order decisions.
func (s *server) signalQuotes(cfg *Config, st *State, symbols map[string]bool, now time.Time) map[string]dashboardQuote {
	d := &s.store.screenQuotes
	out := map[string]dashboardQuote{}
	date := now.Format("2006-01-02")
	d.mu.Lock()
	if d.bySymbol == nil {
		d.bySymbol = map[string]dashboardQuote{}
	}
	var need []string
	for sym := range symbols {
		q := d.bySymbol[sym]
		if time.Unix(q.At, 0).In(kst).Format("2006-01-02") == date {
			out[sym] = q
		} else if pts := st.Snapshots[sym]; st.Date == date && len(pts) > 0 {
			last := pts[len(pts)-1]
			if positive(last[1]) && time.Unix(int64(last[0]), 0).In(kst).Format("2006-01-02") == date {
				out[sym] = dashboardQuote{Price: last[1], At: int64(last[0])}
			}
		}
		if s.toss != nil && cfg.ClientID != "" && cfg.ClientSecret != "" && now.Unix()-q.Checked >= 30 && now.Unix()-out[sym].At >= 60 && len(need) < 20 {
			need = append(need, sym)
			q.Checked = now.Unix()
			d.bySymbol[sym] = q
		}
	}
	d.mu.Unlock()
	if len(need) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		code, data, _, err := s.toss.apiCallContext(ctx, cfg, "GET", "/api/v1/prices", url.Values{"symbols": {strings.Join(need, ",")}}, nil, "")
		if err == nil && code == 200 {
			prices := map[string]float64{}
			times := map[string]string{}
			for _, it := range asList(apiResult(data)) {
				m := asMap(it)
				sym := toString(m["symbol"])
				if !symbols[sym] {
					continue
				}
				prices[sym], _ = toFloat(m["lastPrice"])
				times[sym] = toString(m["timestamp"])
			}
			d.record(prices, times, time.Now().Unix())
			d.mu.Lock()
			for _, sym := range need {
				q := d.bySymbol[sym]
				if time.Unix(q.At, 0).In(kst).Format("2006-01-02") == date {
					out[sym] = q
				}
			}
			d.mu.Unlock()
		}
	}
	return out
}

type dashboardVote struct{ Model, Role, Action, Reason, Round string }
type dashboardSignal struct {
	NextRetry, RetryDelay                                                       string
	ID, Symbol, Name, Mode, Side, Time, Reason, Decision, Fill, QuoteAt, Expiry string
	Price, Current, Change                                                      float64
	Qty                                                                         int64
	Waiting, Stale, Filled                                                      bool
	Votes                                                                       []dashboardVote
}

func signalVerdict(action, side string) string {
	if action == "hold" && side == "BUY" {
		return "매수 보류"
	}
	if label := verdictLabel(action); label != "" {
		return label
	}
	switch action {
	case "mechanical":
		return "규칙 실행"
	case "expired":
		return "만료"
	case "cancelled", "superseded", "cancel":
		return "취소"
	case "":
		return "최종 기록 없음"
	}
	return action
}
func dashboardTime(at int64) string {
	if at <= 0 {
		return "—"
	}
	return time.Unix(at, 0).In(kst).Format("15:04:05")
}
func (s *server) dashboardSignals(cfg *Config, st *State, signals []*SignalRecord, trades []*TradeRecord, date string, now time.Time) []dashboardSignal {
	var list []*SignalRecord
	symbols := map[string]bool{}
	for _, a := range signals {
		if a != nil && a.Date == date {
			list = append(list, a)
			symbols[a.Symbol] = true
		}
	}
	out := make([]dashboardSignal, 0, len(list))
	if len(list) == 0 {
		return out
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt > list[j].CreatedAt })
	quotes := map[string]dashboardQuote{}
	if date == now.Format("2006-01-02") {
		quotes = s.signalQuotes(cfg, st, symbols, now)
	}
	rows := s.store.comparisons()
	judgments := map[string][]*ModelJudgment{}
	for _, j := range s.store.loadModelJudgments() {
		if j != nil {
			judgments[j.DecisionID] = append(judgments[j.DecisionID], j)
		}
	}
	fills := map[string]int64{}
	for _, t := range trades {
		if t != nil && t.EntryID != "" {
			fills[t.EntryID] += t.Qty
		}
	}
	roles := s.store.gptSettings()
	for _, a := range list {
		x := dashboardSignal{ID: a.ID, Symbol: a.Symbol, Name: a.Name, Mode: a.Mode, Side: a.Side, Time: dashboardTime(a.CreatedAt), Reason: a.Reason, Price: a.SignalPrice, Qty: a.QtyEst, Fill: "체결 기록 없음"}
		if x.Side == "" {
			x.Side = "BUY"
		}
		if x.Reason == "" {
			if x.Side == "BUY" && a.Avg30 > 0 {
				x.Reason = fmt.Sprintf("모멘텀 %s · 30분 평균 %s원 대비 %s", pctString(a.Momentum), fmtNum(a.Avg30), pctString(a.SignalPrice/a.Avg30-1))
			} else {
				x.Reason = "발생 사유 미기록"
			}
		}
		if q := quotes[a.Symbol]; q.Price > 0 {
			x.Current = q.Price
			x.QuoteAt = dashboardTime(q.At)
			x.Stale = now.Unix()-q.At > 120
			if a.SignalPrice > 0 {
				x.Change = (q.Price/a.SignalPrice - 1) * 100
			}
		}
		if x.Side == "BUY" && fills[a.ID] > 0 {
			x.Filled = true
			x.Fill = fmt.Sprintf("%d주 매수 체결", fills[a.ID])
		} else if a.HasResult {
			x.Filled = true
			x.Fill = "매도 체결"
			if x.Side == "BUY" {
				x.Fill = "매수 체결"
			}
		}
		final := a.FinalDecision
		seen := map[string]bool{}
		add := func(model, role, action, reason, round string) {
			if model == "" || action == "" {
				return
			}
			seen[normalizeModelName(model)] = true
			x.Votes = append(x.Votes, dashboardVote{model, role, signalVerdict(action, x.Side), reason, round})
		}
		r := rows.find(a.ID)
		if r != nil {
			if final == "" {
				final = r.FinalDecision
			}
			vote := func(v modelReview, round string) {
				role := "참고"
				if v.Model == r.Model && (len(r.Rounds) > 0 || (roles.internal() && roles.Revision == r.Revision)) {
					role = "주도"
				}
				if v.Model == r.BackupModel {
					role = "백업"
				}
				if v.Model == r.Leader && r.Used != "" && !seen[normalizeModelName(v.Model)] && v.Verdict == final {
					role = "채택"
				}
				if final == "mechanical" {
					role = "참고"
				}
				add(v.Model, role, v.Verdict, v.Reason, round)
			}
			if len(r.Rounds) > 0 {
				for i := len(r.Rounds) - 1; i >= 0; i-- {
					a := r.Rounds[i]
					for _, v := range a.Votes {
						vote(v, fmt.Sprintf("%d차 · %s · %s원 · %s", i+1, dashboardTime(a.At), fmtNum(a.Price), a.Trigger))
					}
				}
			} else {
				for _, v := range r.reviews() {
					vote(v, "")
				}
			}
			if r.Final != nil {
				name := r.Final.Model
				if name == "" {
					name = r.FinalModel
				}
				add(name, "최종", r.Final.Verdict, r.Final.Reason, "")
				seen[normalizeModelName(name+"(최종)")] = true
			}
		}
		js := judgments[a.ID]
		for i := len(js) - 1; i >= 0; i-- {
			j := js[i]
			if seen[normalizeModelName(j.Model)] {
				continue
			}
			role := "참고"
			if j.Applied {
				role = "반영"
			}
			add(j.Model, role, j.Action, j.Reason, "")
		}
		if r != nil && !seen["muse"] {
			add("Muse", "", r.Muse, r.MuseReason, "")
		}
		x.Decision = signalVerdict(final, x.Side)
		if final == "" && !x.Filled {
			if p := st.PendingDecision; p != nil && p.ID == a.ID {
				x.Waiting = true
				x.Decision = "매수 검토 중"
				x.Expiry = dashboardTime(p.ExpiresAt)
			}
			if p := st.PendingSell; p != nil && p.ID == a.ID {
				x.Waiting = true
				x.Decision = "매도 검토 중"
				x.Expiry = dashboardTime(p.ExpiresAt)
			}
			for _, p := range st.Rechecks {
				if p != nil && p.ID == a.ID {
					x.Waiting = true
					x.Decision = "재판단 대기"
					if p.RetryDue > 0 {
						x.NextRetry = retryScheduleText(p)
						x.RetryDelay = p.RetryDelay
						if x.RetryDelay == "" && now.Unix() >= p.RetryDue+20 {
							x.RetryDelay = "예정 시각 경과 · 스케줄러 처리 대기"
						}
					}
					x.Expiry = dashboardTime(p.ExpiresAt)
					if r != nil && r.Verdict == "pending" {
						x.Decision = "재판단 중"
					}
				}
			}
			if x.Waiting && r != nil {
				pick := roles.pick(r, now.Unix()).Verdict
				if pick != "" {
					x.NextRetry, x.RetryDelay = "", ""
					x.Decision = "엔진 반영 대기"
				}
				if a.Mode == "live" && (pick == "approve" || pick == "sell") {
					switch r.Human {
					case "":
						x.Decision = "관리자 확인 대기"
					case "approve":
						x.Decision = "관리자 승인 · 실행 대기"
					case "reject":
						x.Decision = "관리자 거절 · 반영 대기"
					}
				}
			}
		}
		out = append(out, x)
	}
	return out
}
