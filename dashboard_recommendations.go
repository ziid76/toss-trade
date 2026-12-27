package main

import "sort"

// 화면용 통합 목록. 주문 후보(effectiveUniverse)와 분리해 미편입 사유도 표시한다.
func (s *store) dashboardRecommendations(day string, current bool, cand *CandidatesData, active bool, report morningReport, names map[string]string) []todayCandidateView {
	out := []todayCandidateView{}
	index := map[string]int{}
	add := func(sym, name, source string) *todayCandidateView {
		if i, ok := index[sym]; ok {
			row := &out[i]
			if row.Source != source {
				row.Source = "공동"
			}
			if row.Name == "" {
				row.Name = name
			}
			return row
		}
		index[sym] = len(out)
		out = append(out, todayCandidateView{Symbol: sym, Name: name, Source: source})
		return &out[len(out)-1]
	}
	// Muse 원본은 최신 한 건만 저장한다. 지난 날짜는 당시 저장한 선정 성과 자료로 보완한다.
	if !current {
		var days []basket
		readJSON(s.path("baskets.json"), &days)
		for _, b := range days {
			if b.Day != day {
				continue
			}
			var codes []string
			for sym, row := range b.Rows {
				if row != nil {
					codes = append(codes, sym)
				}
			}
			sort.Strings(codes)
			for _, sym := range codes {
				add(sym, names[sym], b.Rows[sym].Source)
			}
			break
		}
	}
	if cand != nil && (cand.Date == day || current && active) {
		for _, c := range cand.Candidates {
			row := add(c.Symbol, c.Name, "Muse")
			if row.Name == "" {
				row.Name = names[c.Symbol]
			}
			if row.Reason == "" {
				row.Reason = c.Reason
			}
		}
	}
	if report.Date != day || report.Status != morningDone {
		report.Picks = nil
	}
	var info stockInfoFile
	var extra []pick
	watched := map[string]bool{}
	if current {
		info = s.loadStockInfo(day)
		var base []string
		base, extra = s.candidateGroups(day)
		for _, sym := range base {
			watched[sym] = true
		}
	}
	for _, p := range report.Picks {
		row := add(p.Symbol, p.Name, "GPT")
		if !current {
			continue
		}
		stock, known := info.Rows[p.Symbol]
		why := pickProblem(p, stock, known)
		switch {
		case !known || why == "거래대금 미확인":
			row.Verification = "검증 대기 · " + why
		case why != "":
			row.Verification = "GPT 제외 · " + why
		case !watched[p.Symbol]:
			row.Verification = "GPT 미편입"
		}
	}
	if current {
		for _, p := range extra {
			watched[p.Symbol] = true
			row := add(p.Symbol, p.Name, supplementOrigin)
			row.Source = supplementOrigin
			row.Reason = "장전 선별 · 20거래일 평균 거래대금 순"
		}
		for i := range out {
			out[i].Active = watched[out[i].Symbol]
			if !out[i].Active {
				out[i].SignalLabel = "미편입"
			}
		}
	}
	return out
}
