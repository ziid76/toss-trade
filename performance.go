package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

type evalRow struct {
	label, reason, mode string
	f                   *followUp
	sold                bool
}
type totals struct {
	n, wins int
	sum     float64
}

func (t *totals) add(x float64) {
	t.n++
	t.sum += x
	if x > 0 {
		t.wins++
	}
}
func (t totals) avg() string {
	if t.n == 0 {
		return "—"
	}
	return fmt.Sprintf("%+.2f%%", 100*t.sum/float64(t.n))
}
func (t totals) win() string {
	if t.n == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(t.wins)/float64(t.n))
}
func (s *store) performancePanel() string {
	var b strings.Builder
	var days []basket
	readJSON(s.path("baskets.json"), &days)
	trades := s.loadTrades()
	signals := s.loadSignals()
	b.WriteString(`<section class="card ai"><h2 class="card-title">선정 주체별 성과</h2><p class="card-sub">최근 60개 기록일 · 개장 10분 후 → 마감 15분 전 동일 비중 등락률. 공동 선정은 한 번만 집계합니다. 매매 여부와 무관하며 양쪽 시세가 있는 표본만 계산합니다.</p><div style="overflow:auto"><table><thead><tr><th>선정</th><th>유효 / 전체</th><th>평균 등락</th><th>상승 비율</th><th>모의 청산 · 손익</th><th>실거래 청산 · 손익</th></tr></thead><tbody>`)
	for _, src := range []string{"GPT", "Muse", "공동", supplementOrigin} {
		var all int
		var t totals
		dates := map[string]bool{}
		for _, day := range days {
			dates[day.Day] = true
			for _, r := range day.Rows {
				if r.Source == src {
					all++
					if positive(r.Open) && positive(r.Close) {
						t.add(r.Close/r.Open - 1)
					}
				}
			}
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%d / %d</td><td>%s</td><td>%s</td>", src, t.n, all, t.avg(), t.win())
		for _, mode := range []string{"paper", "live"} {
			var pnl totals
			for _, tr := range trades {
				if tr != nil && tr.Origin == src && tr.Mode == mode && dates[tr.Date] && tr.Status == "CLOSED" && !strings.Contains(tr.SellReason, "추정") {
					pnl.add(tr.PnL)
				}
			}
			fmt.Fprintf(&b, "<td>%d건 · %s원</td>", pnl.n, h(fmtNum(pnl.sum)))
		}
		b.WriteString("</tr>")
	}
	b.WriteString(`</tbody></table></div><p class="card-sub">청산은 매수 신호 당시 출처 기준이며 부분 매도는 건별로 집계합니다. 추정 청산은 제외합니다.</p>`)
	names := s.candidateNames()
	if len(days) > 0 {
		last := days[len(days)-1]
		var syms []string
		for k := range last.Rows {
			syms = append(syms, k)
		}
		sort.Strings(syms)
		fmt.Fprintf(&b, "<details><summary>%s 선정 내역</summary>", h(last.Day))
		for _, sym := range syms {
			r := last.Rows[sym]
			rate := "—"
			if positive(r.Open) && positive(r.Close) {
				rate = pctString(r.Close/r.Open - 1)
			}
			fmt.Fprintf(&b, "<p>%s · %s %s · %s</p>", h(r.Source), h(names[sym]), h(sym), rate)
		}
		b.WriteString("</details>")
	}
	var rows []evalRow
	for _, tr := range trades {
		if tr != nil && tr.Follow != nil && tr.Status == "CLOSED" && !strings.Contains(tr.SellReason, "추정") {
			rows = append(rows, evalRow{tr.Name + " " + tr.Symbol, tr.SellReason, tr.Mode, tr.Follow, true})
		}
	}
	for _, v := range signals {
		if v != nil && v.Side == "SELL" && v.FinalDecision == "hold" && v.Follow != nil {
			rows = append(rows, evalRow{v.Name + " " + v.Symbol, v.Reason, v.Mode, v.Follow, false})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].f.At > rows[j].f.At })
	b.WriteString(`</section><section class="card ai"><h2 class="card-title">매도 · 보유 사후 평가</h2><p class="card-sub">매도는 체결가, 보유는 결정 직후 관측가 대비 등락입니다. 매도 후 하락과 보유 후 상승을 유리하게 표시합니다. 각 시점부터 2분 내 첫 유효 시세를 사용하며 결측은 — 로 표시합니다. 이후 최고·최저는 매도 뒤 60분(당일 장중) 동안 관측한 값입니다. 수수료·세금 제외.</p><div style="overflow:auto"><table><thead><tr><th>구분</th><th>5분</th><th>15분</th><th>30분</th><th>60분</th></tr></thead><tbody>`)
	for _, mode := range []string{"paper", "live"} {
		for _, sold := range []bool{true, false} {
			var tt [4]totals
			for _, r := range rows {
				if r.mode != mode || r.sold != sold || !positive(r.f.Base) {
					continue
				}
				for i, p := range r.f.Prices {
					if positive(p) {
						v := p/r.f.Base - 1
						if sold {
							v = -v
						}
						tt[i].add(v)
					}
				}
			}
			fmt.Fprintf(&b, "<tr><td>%s %s 유리한 비율</td>", mode, map[bool]string{true: "매도", false: "보유"}[sold])
			for _, t := range tt {
				fmt.Fprintf(&b, "<td>%s (%d건)</td>", t.win(), t.n)
			}
			b.WriteString("</tr>")
		}
	}
	b.WriteString(`</tbody></table><details open><summary>최근 30건 상세</summary><table><thead><tr><th>기준 시각</th><th>종목</th><th>판단</th><th>기준가</th><th>5분</th><th>15분</th><th>30분</th><th>60분</th><th>이후 최고 / 최저</th></tr></thead><tbody>`)
	for _, r := range rows[:min(30, len(rows))] {
		f := r.f
		base := "—"
		if positive(f.Base) {
			base = fmtNum(f.Base)
		}
		fmt.Fprintf(&b, `<tr><td>%s</td><td>%s</td><td><details><summary>%s %s</summary>%s</details></td><td>%s</td>`, time.Unix(f.At, 0).In(kst).Format("01-02 15:04"), h(r.label), h(r.mode), map[bool]string{true: "매도", false: "보유"}[r.sold], h(r.reason), base)
		for _, p := range f.Prices {
			if !positive(f.Base) || !positive(p) {
				b.WriteString("<td>—</td>")
				continue
			}
			v := p/f.Base - 1
			color := "inherit"
			if v != 0 {
				color = "#dc553e"
				if (v < 0) == r.sold {
					color = "#119667"
				}
			}
			fmt.Fprintf(&b, `<td style="color:%s">%s</td>`, color, pctString(v))
		}
		if positive(f.Base) && positive(f.High) && positive(f.Low) {
			fmt.Fprintf(&b, "<td>%s / %s</td>", pctString(f.High/f.Base-1), pctString(f.Low/f.Base-1))
		} else {
			b.WriteString("<td>—</td>")
		}
		b.WriteString("</tr>")
	}
	return b.String() + "</tbody></table></details></div></section>"
}
