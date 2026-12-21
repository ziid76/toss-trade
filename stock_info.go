package main

// 토스 종목 정보(GET /api/v1/stocks)로 후보 종목을 확인합니다.
//   - 시장(KOSPI/KOSDAQ)을 추정하지 않고 실제 값으로 지수 필터를 적용합니다.
//   - 오전 GPT 후보는 실재·종목명 일치·보통주·거래 가능·최소 거래대금을 확인한 뒤에만 편입합니다.
// 하루 한 번 조회해 stock-info.json에 보관합니다. 확인되지 않은 GPT 후보는 편입하지 않습니다.

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// 오전 GPT 후보의 직전 거래일 최소 거래대금(원). 시장가 주문이 호가를 크게 밀지 않을 만큼의 하한입니다.
const morningMinTurnover = 3_000_000_000

type stockInfo struct {
	Name        string  `json:"name"`
	Market      string  `json:"market"`
	Type        string  `json:"type"`
	Common      bool    `json:"common"`
	Active      bool    `json:"active"`
	Suspended   bool    `json:"suspended"`
	Liquidation bool    `json:"liquidation"`
	Turnover    float64 `json:"turnover,omitempty"` // 직전 거래일 거래대금(종가×거래량)
	TurnoverSet bool    `json:"turnover_set,omitempty"`
}

type stockInfoFile struct {
	Day    string               `json:"day"`
	Rows   map[string]stockInfo `json:"rows"`
	Tried  map[string]int       `json:"tried,omitempty"`  // 조회 시도 횟수(실패 반복 방지)
	Logged map[string]string    `json:"logged,omitempty"` // 종목별로 마지막에 남긴 제외 사유
}

func (s *store) loadStockInfo(day string) stockInfoFile {
	var f stockInfoFile
	if !readJSON(s.path("stock-info.json"), &f) || f.Day != day {
		f = stockInfoFile{Day: day}
	}
	if f.Rows == nil {
		f.Rows = map[string]stockInfo{}
	}
	if f.Tried == nil {
		f.Tried = map[string]int{}
	}
	if f.Logged == nil {
		f.Logged = map[string]string{}
	}
	return f
}

// 종목명 비교용 정규화: 공백과 대소문자 차이는 무시합니다.
func normalizeStockName(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), ""))
}

// 오전 GPT 후보를 편입해도 되는지 판정합니다. 문제가 없으면 "".
func pickProblem(p pick, info stockInfo, known bool) string {
	switch {
	case !known:
		return "종목 정보 미확인"
	case !info.Active:
		return "상장 상태 아님"
	case info.Type != "STOCK" || !info.Common:
		return "보통주가 아님(" + info.Type + ")"
	case info.Suspended:
		return "거래정지"
	case info.Liquidation:
		return "정리매매"
	case info.Market != "KOSPI" && info.Market != "KOSDAQ":
		return "코스피·코스닥 종목이 아님(" + info.Market + ")"
	case info.Market != p.Market:
		return "시장 불일치(보고서 " + p.Market + ", 실제 " + info.Market + ")"
	case normalizeStockName(info.Name) != normalizeStockName(p.Name):
		return "종목명 불일치(보고서 " + p.Name + ", 실제 " + info.Name + ")"
	case !info.TurnoverSet:
		return "거래대금 미확인"
	case info.Turnover < morningMinTurnover:
		return fmt.Sprintf("직전 거래일 거래대금 부족(%s원)", fmtNum(info.Turnover))
	}
	return ""
}

// 확인을 통과한 오전 GPT 후보만 돌려줍니다.
func (s *store) verifiedPicks(day string) []pick {
	picks := s.dailyPicks(day)
	if len(picks) == 0 {
		return nil
	}
	f := s.loadStockInfo(day)
	var out []pick
	for _, p := range picks {
		info, known := f.Rows[p.Symbol]
		if pickProblem(p, info, known) == "" {
			out = append(out, p)
		}
	}
	return out
}

// 후보 종목의 정보를 하루 한 번 조회합니다. 호출자는 store.mu를 보유합니다.
func (e *engine) refreshStockInfo(cfg *Config, day string, symbols []string) {
	s := e.store
	f := s.loadStockInfo(day)
	picks := s.dailyPicks(day)
	want := map[string]bool{}
	for _, sym := range symbols {
		want[sym] = true
	}
	for _, p := range picks {
		want[p.Symbol] = true
	}
	var missing []string
	for sym := range want {
		if _, ok := f.Rows[sym]; !ok && f.Tried[sym] < 3 && symbolRe.MatchString(sym) {
			missing = append(missing, sym)
		}
	}
	sort.Strings(missing)
	changed := false
	if len(missing) > 0 {
		changed = true
		for _, sym := range missing {
			f.Tried[sym]++
		}
		status, data, _, err := e.toss.apiCall(cfg, "GET", "/api/v1/stocks", url.Values{"symbols": {strings.Join(missing, ",")}}, nil, "")
		if status != 200 {
			e.log(fmt.Sprintf("종목 정보 조회 실패 HTTP %d %v", status, err))
		}
		for _, item := range asList(apiResult(data)) {
			m := asMap(item)
			sym := toString(m["symbol"])
			if m == nil || !want[sym] {
				continue
			}
			detail := asMap(m["koreanMarketDetail"])
			f.Rows[sym] = stockInfo{
				Name:        toString(m["name"]),
				Market:      toString(m["market"]),
				Type:        toString(m["securityType"]),
				Common:      toString(m["isCommonShare"]) == "true",
				Active:      toString(m["status"]) == "ACTIVE",
				Suspended:   toString(detail["krxTradingSuspended"]) == "true",
				Liquidation: toString(detail["liquidationTrading"]) == "true",
			}
		}
	}
	// 오전 GPT 후보는 직전 거래일 거래대금도 확인합니다.
	for _, p := range picks {
		info, ok := f.Rows[p.Symbol]
		if !ok || info.TurnoverSet || f.Tried["turnover:"+p.Symbol] >= 3 {
			continue
		}
		changed = true
		f.Tried["turnover:"+p.Symbol]++
		status, data, _, _ := e.toss.apiCall(cfg, "GET", "/api/v1/candles", url.Values{"symbol": {p.Symbol}, "interval": {"1d"}, "count": {"5"}, "adjusted": {"false"}}, nil, "")
		if status != 200 {
			continue
		}
		latest := ""
		for _, x := range indexItems(data, "candles") {
			m := asMap(x)
			d := indexTime(m)
			c, _ := toFloat(m["closePrice"])
			v, okV := toFloat(m["volume"])
			if d.IsZero() || !okV || !positive(c) || v < 0 {
				continue
			}
			if date := d.Format("2006-01-02"); date < day && date > latest {
				latest = date
				info.Turnover, info.TurnoverSet = c*v, true
			}
		}
		f.Rows[p.Symbol] = info
	}
	// 제외된 오전 후보는 사유가 바뀔 때만 로그에 남깁니다.
	for _, p := range picks {
		info, known := f.Rows[p.Symbol]
		problem := pickProblem(p, info, known)
		if f.Logged[p.Symbol] == problem {
			continue
		}
		changed = true
		f.Logged[p.Symbol] = problem
		if problem == "" {
			e.log("오전 GPT 후보 확인 통과: " + p.Symbol + " " + info.Name + " (" + info.Market + ")")
		} else {
			e.log("오전 GPT 후보 편입 제외: " + p.Symbol + " " + p.Name + " - " + problem)
		}
	}
	if changed {
		writeJSONAtomic(s.path("stock-info.json"), f)
	}
}
