package main

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"
)

//go:embed timeline.js
var timelineScript string

//go:embed timeline.css
var timelineCSS string

type stockEvent struct {
	At                  int64
	Price               float64
	Kind, Label, Detail string
}
type stockTimeline struct {
	Prices      [][2]float64
	Events      []stockEvent
	Comparisons []tradeComparison
}

func (s *store) stockTimelines(day string, trades []todayTradeView, signals []*SignalRecord) map[string]*stockTimeline {
	out := map[string]*stockTimeline{}
	for _, t := range trades {
		out[t.Symbol] = &stockTimeline{}
	}
	if len(out) == 0 {
		return out
	}
	start, err := time.ParseInLocation(time.DateOnly, day, kst)
	if err != nil {
		return out
	}
	midnight := start.Unix()
	within := func(at int64) bool { return at >= midnight && at < midnight+86400 }
	add := func(sym string, at int64, p float64, k, l, d string) {
		c := out[sym]
		if c == nil || (at != 0 && !within(at)) {
			return
		}
		if at > 0 {
			at -= midnight
		} else {
			at = -1
		}
		c.Events = append(c.Events, stockEvent{at, p, k, l, d})
	}
	// T is when the engine saw the quote. Qt can be earlier, so only the
	// observed series is plotted at Qt. Simulations always advance at T.
	paths := make(map[string][]replayQuote)
	session := krxDay(start)
	if f, err := os.Open(s.candLogFile(day)); err == nil {
		defer f.Close()
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			var row replayQuote
			if json.Unmarshal(scan.Bytes(), &row) != nil || out[row.S] == nil || !positive(row.P) {
				continue
			}
			at := row.Qt
			if at == 0 {
				at = row.T
			}
			if within(at) {
				c := out[row.S]
				c.Prices = append(c.Prices, [2]float64{float64(at - midnight), row.P})
				if row.Qt >= session.open.Unix() && row.T < session.close.Unix() && row.Qt <= row.T && row.T-row.Qt <= 75 {
					paths[row.S] = append(paths[row.S], row)
				}
			}
		}
	}
	judgments := map[string][]*ModelJudgment{}
	for _, j := range s.loadModelJudgments() {
		if j != nil {
			judgments[j.DecisionID] = append(judgments[j.DecisionID], j)
		}
	}
	rows := s.comparisons()
	for _, a := range signals {
		if a == nil || a.Date != day || out[a.Symbol] == nil {
			continue
		}
		side, kind, label := a.Side, "buy", "매수"
		if side == "SELL" {
			kind, label = "sell", "매도"
		} else {
			side = "BUY"
		}
		add(a.Symbol, a.CreatedAt, a.SignalPrice, kind, label+" 신호", a.Reason)
		reviewed := map[string]bool{}
		if r := rows.find(a.ID); r != nil {
			for i, round := range r.Rounds {
				for _, v := range round.Votes {
					if v.Verdict == "" || v.Verdict == "pending" {
						continue
					}
					reviewed[v.Model] = true
					at := v.ReceivedAt
					if at == 0 && i == 0 {
						for _, j := range judgments[a.ID] {
							if j.Model == v.Model && j.Action == v.Verdict && (len(r.Rounds) == 1 || j.ReceivedAt < r.Rounds[1].At) {
								at = j.ReceivedAt
								break
							}
						}
					}
					add(a.Symbol, at, 0, "ai", fmt.Sprintf("AI · %d차 %s · %s", i+1, v.Model, signalVerdict(v.Verdict, side)), v.Reason)
				}
			}
		}
		for _, j := range judgments[a.ID] {
			if !reviewed[j.Model] {
				add(a.Symbol, j.ReceivedAt, 0, "ai", "AI · "+j.Model+" · "+signalVerdict(j.Action, side), j.Reason)
			}
		}
		if a.FinalDecision != "" {
			add(a.Symbol, a.DecisionAt, 0, "decision", label+" 판단 · "+signalVerdict(a.FinalDecision, side), "")
		}
	}
	s.compareTimeline(day, out, paths, trades, signals)
	for _, t := range trades {
		if out[t.Symbol] == nil {
			continue
		}
		if within(t.BuyTimeUnix) || t.BuyTimeUnix == 0 && t.Date == day {
			add(t.Symbol, t.BuyTimeUnix, t.BuyPrice, "buy", fmt.Sprintf("매수 체결 · %d주", t.Qty), "")
		}
		if t.Status == "CLOSED" && (within(t.SellUnix) || t.SellUnix == 0 && t.Date == day) {
			add(t.Symbol, t.SellUnix, t.SellPrice, "sell", fmt.Sprintf("매도 체결 · %d주", t.Qty), t.SellReason)
		}
	}
	for _, c := range out {
		sort.SliceStable(c.Events, func(i, j int) bool { return uint64(c.Events[i].At) < uint64(c.Events[j].At) })
		for i, e := range c.Events {
			if e.Label == "매수 신호" && e.At >= 0 {
				c.Events[i].Label = "최초 매수 신호"
				break
			}
		}
	}
	return out
}
