package main

import (
	"math"
	"sort"
)

// Risk events come from the unfiltered baseline. They are independent of
// which candidates the alternative strategy accepts or the user displays.
type riskEvent struct {
	at           int64
	symbol, kind string
}
type riskWindow struct {
	events     []riskEvent
	stops      int
	pauseUntil int64
	recent     []bool
	failures   map[string]int
}

func (r *riskWindow) observe(x *SignalRecord, b map[int]minutePoint, end int, tp, sl float64) {
	if p, ok := b[5]; ok {
		kind := "up"
		if p.Price < x.SignalPrice {
			kind = "down"
		}
		r.events = append(r.events, riskEvent{x.CreatedAt + p.Seconds, x.Symbol, kind})
	}
	for i := 1; i <= end; i++ {
		p, ok := b[i]
		if !ok {
			return
		}
		rate := (p.Price - x.SignalPrice) / x.SignalPrice
		kind := "closed"
		switch {
		case rate <= sl:
			kind = "stop"
		case rate >= tp:
		case i < end:
			continue
		}
		r.events = append(r.events, riskEvent{x.CreatedAt + p.Seconds, x.Symbol, kind})
		return
	}
}

// Replay each query independently: the extra two minutes of observation
// can overlap a later signal, so a mutable forward-only cursor is unsafe.
func (r riskWindow) check(at int64, symbol string) (string, int) {
	r.failures = map[string]int{}
	for _, e := range r.events {
		if e.at >= at {
			break
		}
		switch e.kind {
		case "down", "up":
			r.recent = append(r.recent, e.kind == "down")
			if len(r.recent) > 5 {
				r.recent = r.recent[1:]
			}
		case "stop":
			r.stops++
			r.failures[e.symbol]++
			if r.stops == 2 {
				r.pauseUntil = e.at + 1800
			}
			if r.stops >= 3 {
				return "dailyStop", 85
			}
		case "closed":
			r.stops = 0
		}
	}
	if at < r.pauseUntil {
		return "stopCooldown", 85
	}
	if r.failures[symbol] >= 2 {
		return "repeatFailure", 85
	}
	down := 0
	for _, d := range r.recent {
		if d {
			down++
		}
	}
	if down >= 4 && len(r.recent) == 5 {
		return "", 95
	}
	return "", 85
}

func (s *store) riskHistory(list []*SignalRecord, end int, tp, sl float64) map[string]*riskWindow {
	windows := map[string]*riskWindow{}
	var paths signalPaths
	day := ""
	for _, x := range list {
		if x == nil || x.Side != "BUY" || x.Date == "" {
			continue
		}
		key := x.Date + "/" + x.Mode
		if windows[key] == nil {
			windows[key] = &riskWindow{}
		}
		if x.Date != day {
			day = x.Date
			paths = s.loadPaths(day)
		}
		_, b := minutePath(x, paths[x.ID])
		windows[key].observe(x, b, end, tp, sl)
	}
	for _, w := range windows {
		sort.SliceStable(w.events, func(i, j int) bool { return w.events[i].at < w.events[j].at })
	}
	return windows
}

type entryGrade struct {
	Minute   int            `json:"minute"`
	Score    int            `json:"score"`
	Required int            `json:"required"`
	Points   map[string]int `json:"points"`
	Missing  []string       `json:"missing,omitempty"`
	Reason   string         `json:"reason,omitempty"`
}

func gradeEntry(x *SignalRecord, b map[int]minutePoint, m int, r *riskWindow) entryGrade {
	g := entryGrade{Minute: m, Required: 85, Points: map[string]int{}}
	p := b[m]
	now := x.CreatedAt + p.Seconds
	g.Reason, g.Required = r.check(now, x.Symbol)
	q := x.Indicators
	if q == nil || q.At < x.CreatedAt-60 || q.At > now {
		if g.Reason == "" {
			g.Reason = "noTimelyIndicators"
		}
		return g
	}
	v := q.Values
	for _, k := range []string{"vwap", "ema5", "rs15_pp", "rvol5", "spread_pct", "roc15_pct"} {
		if _, ok := v[k]; !ok {
			g.Missing = append(g.Missing, k)
		}
	}
	add := func(k string, n int, pass bool) {
		if pass {
			g.Points[k] = n
			g.Score += n
		} else {
			g.Points[k] = 0
		}
	}
	// Use the recorded EMA as a seed and observed prices as minute-close proxies.
	ema := v["ema5"]
	high := x.SignalPrice
	for i := 1; i <= m; i++ {
		ema += (b[i].Price - ema) / 3
		high = math.Max(high, b[i].Price)
	}
	recent := b[m-2].Price
	rising := p.Price > b[m-1].Price && b[m-1].Price >= recent && p.Price > b[m-3].Price
	higherLow := math.Min(p.Price, b[m-1].Price) >= math.Min(recent, b[m-3].Price)
	rs, hasRS := v["rs15_pp"]
	roc, hasROC := v["roc15_pct"]
	spread, hasSpread := v["spread_pct"]
	add("vwap", 20, positive(v["vwap"]) && p.Price >= v["vwap"])
	add("ema", 15, positive(v["ema5"]) && ema > v["ema5"] && p.Price >= ema)
	add("trend", 15, rising)
	add("relativeStrength", 15, hasRS && rs >= 0.6)
	add("volume", 15, v["rvol5"] >= 1.2)
	add("higherLow", 10, higherLow)
	add("spread", 5, hasSpread && spread >= 0 && spread <= 0.2)
	// Stock return minus relative strength recovers the matching index return.
	add("index", 5, hasRS && hasROC && roc-rs > 0)
	if g.Reason != "" {
		return g
	}
	switch {
	case !positive(v["vwap"]) || !positive(v["ema5"]) || !hasRS:
		g.Reason = "missingCore"
	case hasRS && hasROC && roc-rs < 0 && rs < 0:
		g.Reason = "weakMarketAndStock"
	case hasSpread && spread > 0.2:
		g.Reason = "wideSpread"
	case p.Price < high*0.995:
		g.Reason = "offHigh"
	case p.Price <= x.SignalPrice || !rising:
		g.Reason = "weakTrend"
	case g.Points["vwap"] == 0 || g.Points["ema"] == 0:
		g.Reason = "belowReference"
	case g.Score < g.Required:
		g.Reason = "lowScore"
	}
	return g
}

func adaptiveEntry(x *SignalRecord, b map[int]minutePoint, wait, end int, tp, sl float64, r *riskWindow, row map[string]any) (entryReplay, string) {
	g := gradeEntry(x, b, wait, r)
	if wait == 3 && (g.Reason == "missingCore" || g.Reason == "noTimelyIndicators" ||
		(g.Score >= 70 && (g.Reason == "weakTrend" || g.Reason == "lowScore" || g.Reason == "belowReference"))) {
		row["initialGrade"] = g
		g = gradeEntry(x, b, 5, r)
	}
	row["grade"] = g
	if g.Reason != "" {
		return entryReplay{}, g.Reason
	}
	start := g.Minute + 1
	// A time-exit decision uses only prices already observed. Execute on the
	// next sample, retaining earlier hard stops and take profits.
	result := replayEntry(b, start, end, tp, sl)
	ema := x.Indicators.Values["ema5"]
	peak := result.Buy
	for i := 1; i < result.Exit; i++ {
		p := b[i].Price
		ema += (p - ema) / 3
		if i <= start {
			continue
		}
		peak = math.Max(peak, p)
		age := i - start
		if age == 5 {
			row["belowVwapAt5"] = p < x.Indicators.Values["vwap"]
		}
		if age == 10 {
			row["stalledAt10"] = peak < result.Buy*1.003
		}
		if (age == 15 && p < result.Buy && p < ema) || (age == 30 && peak < result.Buy*1.003 && p <= result.Buy) {
			if i+1 == result.Exit && result.Reason != "TIME" {
				break
			}
			result.Exit = i + 1
			result.Sell = b[i+1].Price
			result.Net = 100 * netOfCosts(result.Sell/result.Buy-1)
			result.Reason = "STALE"
			break
		}
	}
	return result, "entered"
}
