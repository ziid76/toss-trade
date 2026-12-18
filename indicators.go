package main

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sync"
	"time"
)

// Rates in this record are percentages, not fractions. A missing key means unavailable.
type Indicators struct {
	At        int64              `json:"observed_at"`
	Bar       int64              `json:"bar_start,omitempty"`
	Market    string             `json:"market"`
	Estimated bool               `json:"estimated_market,omitempty"`
	Values    map[string]float64 `json:"values"`
}
type quantBar struct{ h, l, c, v float64 }
type quantBars map[int64]quantBar

func readBars(data any, bars quantBars) {
	for _, item := range indexItems(data, "candles") {
		m := asMap(item)
		t := indexTime(m)
		h, _ := toFloat(m["highPrice"])
		l, _ := toFloat(m["lowPrice"])
		c, _ := toFloat(m["closePrice"])
		v, ok := toFloat(m["volume"])
		if t.IsZero() || !positive(l) || !positive(h) || !positive(c) || c < l || c > h || !ok || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		bars[t.Unix()] = quantBar{h, l, c, v}
	}
}
func (b quantBars) volume5(end int64) (float64, bool) {
	sum := 0.0
	for i := 0; i < 5; i++ {
		bar, ok := b[end-int64(i)*60]
		if !ok {
			return 0, false
		}
		sum += bar.v
	}
	return sum, true
}

func (q *Indicators) calculate(b quantBars, start, end int64, history []float64, index any) {
	v := q.Values
	last, ok := b[end]
	if !ok {
		return
	}
	q.Bar = end
	v["close"] = last.c
	for _, n := range []int64{1, 5, 15, 30} {
		if ref := end - n*60; ref >= start && b[ref].c > 0 {
			v[fmt.Sprintf("roc%d_pct", n)] = (last.c/b[ref].c - 1) * 100
		}
	}
	if roc, ok := v["roc15_pct"]; ok {
		prices := map[int64]float64{}
		for _, item := range indexItems(index, "candles") {
			m := asMap(item)
			p, _ := toFloat(m["closePrice"])
			if positive(p) {
				prices[indexTime(m).Unix()] = p
			}
		}
		if prices[end] > 0 && prices[end-900] > 0 {
			v["rs15_pp"] = roc - (prices[end]/prices[end-900]-1)*100
		}
	}
	if vol, ok := b.volume5(end); ok && end-start >= 240 && len(history) >= 3 {
		sum := 0.0
		for _, x := range history {
			sum += x
		}
		if sum > 0 {
			v["rvol5"] = vol * float64(len(history)) / sum
			v["rvol_days"] = float64(len(history))
		}
	}
	var pv, vol, ema5, ema20, atr, prev float64
	complete := true
	n := 0
	for ts := start; ts <= end; ts += 60 {
		bar, ok := b[ts]
		if !ok {
			complete = false
			n = 0
			prev = 0
			atr = 0
			continue
		}
		n++
		vol += bar.v
		pv += (bar.h + bar.l + bar.c) / 3 * bar.v
		if n == 1 {
			ema5, ema20 = bar.c, bar.c
		} else {
			ema5 += (bar.c - ema5) / 3
			ema20 += (bar.c - ema20) * 2 / 21
		}
		tr := bar.h - bar.l
		if prev > 0 {
			tr = math.Max(tr, math.Max(math.Abs(bar.h-prev), math.Abs(bar.l-prev)))
		}
		if n <= 14 {
			atr += tr / 14
		} else {
			atr += (tr - atr) / 14
		}
		prev = bar.c
	}
	if complete && vol > 0 {
		v["vwap"] = pv / vol
		v["vs_vwap_pct"] = (last.c/v["vwap"] - 1) * 100
	}
	if n >= 5 {
		v["ema5"] = ema5
	}
	if n >= 20 {
		v["ema20"] = ema20
		v["ema_gap_pct"] = (ema5/ema20 - 1) * 100
	}
	if n >= 14 {
		v["atr14"] = atr
		v["atr_pct"] = atr / last.c * 100
	}
}
func (q *Indicators) book(data any, now time.Time) {
	m := asMap(apiResult(data))
	ts := indexTime(m)
	if ts.IsZero() || ts.After(now.Add(2*time.Second)) || now.Sub(ts) > 90*time.Second {
		return
	}
	ask, bid := math.Inf(1), 0.0
	for _, x := range asList(m["asks"]) {
		p, _ := toFloat(asMap(x)["price"])
		if positive(p) {
			ask = math.Min(ask, p)
		}
	}
	for _, x := range asList(m["bids"]) {
		p, _ := toFloat(asMap(x)["price"])
		if positive(p) {
			bid = math.Max(bid, p)
		}
	}
	if positive(ask) && bid > 0 && ask >= bid {
		q.Values["spread_pct"] = 200 * (ask - bid) / (ask + bid)
	}
}

func (s *store) latestIndicators(sym string, at int64) *Indicators {
	if x, ok := s.quant.Load(sym); ok {
		q := x.(*Indicators)
		if q.At <= at && at-q.At <= 120 {
			return q
		}
	}
	return nil
}

// Cache prior-day minute volumes for the current trading day. No current-day lookahead.
type volumeCache struct {
	day  string
	days []time.Time
	bars quantBars
}

func (e *engine) sample(cfg *Config, sym string) *Indicators {
	lock, _ := e.sampleLocks.LoadOrStore(sym, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	if !mu.TryLock() {
		return e.store.latestIndicators(sym, time.Now().Unix())
	}
	defer mu.Unlock()
	if e.toss == nil || cfg == nil || cfg.ClientID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()
	get := func(path string, params url.Values) any {
		if ctx.Err() != nil {
			return nil
		}
		status, data, _, err := e.toss.apiCallContext(ctx, cfg, "GET", "/api/v1/"+path, params, nil, "")
		if status == 429 {
			cancel()
		}
		if err != nil || status != 200 {
			return nil
		}
		return data
	}
	q := e.sampleAt(sym, time.Now().In(kst), get)
	if q != nil {
		q.At = time.Now().Unix()
		e.store.quant.Store(sym, q)
	}
	return q
}

// The caller serializes samples per symbol. Only completed regular-session bars are eligible.
func (e *engine) sampleAt(sym string, now time.Time, get func(string, url.Values) any) *Indicators {
	start := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, kst)
	end := now.Truncate(time.Minute).Add(-time.Minute)
	if end.Before(start) || end.Sub(start) >= 390*time.Minute || now.Weekday() == time.Saturday || now.Weekday() == time.Sunday {
		return nil
	}
	market, estimated := marketForSymbol(sym, e.store.candidateMarkets())
	q := &Indicators{Market: market, Estimated: estimated, Values: map[string]float64{}}
	candles := func(before time.Time) any {
		return get("candles", url.Values{"symbol": {sym}, "interval": {"1m"}, "count": {"200"}, "before": {before.Format(time.RFC3339)}, "adjusted": {"false"}})
	}
	b := quantBars{}
	resp := candles(end)
	readBars(resp, b)
	if end.Sub(start) >= 200*time.Minute {
		if next := toString(asMap(apiResult(resp))["nextBefore"]); next != "" {
			if t, err := time.Parse(time.RFC3339Nano, next); err == nil {
				readBars(candles(t), b)
			}
		}
	}
	q.book(get("orderbook", url.Values{"symbol": {sym}}), now.Add(2*time.Second))
	if b[end.Unix()].c == 0 && end.After(start) {
		end = end.Add(-time.Minute)
	}
	if b[end.Unix()].c == 0 {
		if len(q.Values) == 0 {
			return nil
		}
		return q
	}
	idx := get("market-indicators/"+market+"/candles", url.Values{"interval": {"1m"}, "count": {"16"}, "before": {end.Format(time.RFC3339)}})
	var hist []float64
	day := now.Format("2006-01-02")
	cache := volumeCache{day: day, bars: quantBars{}}
	if x, ok := e.volumes.Load(sym); ok && x.(volumeCache).day == day {
		cache = x.(volumeCache)
	}
	if len(cache.days) == 0 {
		daily := get("candles", url.Values{"symbol": {sym}, "interval": {"1d"}, "count": {"6"}})
		for _, x := range indexItems(daily, "candles") {
			d := indexTime(asMap(x))
			if !d.IsZero() && d.Format("2006-01-02") < day && len(cache.days) < 5 {
				cache.days = append(cache.days, time.Date(d.Year(), d.Month(), d.Day(), end.Hour(), end.Minute(), 0, 0, kst))
			}
		}
	}
	for _, d := range cache.days {
		target := time.Date(d.Year(), d.Month(), d.Day(), end.Hour(), end.Minute(), 0, 0, kst)
		if _, ok := cache.bars.volume5(target.Unix()); !ok {
			before := target.Add(90 * time.Minute)
			if before.Hour()*60+before.Minute() > 929 {
				before = time.Date(d.Year(), d.Month(), d.Day(), 15, 29, 0, 0, kst)
			}
			data := candles(before)
			if data == nil {
				break
			}
			readBars(data, cache.bars)
		}
		if vol, ok := cache.bars.volume5(target.Unix()); ok {
			hist = append(hist, vol)
		}
	}
	e.volumes.Store(sym, cache)
	q.calculate(b, start.Unix(), end.Unix(), hist, idx)
	return q
}

func (e *engine) refreshSamples(cfg *Config, st *State) {
	if len(st.positions()) == 0 && st.PendingDecision == nil && len(st.Rechecks) == 0 {
		return
	}
	if !e.quantMu.TryLock() {
		return
	}
	syms := map[string]bool{}
	for _, p := range st.Rechecks {
		if p != nil {
			syms[p.Symbol] = true
		}
	}
	for _, p := range st.positions() {
		syms[p.Symbol] = true
	}
	if p := st.PendingDecision; p != nil {
		syms[p.Symbol] = true
	}
	go func() {
		defer e.quantMu.Unlock()
		for sym := range syms {
			if q := e.store.latestIndicators(sym, time.Now().Unix()); q == nil || time.Now().Unix()-q.At >= 45 {
				e.sample(cfg, sym)
			}
		}
	}()
}
