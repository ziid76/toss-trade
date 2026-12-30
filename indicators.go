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
	bars      quantBars
	source    minuteEvidence
	At        int64              `json:"observed_at"`
	Bar       int64              `json:"bar_start,omitempty"`
	BarEnd    int64              `json:"bar_end,omitempty"`
	Market    string             `json:"market"`
	Estimated bool               `json:"estimated_market,omitempty"`
	Values    map[string]float64 `json:"values"`
}
type quantBar struct{ h, l, c, v float64 }
type quantBars map[int64]quantBar

// Keep the source labels independently of the normalized tape. Do not log
// raw response bodies, request headers or account information.
type minuteEvidence struct {
	first, last time.Time
	lastClose   float64
	atOpen      bool
}

func (m *minuteEvidence) observe(open, cutoff, t time.Time, close float64) {
	if t.Equal(open) {
		m.atOpen = true
	}
	if !t.After(open) || t.After(cutoff) {
		return
	}
	if m.first.IsZero() || t.Before(m.first) {
		m.first = t
	}
	if t.After(m.last) {
		m.last = t
		m.lastClose = close
	}
}

// Toss 1m timestamps mark the right edge. Keep engine tapes keyed by start.
// This conversion is specific to minute candles, never trades or daily bars.
func minuteStart(t time.Time) int64 { return t.Unix() - 60 }
func readBars(data any, bars quantBars) {
	decodeMinuteBars(data, bars, nil)
}

func decodeMinuteBars(data any, bars quantBars, observe func(time.Time, float64)) {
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
		if t.Second() != 0 || t.Nanosecond() != 0 {
			continue
		}
		if observe != nil {
			observe(t, c)
		}
		bars[minuteStart(t)] = quantBar{h, l, c, v}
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
	q.BarEnd = end + 60
	q.bars = b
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
				prices[minuteStart(indexTime(m))] = p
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
	q := e.sampleAt(sym, e.now().In(kst), get)
	if q != nil {
		q.At = time.Now().Unix()
		e.store.quant.Store(sym, q)
		if m := q.source; !m.last.IsZero() && q.BarEnd > 0 {
			e.noteOnce("minute-source:"+m.last.Format(time.DateOnly)+":"+sym,
				fmt.Sprintf("분봉 원본 대조 %s · 개장 정각 라벨 %t · 개장 후 첫 %s · 마지막 %s 종가 %g · 내부 마지막 시작 %s · 완료 %d개",
					sym, m.atOpen, m.first.Format("15:04:05"), m.last.Format("15:04:05"), m.lastClose, time.Unix(q.Bar, 0).In(kst).Format("15:04:05"), len(q.bars)))
		}
	}
	return q
}

// The caller serializes samples per symbol. Only completed regular-session bars are eligible.
func (e *engine) sampleAt(sym string, now time.Time, get func(string, url.Values) any) *Indicators {
	now = now.In(kst)
	session := krxDay(now)
	start := session.open
	end := now.Truncate(time.Minute).Add(-time.Minute)
	if !session.active(end) {
		return nil
	}
	market, estimated := marketForSymbol(sym, e.store.candidateMarkets())
	q := &Indicators{Market: market, Estimated: estimated, Values: map[string]float64{}}
	candles := func(before time.Time) any {
		return get("candles", url.Values{"symbol": {sym}, "interval": {"1m"}, "count": {"200"}, "before": {before.Format(time.RFC3339)}, "adjusted": {"false"}})
	}
	b := quantBars{}
	cutoff := end.Add(time.Minute)
	observe := func(t time.Time, close float64) { q.source.observe(start, cutoff, t, close) }
	resp := candles(cutoff)
	decodeMinuteBars(resp, b, observe)
	if end.Sub(start) >= 200*time.Minute {
		// A normal KRX session fits two pages. An absent cursor must not
		// silently discard the open when a full first page was returned.
		next := end.Add(-199 * time.Minute)
		if t, err := time.Parse(time.RFC3339Nano, toString(asMap(apiResult(resp))["nextBefore"])); err == nil && t.After(start) && t.Before(end) {
			next = t
		}
		decodeMinuteBars(candles(next), b, observe)
	}
	// At most one targeted retry, also covering delayed opening prints.
	// Only accept actual OHLCV. Never interpolate a missing interval.
	for ts := end.Unix(); ts >= start.Unix(); ts -= 60 {
		if _, ok := b[ts]; ok {
			continue
		}
		if resp != nil {
			extra := quantBars{}
			decodeMinuteBars(candles(time.Unix(ts+60, 0).In(kst)), extra, observe)
			for k, bar := range extra {
				if k >= start.Unix() && k <= ts {
					if _, seen := b[k]; !seen {
						b[k] = bar
					}
				}
			}
		}
		break
	}
	for ts := range b {
		if ts < start.Unix() || ts > end.Unix() {
			delete(b, ts)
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
	idx := get("market-indicators/"+market+"/candles", url.Values{"interval": {"1m"}, "count": {"16"}, "before": {end.Add(time.Minute).Format(time.RFC3339)}})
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
			if close := krxDay(d).close; !before.Before(close) {
				before = close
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
	if now := e.now(); !krxDay(now).active(now) || !e.quantMu.TryLock() {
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
