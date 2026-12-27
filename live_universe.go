package main

import (
	"fmt"
	"slices"
	"time"
)

const supplementOrigin = "장전 보충"

// 원본 추천과 별도로 저장한다. 장중 모의 교체나 수집기 재시작은 이 파일을 바꾸지 않는다.
type liveUniverse struct {
	Day   string
	Start int64
	Base  []string
	Extra []pick
}

func (s *store) liveList(day string) liveUniverse {
	var list liveUniverse
	if !readJSON(s.path("live-universe.json"), &list) || list.Day != day || len(list.Base) == 0 || len(list.Base)+len(list.Extra) > universeTarget {
		return liveUniverse{}
	}
	t, err := time.ParseInLocation(time.DateOnly, day, kst)
	session := krxDay(t)
	if err != nil || session.reason() != "" || list.Start != session.open.Unix() {
		return liveUniverse{}
	}
	seen := map[string]bool{}
	for _, sym := range list.Base {
		if seen[sym] || !symbolRe.MatchString(sym) {
			return liveUniverse{}
		}
		seen[sym] = true
	}
	for _, p := range list.Extra {
		if seen[p.Symbol] || !pickCode.MatchString(p.Symbol) || p.Symbol == "000000" || p.Name == "" || (p.Market != "KOSPI" && p.Market != "KOSDAQ") {
			return liveUniverse{}
		}
		seen[p.Symbol] = true
	}
	return list
}

// 첫 회차는 추천 우선, 20일 평균 거래대금 내림차순으로 정렬돼 있다.
// 이미 편입된 추천도 분산 한도에 포함한다. 미검증·미동의 추천은 보충으로 우회하지 않는다.
func initialSupplements(d *shadowDay, base []string, origins map[string]string, set TradingSettings) []pick {
	stocks := map[string]shadowStock{}
	for _, stock := range d.Pool {
		stocks[stock.Symbol] = stock
	}
	seats := map[string]shadowSeat{}
	for _, sym := range base {
		seats[sym] = shadowSeat{}
	}
	var extra []pick
	screen := shadowDay{Rules: set}
	for _, score := range d.Rounds[0].Scores {
		if len(seats) >= universeTarget {
			break
		}
		k := score.Symbol
		stock := stocks[k]
		if _, used := seats[k]; used || score.Reason != "" || stock.Origin != "" || origins[k] != "" || stock.Info.Name == "" || k == "000000" ||
			screen.screen(stock, stock.PrevClose) != "" || !universeFits(stocks, seats, k, "") {
			continue
		}
		seats[k] = shadowSeat{}
		extra = append(extra, pick{k, stock.Info.Name, stock.Info.Market})
	}
	return extra
}

// 엔진 틱에서만 실행한다. 개장 전 추천이 갱신되면 반영하고 신규 진입 시작 후에는 재선정하지 않는다.
func (e *engine) prepareLiveUniverse(now time.Time, session krxSession, set TradingSettings) {
	if set.Mode != "live" || session.reason() != "" || now.Before(session.open.Add(-10*time.Minute)) ||
		!now.Before(session.open) && now.Format("15:04") > session.entryStart(set) {
		return
	}
	s := e.store
	day := now.Format(time.DateOnly)
	existing := s.liveList(day)
	if existing.Day == day && !now.Before(session.open) {
		return
	}
	base := s.recommendedUniverse(day, set)
	if len(base) == 0 || len(base) > universeTarget || slices.Equal(base, existing.Base) {
		return
	}
	var extra []pick
	if len(base) < universeTarget {
		f := universeFeed{dir: s.path("universe-shadow")}
		d, err := f.state(day)
		if err != nil || d == nil || d.Start != session.open.Unix() || len(d.Fixed) == 0 || d.Rounds[0].Slot != -10 ||
			d.Rounds[0].Captured < d.Start-600 || d.Rounds[0].Captured > now.Unix() || d.Rounds[0].Skipped != "" {
			if !now.Before(session.open) {
				e.noteOnce("universe-wait-"+day, fmt.Sprintf("실거래 후보 보충 대기 · 당일 초기 선별 자료 미확인 · 추천 %d종목 유지", len(base)))
			}
			return
		}
		extra = initialSupplements(d, base, s.recommendationOrigins(day), set)
	}
	list := liveUniverse{Day: day, Start: session.open.Unix(), Base: base, Extra: extra}
	if err := writeJSONAtomic(s.path("live-universe.json"), list); err != nil {
		e.noteOnce("universe-write-"+day, "실거래 후보 저장 실패: "+err.Error())
		return
	}
	e.log(fmt.Sprintf("실거래 후보 %d/%d종목 · 추천 %d · 장전 보충 %d · 장중 교체 없음", len(base)+len(extra), universeTarget, len(base), len(extra)))
}

// 편입 동의 철회·추천 만료는 즉시 반영하되 빈자리를 장중에 교체하지 않는다.
func (s *store) candidateGroups(day string) ([]string, []pick) {
	set := s.tradingSettings()
	base := s.recommendedUniverse(day, set)
	if set.Mode != "live" || len(base) == 0 {
		return base, nil
	}
	list := s.liveList(day)
	if list.Day == "" {
		return base, nil
	}
	active := slices.DeleteFunc(list.Base, func(sym string) bool { return !slices.Contains(base, sym) })
	if len(active) == 0 {
		return active, nil
	}
	return active, list.Extra
}

func (s *store) effectiveUniverse(day string) []string {
	base, extra := s.candidateGroups(day)
	for _, p := range extra {
		base = append(base, p.Symbol)
	}
	return base
}

func (s *store) origins(day string) map[string]string {
	m := s.recommendationOrigins(day)
	_, extra := s.candidateGroups(day)
	for _, p := range extra {
		m[p.Symbol] = supplementOrigin
	}
	return m
}
