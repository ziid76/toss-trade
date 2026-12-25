package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

// Returns measure a signal's subsequent price path. No simulated account,
// order routing or fill. Net subtracts the existing round-trip cost once.
type universePath struct{ GrossPct, NetPct, MFEPct, MAEPct float64 }
type universeEvent struct {
	Arm, Kind, Symbol string
	Minute            int
	Price             float64
	Values            map[string]float64
	Paths             map[int]universePath
}
type universeMetric struct {
	N, Wins                            int
	MeanNetPct, MeanMFEPct, MeanMAEPct float64
}
type universeResult struct {
	Counts  map[string]int
	Returns map[int]universeMetric
}
type universeReport struct {
	Date, Note                  string
	Through, Pool, Fixed        int
	ATRMinPct, RVOLMin, CostPct float64
	Schedule                    []map[string]any
	Groups                      map[string]*universeResult
}

func (report *universeReport) group(name string) *universeResult {
	if report.Groups[name] == nil {
		report.Groups[name] = &universeResult{map[string]int{}, map[int]universeMetric{}}
	}
	return report.Groups[name]
}
func (d *shadowDay) event(b quantBars, arm, kind, sym string, n int, v map[string]float64) universeEvent {
	e := universeEvent{arm, kind, sym, n, b[d.at(n-1)].c, v, map[int]universePath{}}
	if e.Price <= 0 {
		return e
	}
	hi, lo := e.Price, e.Price
	for m := 1; m <= 60 && n+m <= d.Through; m++ {
		bar, ok := b[d.at(n+m-1)]
		if !ok {
			break
		}
		hi = math.Max(hi, bar.h)
		lo = math.Min(lo, bar.l)
		if m == 15 || m == 30 || m == 60 {
			gross := bar.c/e.Price - 1
			e.Paths[m] = universePath{gross * 100, netOfCosts(gross) * 100, (hi/e.Price - 1) * 100, (lo/e.Price - 1) * 100}
		}
	}
	return e
}
func (u *universeResult) record(e universeEvent) {
	u.Counts[e.Kind]++
	for h, p := range e.Paths {
		m := u.Returns[h]
		m.N++
		if p.NetPct > 0 {
			m.Wins++
		}
		m.MeanNetPct += (p.NetPct - m.MeanNetPct) / float64(m.N)
		m.MeanMFEPct += (p.MFEPct - m.MeanMFEPct) / float64(m.N)
		m.MeanMAEPct += (p.MAEPct - m.MeanMAEPct) / float64(m.N)
		u.Returns[h] = m
	}
}

// A uses the actual minute's candidate log when available; a slot snapshot
// is retained separately, so absence of engine observations is measurable.
func (f *universeFeed) observed(d *shadowDay) (map[int][]string, error) {
	out := map[int][]string{}
	file, err := os.Open(f.st.candLogFile(d.Date))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		var row candRow
		if json.Unmarshal(scan.Bytes(), &row) != nil || row.T < d.Start || !pickCode.MatchString(row.Symbol) {
			continue
		}
		n := int((row.T-d.Start)/60) + 1
		if !slices.Contains(out[n], row.Symbol) {
			out[n] = append(out[n], row.Symbol)
		}
	}
	return out, scan.Err()
}
func (f *universeFeed) report(d *shadowDay) error {
	tapes := map[string]quantBars{}
	stocks := map[string]shadowStock{}
	for _, s := range d.Pool {
		b, err := f.load(d, s)
		if err != nil {
			return err
		}
		tapes[s.Symbol] = b
		stocks[s.Symbol] = s
	}
	observed := d.Observed
	set := d.Rules
	report := universeReport{
		Date: d.Date, Through: d.Through, Pool: len(d.Pool), Fixed: len(d.Fixed),
		ATRMinPct: set.minAtrPct(), RVOLMin: set.minRelVolume(), CostPct: roundTripCostRate * 100, Groups: map[string]*universeResult{},
		Note: "KST " + time.Unix(d.Start, 0).In(kst).Format("15:04") + " 개장부터 경과 분. A 기존, B 고정40, C 재선정40. 신호 후 비용 차감 가격 변화율(%), 계좌 수익률 아님. 중복 신호는 종목별 30분 간격으로 집계. 누락 구간은 수익률에서 제외."}
	if d.Through == 0 {
		report.Note = "초기 후보만 선정됨. 당일 분봉 수집 전 또는 휴장."
	}
	var events []universeEvent
	for i, r := range d.Rounds {
		report.Schedule = append(report.Schedule, map[string]any{"slot": r.Slot, "effective": r.Effective, "A": len(r.Baseline), "C": len(r.Dynamic), "in": len(r.Added), "out": len(r.Removed), "skip": r.Skipped})
		if i == 0 || r.Effective > d.Through {
			continue
		}
		for _, kind := range []string{"add", "drop"} {
			list := r.Added
			if kind == "drop" {
				list = r.Removed
			}
			for _, k := range list {
				e := d.event(tapes[k], "C", kind, k, r.Effective, nil)
				events = append(events, e)
				report.group(kind).record(e)
			}
		}
	}
	for _, arm := range []string{"A", "B", "C"} {
		g := report.group(arm)
		until := map[string]int{}
		nextSample := map[string]int{}
		idx := 0
		for n := max(1, d.Rounds[0].Effective); n <= min(d.Through, 330); n++ {
			at := d.at(n)
			if !set.entryWindow(time.Unix(at, 0), 0) {
				continue
			}
			for idx+1 < len(d.Rounds) && d.Rounds[idx+1].Effective <= n {
				idx++
			}
			r := d.Rounds[idx]
			list := r.Dynamic
			if arm == "B" {
				list = d.Fixed
			}
			if arm == "A" {
				list = observed[n]
				if len(list) == 0 {
					list = r.Baseline
					g.Counts["fallback_minutes"]++
				}
			}
			if len(list) == 0 {
				g.Counts["no_candidates"]++
				continue
			}
			g.Counts["minutes"]++
			var probes []entrySignal
			for _, k := range list {
				g.Counts["candidate_minutes"]++
				b := tapes[k]
				price := b[at-60].c
				if price <= 0 {
					g.Counts["missing_price"]++
					continue
				}
				if price > positionLimit(set)*.995 {
					g.Counts["unaffordable"]++
					continue
				}
				if until[k] > n {
					g.Counts["cooldown"]++
					continue
				}
				pts := make([][2]float64, 0, 36)
				for j := max(1, n-35); j <= n; j++ {
					if c := b[d.at(j-1)].c; c > 0 {
						pts = append(pts, [2]float64{float64(d.at(j)), c})
					}
				}
				m, avg, ok := entryMetrics(pts, price, at, set)
				if !ok || (price-avg)/avg > set.avg30DeviationCap() {
					g.Counts["momentum_or_avg"]++
					continue
				}
				if tr, known := trendChange(pts, price, at); !set.AllowReversalSignal && known && tr < 0 {
					g.Counts["downtrend"]++
					continue
				}
				probes = append(probes, entrySignal{symbol: k, momentum: m})
			}
			sort.Slice(probes, func(i, j int) bool {
				if probes[i].momentum == probes[j].momentum {
					return probes[i].symbol < probes[j].symbol
				}
				return probes[i].momentum > probes[j].momentum
			})
			for _, p := range probes[:min(entryFilterProbes, len(probes))] {
				k := p.symbol
				q := d.indicators(stocks[k], tapes[k], n)
				g.Counts["probes"]++
				_, lowATR := lowVolatility(set, q)
				_, lowVol := lowRelVolume(set, q)
				_, down := reversing(set, q)
				if _, ok := q.Values["rvol5"]; !ok {
					g.Counts["missing_rvol"]++
				}
				kind := "signal"
				switch {
				case set.minAtrPct() > 0 && !positive(q.Values["atr_pct"]):
					kind = "missing_atr"
				case lowATR:
					kind = "atr"
				case lowVol:
					kind = "volume"
				case down:
					kind = "reversal"
				}
				if kind != "signal" {
					g.Counts[kind]++
					if kind != "missing_atr" {
						until[k] = n + 10
					}
					events = append(events, d.event(tapes[k], arm, kind, k, n, q.Values))
					continue
				}
				g.Counts["pass_minutes"]++
				if nextSample[k] <= n {
					nextSample[k] = n + 30
					e := d.event(tapes[k], arm, kind, k, n, q.Values)
					events = append(events, e)
					g.record(e)
				}
				break
			}
		}
	}
	prefix := filepath.Join(f.dir, d.Date)
	if err := writeJSONAtomic(prefix+"-events.json", events); err != nil {
		return err
	}
	return writeJSONAtomic(prefix+"-report.json", report)
}

func (s *store) universeSummary(day string) (any, error) {
	var report universeReport
	if !readJSON(s.path("universe-shadow/"+day+"-report.json"), &report) {
		return nil, fmt.Errorf("%s 후보 교체 모의 관측 보고서 없음", day)
	}
	return report, nil
}
