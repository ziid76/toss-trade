package main

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

type pick struct{ Symbol, Name, Market string }

var pickCode = regexp.MustCompile("^[0-9]{6}$")

func parsePicks(raw string) []pick {
	var out []pick
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "PICK|") {
			continue
		}
		a := strings.Split(line, "|")
		if len(a) != 4 || (a[3] != "KOSPI" && a[3] != "KOSDAQ") || !pickCode.MatchString(a[1]) || a[1] == "000000" || strings.TrimSpace(a[2]) == "" || len(a[2]) > 100 || strings.ContainsAny(a[2], "<>") || len(out) >= 5 {
			return nil
		}
		if seen[a[1]] {
			continue
		}
		seen[a[1]] = true
		out = append(out, pick{a[1], strings.TrimSpace(a[2]), a[3]})
	}
	return out
}
func (s *store) dailyPicks(day string) []pick {
	var r morningReport
	if !readJSON(s.path("morning.json"), &r) || r.Date != day || r.Status != "검토 완료" || len(r.Links) == 0 || !sourceURL(r.Links[0]) || len(r.Picks) == 0 || !slices.Equal(r.Picks, parsePicks(r.Text)) {
		return nil
	}
	return r.Picks
}
func (s *store) origins(day string) map[string]string {
	m := map[string]string{}
	for _, sym := range s.museUniverse(day) {
		m[sym] = "Muse"
	}
	for _, p := range s.dailyPicks(day) {
		if m[p.Symbol] == "Muse" {
			m[p.Symbol] = "공동"
		} else {
			m[p.Symbol] = "GPT"
		}
	}
	return m
}
func (s *store) effectiveUniverse(day string) []string {
	list := s.museUniverse(day)
	c := s.gptSettings()
	if !c.MorningInclude || c.Key == "" || c.MorningModel == "" {
		return list
	}
	cfg := s.loadConfig()
	if cfg == nil {
		return list
	}
	t := cfg.settings()
	if t.Mode != "paper" && !(t.Mode == "live" && c.MorningLive) {
		return list
	}
	for _, p := range s.dailyPicks(day) {
		if !slices.Contains(list, p.Symbol) {
			list = append(list, p.Symbol)
		}
	}
	return list
}
func (s *store) entryOrigin(id string) string {
	if id != "" {
		for _, v := range s.loadSignals() {
			if v != nil && v.ID == id {
				return v.Origin
			}
		}
	}
	return ""
}

type sample struct {
	Source      string
	Open, Close float64
}
type basket struct {
	Day  string
	Rows map[string]*sample
}
type followUp struct {
	At     int64
	Base   float64
	Prices [3]float64
}

var horizons = [3]int64{300, 900, 1800}

func (f *followUp) observe(ts int64, price float64) bool {
	if f == nil || !positive(price) {
		return false
	}
	if f.Base == 0 && ts >= f.At && ts < f.At+120 {
		f.At = ts
		f.Base = price
		return true
	}
	if !positive(f.Base) {
		return false
	}
	for i, delta := range horizons {
		if ts >= f.At+delta && ts < f.At+delta+120 && f.Prices[i] == 0 {
			f.Prices[i] = price
			return true
		}
	}
	return false
}
func (s *store) sampleDay(now time.Time, prices map[string]float64, times map[string]string) {
	day := now.Format("2006-01-02")
	hm := now.Format("15:04")
	if hm < entryStart || hm > "15:16" {
		return
	}
	path := s.path("baskets.json")
	var days []basket
	readJSON(path, &days)
	if len(days) == 0 || days[len(days)-1].Day != day {
		if hm > "09:11" {
			return
		}
		b := basket{day, map[string]*sample{}}
		for sym, src := range s.origins(day) {
			b.Rows[sym] = &sample{Source: src}
		}
		days = append(days, b)
		if len(days) > 60 {
			days = days[len(days)-60:]
		}
	} else if hm > "09:11" && hm < forceCloseTime {
		return
	}
	for sym, row := range days[len(days)-1].Rows {
		t := indexTime(map[string]any{"timestamp": times[sym]})
		if !positive(prices[sym]) || !freshRetryQuote(times[sym], now.Unix()) || t.Format("2006-01-02") != day {
			continue
		}
		if hm < forceCloseTime && t.Format("15:04") >= entryStart && row.Open == 0 {
			row.Open = prices[sym]
		}
		if hm >= forceCloseTime && t.Format("15:04") >= forceCloseTime && row.Close == 0 {
			row.Close = prices[sym]
		}
	}
	if writeJSONAtomic(path, days) != nil {
		s.engineLog("선정 성과 저장 실패")
	}
}
func (s *store) trackAfter(now time.Time, add func(string), prices map[string]float64, times map[string]string) {
	day := now.Format("2006-01-02")
	visit := func(sym string, f *followUp) bool {
		if f == nil || now.Unix()-f.At >= 1920 || time.Unix(f.At, 0).In(kst).Format("2006-01-02") != day {
			return false
		}
		if add != nil {
			add(sym)
			return false
		}
		if !freshRetryQuote(times[sym], now.Unix()) {
			return false
		}
		return f.observe(indexTime(map[string]any{"timestamp": times[sym]}).Unix(), prices[sym])
	}
	trades := s.loadTrades()
	changed := false
	for _, v := range trades {
		if v != nil && v.Status == "CLOSED" && visit(v.Symbol, v.Follow) {
			changed = true
		}
	}
	if changed && s.saveTrades(trades) != nil {
		s.engineLog("매도 사후 평가 저장 실패")
	}
	signals := s.loadSignals()
	changed = false
	for _, v := range signals {
		if v != nil && v.Side == "SELL" && v.FinalDecision == "hold" && visit(v.Symbol, v.Follow) {
			changed = true
		}
	}
	if changed && s.saveSignals(signals) != nil {
		s.engineLog("보유 사후 평가 저장 실패")
	}
}
