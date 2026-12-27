package main

// Independent observation only. All selection times are KST minutes from the regular session open.
import (
	"slices"
	"sort"
	"time"
)

type shadowStock struct {
	Symbol, Sector, Theme string
	Origin                string
	Info                  stockInfo
	PrevClose             float64
	Days                  []int64 // previous session starts, newest first
}
type shadowScore struct {
	Symbol, Reason string
	Points         int
	Values         map[string]float64
	BookAt         int64
}
type shadowSeat struct {
	Since, Weak int
}
type shadowRound struct {
	Slot, Effective                            int
	Captured                                   int64
	Baseline, Dynamic, Reserve, Added, Removed []string
	Scores                                     []shadowScore
	Skipped                                    string
}
type shadowDay struct {
	Date         string
	Start        int64
	Rules        TradingSettings
	Pool         []shadowStock
	Fixed        []string
	Seats        map[string]shadowSeat
	BlockedUntil map[string]int
	Rounds       []shadowRound
	Through      int
	Warm         bool
	Observed     map[int][]string
}

func (d *shadowDay) minute(t time.Time) int { return int((t.Unix() - d.Start + 59) / 60) }
func (d *shadowDay) at(n int) int64         { return d.Start + int64(n)*60 }

func shadowPoints(x float64, steps ...float64) int {
	n := 0
	for i := 0; i < len(steps); i += 2 {
		if x < steps[i] {
			break
		}
		n = int(steps[i+1])
	}
	return n
}
func shadowRank(v map[string]float64, origin string) int {
	p := shadowPoints(v["atr_pct"], .3, 5, .4, 15, .5, 25, .8, 22, 1.2, 15, 2, 5)
	p += shadowPoints(v["rvol5"], .5, 5, .8, 10, 1, 17, 1.5, 20, 3, 15, 5, 10, 5)
	p += shadowPoints(v["value15"], 3e8, 4, 1e9, 8, 3e9, 12, 1e10, 15)
	p += shadowPoints(v["rs15_pp"], 0, 4, .3, 8, .6, 12, 1, 15)
	p += shadowPoints(v["roc15_pct"], 0, 2, .3, 6, .7, 10, 2, 7)
	if v["roc15_pct"] > 3 {
		p -= 5
	}
	if v["close"] >= v["vwap"] {
		p += 4
	}
	if v["close"] >= v["ema5"] {
		p += 3
	}
	if v["ema5"] >= v["ema20"] {
		p += 3
	}
	if origin == "공동" {
		p += 5
	} else if origin == "Muse" || origin == "GPT" {
		p += 3
	}
	return p
}
func (d *shadowDay) screen(s shadowStock, price float64) string {
	i := s.Info
	switch {
	case i.Market == "" || !i.TurnoverSet || !positive(price):
		return "missing"
	case (i.Market != "KOSPI" && i.Market != "KOSDAQ") || !i.Active || !i.Common || i.Type != "STOCK" || i.Liquidation || i.Suspended:
		return "status"
	case price < 1000 || price > positionLimit(d.Rules)/1.03:
		return "price"
	case i.Turnover < morningMinTurnover:
		return "liquidity"
	}
	return ""
}

func (d *shadowDay) indicators(s shadowStock, b quantBars, n int) *Indicators {
	var history []float64
	for _, start := range s.Days {
		if v, ok := b.volume5(start + int64(n-1)*60); ok {
			history = append(history, v)
		}
	}
	q := &Indicators{At: d.at(n), Market: s.Info.Market, Values: map[string]float64{}}
	q.calculate(b, d.Start, d.at(n-1), history, nil)
	return q
}

func (d *shadowDay) score(s shadowStock, b quantBars, idx map[int64]float64, n int) shadowScore {
	v := d.indicators(s, b, n).Values
	r := shadowScore{Symbol: s.Symbol, Values: v, Reason: d.screen(s, v["close"])}
	if r.Reason != "" {
		return r
	}
	t := d.at(n - 1)
	if idx[t] > 0 && idx[t-900] > 0 {
		v["rs15_pp"] = v["roc15_pct"] - (idx[t]/idx[t-900]-1)*100
	}
	for _, k := range []string{"atr_pct", "rvol5", "roc15_pct", "rs15_pp", "ema5", "ema20", "vwap"} {
		if _, ok := v[k]; !ok {
			r.Reason = "missing"
			return r
		}
	}
	for j := t - 840; j <= t; j += 60 {
		v["value15"] += b[j].c * b[j].v
	}
	r.Points = shadowRank(v, s.Origin)
	return r
}

const universeTarget = 40

func universeFits(stocks map[string]shadowStock, seats map[string]shadowSeat, sym, except string) bool {
	s := stocks[sym]
	var market, sector, theme int
	for k := range seats {
		if k == except {
			continue
		}
		cur := stocks[k]
		if cur.Info.Market == s.Info.Market {
			market++
		}
		if s.Sector != "" && cur.Sector == s.Sector {
			sector++
		}
		if s.Theme != "" && cur.Theme == s.Theme {
			theme++
		}
	}
	return market < 30 && sector < 8 && theme < 6
}

func (d *shadowDay) rotate(r *shadowRound, initial bool) {
	stocks := map[string]shadowStock{}
	for _, s := range d.Pool {
		stocks[s.Symbol] = s
	}
	scores := map[string]shadowScore{}
	missing := 0
	for _, x := range r.Scores {
		scores[x.Symbol] = x
		if x.Reason == "missing" {
			missing++
		}
	}
	sort.Slice(r.Scores, func(i, j int) bool {
		a, b := r.Scores[i], r.Scores[j]
		if a.Points != b.Points {
			return a.Points > b.Points
		}
		if x, y := stocks[a.Symbol].Info.Turnover, stocks[b.Symbol].Info.Turnover; x != y {
			return x > y
		}
		return a.Symbol < b.Symbol
	})
	if initial {
		d.Seats = map[string]shadowSeat{}
		d.BlockedUntil = map[string]int{}
	} else if len(scores) != len(stocks) || missing*4 > len(stocks) {
		r.Skipped = "incomplete"
	}
	if r.Skipped != "" {
		for sym, seat := range d.Seats {
			seat.Weak = 0
			d.Seats[sym] = seat
			r.Dynamic = append(r.Dynamic, sym)
		}
		slices.Sort(r.Dynamic)
		return
	}
	fits := func(sym, except string) bool {
		return universeFits(stocks, d.Seats, sym, except)
	}
	var weak []string
	for k, seat := range d.Seats {
		x := scores[k]
		if x.Reason == "missing" {
			seat.Weak = 0
			d.Seats[k] = seat
			continue
		}
		if x.Reason == "" && x.Points < 50 {
			seat.Weak++
		} else {
			seat.Weak = 0
		}
		d.Seats[k] = seat
		if r.Effective-seat.Since >= 30 {
			weak = append(weak, k)
		}
	}
	mandatory := func(k string) bool { return scores[k].Reason != "" || d.Seats[k].Weak >= 2 }
	sort.Slice(weak, func(i, j int) bool {
		a, b := weak[i], weak[j]
		if mandatory(a) != mandatory(b) {
			return mandatory(a)
		}
		if scores[a].Points != scores[b].Points {
			return scores[a].Points < scores[b].Points
		}
		return a < b
	})
	remove := func(k string) {
		delete(d.Seats, k)
		d.BlockedUntil[k] = r.Effective + 60
		r.Removed = append(r.Removed, k)
	}
	for _, k := range weak {
		if len(r.Removed) < 10 && mandatory(k) {
			remove(k)
		}
	}
	for _, x := range r.Scores {
		k := x.Symbol
		if _, ok := d.Seats[k]; ok || x.Reason != "" || (!initial && (x.Points < 60 || r.Effective < d.BlockedUntil[k])) {
			continue
		}
		if !initial && len(r.Added) >= 10 {
			break
		}
		if len(d.Seats) >= universeTarget {
			if initial || len(r.Removed) >= 10 {
				break
			}
			for _, old := range weak {
				if _, ok := d.Seats[old]; ok && x.Points >= scores[old].Points+10 && fits(k, old) {
					remove(old)
					break
				}
			}
		}
		if len(d.Seats) < universeTarget && fits(k, "") {
			d.Seats[k] = shadowSeat{Since: r.Effective}
			r.Added = append(r.Added, k)
		}
	}
	for _, x := range r.Scores {
		if _, ok := d.Seats[x.Symbol]; ok {
			r.Dynamic = append(r.Dynamic, x.Symbol)
		} else if len(r.Reserve) < 20 && x.Reason == "" && (initial || x.Points >= 60 && r.Effective >= d.BlockedUntil[x.Symbol]) {
			r.Reserve = append(r.Reserve, x.Symbol)
		}
	}
	if initial {
		d.Fixed = slices.Clone(r.Dynamic)
	}
}
