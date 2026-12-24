package main

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

type pick struct{ Symbol, Name, Market string }

var pickCode = regexp.MustCompile("^[0-9]{6}$")

// 보고서에서 후보 줄(PICK|코드|종목명|시장)을 읽습니다.
// 모델이 줄 앞뒤에 목록 기호·굵게 표시·인용 표시를 붙이거나 머리말을 먼저 쓰는 일이 잦아,
// 그런 장식은 걷어 내고 읽습니다. 예전에는 한 줄만 형식이 어긋나도 후보 전체를 버렸습니다.
// 처음 나오는 연속된 PICK 묶음만 후보로 봅니다. 본문(검색 문서 인용 포함)에 섞인 PICK 줄은 후보가 아닙니다.
// 형식이 틀린 줄은 그 줄만 건너뜁니다. 종목이 실제로 맞는지는 토스 종목 정보로 따로 확인합니다(stock_info.go).
func parsePicks(raw string) []pick {
	var out []pick
	seen := map[string]bool{}
	started := false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "-*•>`#0123456789. \t")
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "PICK|") {
			if started {
				break
			}
			continue
		}
		started = true
		a := strings.Split(line, "|")
		if len(a) < 4 || len(out) >= morningMaxPicks {
			continue
		}
		code := strings.Trim(strings.TrimSpace(a[1]), "*`")
		name := strings.Trim(strings.TrimSpace(a[2]), "*`")
		market := ""
		if f := strings.Fields(strings.ToUpper(a[3])); len(f) > 0 {
			market = strings.TrimFunc(f[0], func(r rune) bool { return r < 'A' || r > 'Z' })
		}
		if (market != "KOSPI" && market != "KOSDAQ") || !pickCode.MatchString(code) || code == "000000" || name == "" || len(name) > 100 || strings.ContainsAny(name, "<>") || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, pick{code, name, market})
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
	// 토스 종목 정보로 확인된 후보만 편입합니다(stock_info.go).
	for _, p := range s.verifiedPicks(day) {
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

// 매도(또는 보유 판단) 뒤의 가격 추적. Prices는 5·15·30·60분 뒤 가격,
// High/Low는 추적 시간(60분, 당일 장중) 동안 관측한 최고·최저가입니다.
// 손절 뒤 반등했는지(High가 진입가를 넘었는지)를 여기서 봅니다.
type followUp struct {
	At     int64
	Base   float64
	Prices [4]float64
	High   float64 `json:",omitempty"`
	Low    float64 `json:",omitempty"`
}

var horizons = [4]int64{300, 900, 1800, 3600}

const followWindow = 3600 + 120 // 마지막 관측 시점 + 허용 지연(초)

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
	changed := false
	if ts > f.At && ts < f.At+followWindow {
		if price > f.High {
			f.High, changed = price, true
		}
		if f.Low == 0 || price < f.Low {
			f.Low, changed = price, true
		}
	}
	for i, delta := range horizons {
		if ts >= f.At+delta && ts < f.At+delta+120 && f.Prices[i] == 0 {
			f.Prices[i] = price
			return true
		}
	}
	return changed
}
func (s *store) sampleDay(now time.Time, prices map[string]float64, times map[string]string) {
	day := now.Format("2006-01-02")
	hm := now.Format("15:04")
	if hm < basketOpenTime || hm > "15:16" {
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
		if hm < forceCloseTime && t.Format("15:04") >= basketOpenTime && row.Open == 0 {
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
		if f == nil || now.Unix()-f.At >= followWindow || time.Unix(f.At, 0).In(kst).Format("2006-01-02") != day {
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
		if v == nil || v.Status != "CLOSED" {
			continue
		}
		if visit(v.Symbol, v.Follow) {
			changed = true
		}
		// 손절 뒤 가상 시나리오(stop_sim.go)는 매도 사후 추적과 같은 시세·같은 시간 창을 씁니다.
		if add == nil && v.StopSim != nil && v.Follow != nil && now.Unix()-v.Follow.At < followWindow && time.Unix(v.Follow.At, 0).In(kst).Format("2006-01-02") == day && freshRetryQuote(times[v.Symbol], now.Unix()) {
			if v.StopSim.observe(v, indexTime(map[string]any{"timestamp": times[v.Symbol]}).Unix(), prices[v.Symbol]) {
				changed = true
			}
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
