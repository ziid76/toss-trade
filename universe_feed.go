package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// No accessToken(), apiCall(), order, account or engine client in this process.
type universeFeed struct {
	st                       *store
	dir                      string
	now                      func() time.Time
	next                     time.Time
	sessionStart, checkAfter time.Time
	fetch                    func(string, url.Values) (any, error)
}

func (f *universeFeed) get(path string, params url.Values) (any, error) {
	switch path {
	case "stocks", "candles", "orderbook", "market-indicators/KOSPI/candles", "market-indicators/KOSDAQ/candles":
	default:
		return nil, errors.New("unsupported shadow endpoint")
	}
	if f.fetch != nil {
		return f.fetch(path, params)
	}
	if wait := time.Until(f.next); wait > 0 {
		time.Sleep(wait)
	}
	// 초기 과거 분봉 준비에 수십 분이 걸려도 변경된 휴장을 다음 분에 반영한다.
	if now := f.now(); !f.sessionStart.IsZero() && !now.Before(f.checkAfter) {
		reloadKRX()
		start, slot := universeSlot(now)
		if slot < 0 || !start.Equal(f.sessionStart) {
			return nil, errors.New("shadow schedule changed")
		}
		f.checkAfter = now.Add(time.Minute)
	}
	tok := f.st.loadToken()
	if tok == nil || tok.ExpiresAt <= time.Now().Unix()+10 {
		return nil, errors.New("waiting for engine token")
	}
	f.next = time.Now().Add(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, body, err := httpRequestContext(ctx, http.MethodGet, tossAPIBase+"/api/v1/"+path+"?"+params.Encode(), map[string]string{"Authorization": "Bearer " + tok.AccessToken}, nil)
	if err != nil {
		return nil, fmt.Errorf("shadow GET %s: %w", path, err)
	}
	if status != 200 {
		if status == 429 {
			f.next = time.Now().Add(5 * time.Minute)
		}
		if status == 400 || status == 404 || status == 422 {
			return nil, nil
		}
		return nil, fmt.Errorf("shadow GET %s HTTP %d", path, status)
	}
	var data any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	err = dec.Decode(&data)
	return data, err
}

// The optional file replaces the fallback seed. A seed is not evidence of eligibility.
const shadowSeed = "005930 000660 035420 035720 005380 000270 105560 373220 012330 086520 247540 196170 141080 277810 028300 091990 214150 068270 207940 012450 042660 064350 329180 009540 010140 034020 267260 010120 000810 055550 316140 086790 024110 006800 039490 003490 096770 051910 006400 005490 003670 066570 009150 011070 042700 000100 028260 032830 017670 030200 033780 015760 352820 259960 018260 323410 377300 128940 034730 011200 058470 240810 095340 039030 036930 084370 403870 140860 357780 035900 041510 263750 293490 112040 078600 145020 086900 237690 214370 298380 028080 039200 090710 058610 036540 319660 067310 348370 089030 031980 108490 122870 000250 085660 222800 232140 041190 215600 160190 025900 095610 131970 101490 066970 328130 376300 290650 005290 357550 056190 035760 178320 036810 067160 056080 032820 053800 042000 064760 084850"

func (f *universeFeed) pool(day string, base []string) ([]shadowStock, error) {
	origins := f.st.recommendationOrigins(day)
	var extra []struct{ Symbol, Sector, Theme string }
	path := filepath.Join(f.dir, "pool.json")
	if _, err := os.Stat(path); err == nil {
		if !readJSON(path, &extra) || len(extra) == 0 {
			return nil, errors.New("invalid pool.json")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	labels := map[string]shadowStock{}
	for _, x := range extra {
		if !pickCode.MatchString(x.Symbol) {
			return nil, errors.New("invalid pool code")
		}
		labels[x.Symbol] = shadowStock{Sector: x.Sector, Theme: x.Theme}
	}
	var out []shadowStock
	seen := map[string]bool{}
	add := func(k string) {
		if !pickCode.MatchString(k) || seen[k] || len(out) >= 120 {
			return
		}
		seen[k] = true
		s := labels[k]
		s.Symbol = k
		s.Origin = origins[k]
		out = append(out, s)
	}
	for _, k := range base {
		add(k)
	}
	var keys []string
	for k := range origins {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		add(k)
	}
	for _, x := range extra {
		add(x.Symbol)
	}
	if len(extra) == 0 {
		files, _ := filepath.Glob(f.st.candLogFile("????-??-??"))
		for i := len(files) - 1; i >= 0 && len(out) < 60; i-- {
			if files[i] >= f.st.candLogFile(day) {
				continue
			}
			file, err := os.Open(files[i])
			if err != nil {
				continue
			}
			scan := bufio.NewScanner(file)
			for len(out) < 60 && scan.Scan() {
				var row candRow
				if json.Unmarshal(scan.Bytes(), &row) == nil {
					add(row.Symbol)
				}
			}
			file.Close()
		}
		for _, k := range strings.Fields(shadowSeed) {
			add(k)
		}
	}
	return out, nil
}

func (f *universeFeed) metadata(pool []shadowStock) error {
	for from := 0; from < len(pool); from += 20 {
		batch := pool[from:min(from+20, len(pool))]
		var syms []string
		for _, s := range batch {
			syms = append(syms, s.Symbol)
		}
		data, err := f.get("stocks", url.Values{"symbols": {strings.Join(syms, ",")}})
		if err != nil {
			return err
		}
		for i := range batch {
			batch[i].Info.Market = ""
		}
		for _, item := range asList(apiResult(data)) {
			m := asMap(item)
			j := slices.Index(syms, toString(m["symbol"]))
			if j < 0 {
				continue
			}
			detail := asMap(m["koreanMarketDetail"])
			info := &batch[j].Info
			info.Name = toString(m["name"])
			info.Market = toString(m["market"])
			info.Type = toString(m["securityType"])
			info.Common = toString(m["isCommonShare"]) == "true"
			info.Active = toString(m["status"]) == "ACTIVE"
			info.Suspended = toString(detail["krxTradingSuspended"]) == "true"
			info.Liquidation = toString(detail["liquidationTrading"]) == "true"
		}
	}
	return nil
}

func (f *universeFeed) daily(s *shadowStock, day string) error {
	data, err := f.get("candles", url.Values{"symbol": {s.Symbol}, "interval": {"1d"}, "count": {"24"}, "adjusted": {"false"}})
	if err != nil {
		return err
	}
	byDate := map[int64][2]float64{}
	for _, x := range indexItems(data, "candles") {
		m := asMap(x)
		t := indexTime(m)
		c, _ := toFloat(m["closePrice"])
		v, ok := toFloat(m["volume"])
		if t.IsZero() || t.Format(time.DateOnly) >= day || !positive(c) || !ok || v < 0 {
			continue
		}
		byDate[krxDay(t).open.Unix()] = [2]float64{c, c * v}
	}
	var dates []int64
	for t := range byDate {
		dates = append(dates, t)
	}
	slices.Sort(dates)
	slices.Reverse(dates)
	s.Days = dates[:min(5, len(dates))]
	if len(dates) >= 20 {
		s.PrevClose = byDate[dates[0]][0]
		for _, t := range dates[:20] {
			s.Info.Turnover += byDate[t][1] / 20
		}
		s.Info.TurnoverSet = true
	}
	return nil
}

func (f *universeFeed) initial(start time.Time) (*shadowDay, error) {
	day := start.Format(time.DateOnly)
	cfg := f.st.loadConfig()
	if cfg == nil {
		return nil, errors.New("engine config unavailable")
	}
	d := &shadowDay{Date: day, Start: start.Unix(), Rules: cfg.settings()}
	base := f.st.recommendedUniverse(day, d.Rules)
	pool, err := f.pool(day, base)
	if err != nil {
		return nil, err
	}
	if err = f.metadata(pool); err != nil {
		return nil, err
	}
	r := shadowRound{Slot: -10, Baseline: base}
	for i := range pool {
		s := &pool[i]
		if err := f.daily(s, day); err != nil {
			return nil, err
		}
		bonus := 0
		if s.Origin != "" {
			bonus = 3
		}
		if s.Origin == "공동" {
			bonus = 5
		}
		r.Scores = append(r.Scores, shadowScore{Symbol: s.Symbol, Points: bonus, Reason: d.screen(*s, s.PrevClose)})
	}
	d.Pool = pool
	r.Captured = f.now().Unix()
	r.Effective = max(0, d.minute(f.now()))
	d.rotate(&r, true)
	if len(d.Fixed) == 0 {
		return nil, errors.New("no qualified initial candidates")
	}
	d.Rounds = []shadowRound{r}
	return d, nil
}

// One file per symbol/session. Historical requests are shared across trading days.
// Never fill a gap with the last price or replace previously observed bars.
type shadowBars map[int64][4]float64

func (f *universeFeed) tape(sym string, start int64) string {
	// Do not mix previously cached raw timestamps with normalized minute starts.
	return filepath.Join(f.dir, "bars-v2", time.Unix(start, 0).In(kst).Format(time.DateOnly), sym+".json")
}
func (f *universeFeed) readTape(sym string, start int64) (shadowBars, error) {
	path := f.tape(sym, start)
	raw := shadowBars{}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return raw, nil
	}
	if !readJSON(path, &raw) || raw == nil {
		return nil, fmt.Errorf("invalid tape %s", path)
	}
	return raw, nil
}
func (f *universeFeed) collect(sym string, start int64, n int, prior bool) error {
	raw, err := f.readTape(sym, start)
	if err != nil {
		return err
	}
	if prior && len(raw) >= n-10 {
		return nil
	}
	// Each request covers at most 200 closed minutes, inclusive of the last close.
	for last := n - 1; last >= 0; last -= 200 {
		end := start + int64(last)*60
		if raw[end][2] > 0 && (!prior || raw[start+int64(max(0, last-199))*60][2] > 0) {
			continue
		}
		data, err := f.get("candles", url.Values{"symbol": {sym}, "interval": {"1m"}, "count": {"200"}, "before": {time.Unix(end+60, 0).In(kst).Format(time.RFC3339)}, "adjusted": {"false"}})
		if err != nil {
			return err
		}
		b := quantBars{}
		readBars(data, b)
		for t, v := range b {
			if t >= start && t <= end && (t-start)%60 == 0 && raw[t][2] == 0 {
				raw[t] = [4]float64{v.h, v.l, v.c, v.v}
			}
		}
	}
	if len(raw) == 0 {
		return nil
	}
	path := f.tape(sym, start)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return writeJSONAtomic(path, raw)
}
func (f *universeFeed) load(d *shadowDay, s shadowStock) (quantBars, error) {
	b := quantBars{}
	for _, start := range append([]int64{d.Start}, s.Days...) {
		raw, err := f.readTape(s.Symbol, start)
		if err != nil {
			return nil, err
		}
		for t, v := range raw {
			b[t] = quantBar{v[0], v[1], v[2], v[3]}
		}
	}
	return b, nil
}

func (f *universeFeed) refresh(d *shadowDay, n int) error {
	idx := map[string]map[int64]float64{}
	rotate := n <= krxDay(time.Unix(d.Start, 0)).lastRotation()
	if rotate || d.Through == 0 {
		for _, mkt := range []string{"KOSPI", "KOSDAQ"} {
			data, err := f.get("market-indicators/"+mkt+"/candles", url.Values{"interval": {"1m"}, "count": {"20"}, "before": {time.Unix(d.at(n), 0).In(kst).Format(time.RFC3339)}})
			if err != nil {
				return err
			}
			idx[mkt] = map[int64]float64{}
			for _, item := range indexItems(data, "candles") {
				m := asMap(item)
				c, _ := toFloat(m["closePrice"])
				idx[mkt][minuteStart(indexTime(m))] = c
			}
		}
		if idx["KOSPI"][d.at(n-1)] == 0 && idx["KOSDAQ"][d.at(n-1)] == 0 {
			return errors.New("no current index bars (closed or delayed)")
		}
		if err := f.metadata(d.Pool); err != nil {
			return err
		}
	}
	r := shadowRound{Slot: n, Baseline: f.st.effectiveUniverse(d.Date)}
	seen, err := f.observed(d)
	if err != nil {
		return err
	}
	if d.Observed == nil {
		d.Observed = map[int][]string{}
	}
	for m, syms := range seen {
		if m > d.Through && m <= n {
			d.Observed[m] = syms
		}
	}
	for _, s := range d.Pool {
		if err := f.collect(s.Symbol, d.Start, n, false); err != nil {
			return err
		}
		if !rotate {
			continue
		}
		b, err := f.load(d, s)
		if err != nil {
			return err
		}
		x := d.score(s, b, idx[s.Info.Market], n)
		if _, held := d.Seats[s.Symbol]; x.Reason == "" && (held || x.Points >= 60) {
			book, err := f.get("orderbook", url.Values{"symbol": {s.Symbol}})
			if err != nil {
				return err
			}
			q := Indicators{Values: x.Values}
			q.book(book, f.now())
			if ts := indexTime(asMap(apiResult(book))); !ts.IsZero() {
				x.BookAt = ts.Unix()
			}
			if spread, ok := q.Values["spread_pct"]; !ok {
				x.Reason = "missing"
			} else if spread > .5 {
				x.Reason = "spread"
			}
		}
		r.Scores = append(r.Scores, x)
	}
	if rotate {
		r.Captured = f.now().Unix()
		r.Effective = d.minute(f.now())
		if r.Effective >= n+30 {
			r.Skipped = "late"
		}
		d.rotate(&r, false)
		d.Rounds = append(d.Rounds, r)
	}
	d.Through = n
	return nil
}
