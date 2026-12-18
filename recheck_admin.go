package main

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

func parseRetryPolicy(f url.Values) (retryPolicy, error) {
	p := retryPolicy{Events: f.Has("retry_events")}
	for name, dst := range map[string]*int{"retry_count": &p.Count, "retry_first": &p.First, "retry_every": &p.Every, "retry_ttl": &p.TTL} {
		v, err := strconv.Atoi(f.Get(name))
		if err != nil {
			return p, fmt.Errorf("재판단 횟수와 시간은 정수로 입력하세요")
		}
		*dst = v
	}
	v, err := strconv.ParseFloat(f.Get("retry_chase"), 64)
	p.ChasePct = v
	if err != nil || !p.valid() {
		return p, fmt.Errorf("재판단 설정 범위를 확인하세요. 마지막 예정 회차부터 만료까지 최소 2분이 필요합니다")
	}
	return p, nil
}
func retryFields(p retryPolicy) string {
	checked := ""
	if p.Events {
		checked = " checked"
	}
	return fmt.Sprintf(`<fieldset id="retry-settings"><legend>GPT 매수 유보 재판단</legend><div class="ai-grid">
<label class="field">추가 횟수 (0은 중지)<input required type="number" name="retry_count" min="0" max="4" value="%d"></label>
<label class="field">첫 대기 (분)<input required type="number" name="retry_first" min="1" max="18" value="%d"></label>
<label class="field">이후 간격 (분)<input required type="number" name="retry_every" min="1" max="18" value="%d"></label>
<label class="field">최초 신호부터 만료 (분)<input required type="number" name="retry_ttl" min="3" max="20" value="%d"></label>
<label class="field">최초가 대비 상승 한도 (%%)<input required type="number" name="retry_chase" min="0.01" max="1.5" step="0.01" value="%g"></label></div>
<label><input type="checkbox" name="retry_events"%s> 1분 뒤부터 거래량·상대강도 개선, VWAP 또는 모멘텀 회복 시 조기 재판단</label>
<p class="card-sub">주도 모델의 매수 유보 시 주도·백업과 유보한 참고 모델을 다시 호출합니다. 추가 비용이 발생합니다. 마지막 예정 회차에 최소 2분을 남겨 주세요. 원래 신호 만료를 넘기지 않으며 최종 유보는 거절로 처리합니다.</p></fieldset>`, p.Count, p.First, p.Every, p.TTL, p.ChasePct, checked)
}

type retryStats struct {
	total, done, wins int
	ret, mfe, mae     float64
}

func (s *store) retryPanel() string {
	var b, details strings.Builder
	b.WriteString(`<section class="card" id="retry-report"><style>#retry-report{min-width:0}#retry-report table{white-space:nowrap;font-size:13px;width:100%;border-collapse:collapse}#retry-report td,#retry-report th{padding:8px;border-bottom:1px solid #8884;text-align:left}</style><h2 class="card-title">매수 유보 · 회차별 비교</h2>`)
	queue := s.loadState().Rechecks
	fmt.Fprintf(&b, "<p>재판단·관리자 승인 대기 %d건</p>", len(queue))
	for _, p := range queue {
		if p != nil {
			if p.ConsentOnly {
				fmt.Fprintf(&b, "<div>%s · 관리자 승인 검토 · %s 만료</div>", h(p.Symbol), clockQuant(p.ExpiresAt))
				continue
			}
			fmt.Fprintf(&b, "<div>%s · %d차 · %s 만료", h(p.Symbol), p.Round, clockQuant(p.ExpiresAt))
			if p.RetryDue > 0 {
				fmt.Fprintf(&b, " · %s", h(retryScheduleText(p)))
			}
			if p.RetryDelay != "" {
				fmt.Fprintf(&b, " · 지연 · %s", h(p.RetryDelay))
			}
			b.WriteString("</div>")
		}
	}
	b.WriteString(`<p class="card-sub">최초 주도 모델이 유보한 신호 기준입니다. 회차별 요청가에서 약 15분 뒤까지 수집한 시세로 가상 수익률과 최대 상승폭(MFE)·최대 하락폭(MAE)을 계산합니다. 비용 제외, 미관측은 평균과 승률에서 제외합니다. 회차별 표본이 다를 수 있습니다.</p>`)
	rows := s.comparisons()
	stats := map[string]*retryStats{}
	var keys []string
	count := 0
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		if len(r.Rounds) == 0 {
			continue
		}
		deferred := false
		for _, v := range r.Rounds[0].Votes {
			if v.Model == r.Model && v.Verdict == "abstain" {
				deferred = true
			}
		}
		if !deferred {
			continue
		}
		count++
		for j, a := range r.Rounds {
			for _, v := range a.Votes {
				key := fmt.Sprintf("%s · %d차 · %s · %s", r.Mode, j+1, v.Model, v.Verdict)
				if stats[key] == nil {
					keys = append(keys, key)
					stats[key] = &retryStats{}
				}
				z := stats[key]
				z.total++
				ret := "—"
				if a.Observed > 0 {
					z.done++
					z.ret += a.Return
					z.mfe += a.MFE
					z.mae += a.MAE
					if a.Return > 0 {
						z.wins++
					}
					ret = pctString(a.Return) + " / " + pctString(a.MFE) + " / " + pctString(a.MAE)
				}
				if count <= 30 {
					fmt.Fprintf(&details, `<tr><td>%s · %s<br>%s</td><td>%s<br>%d차 · %s</td><td>%s · %s<br><span style="display:block;white-space:normal;width:22em">%s</span></td><td>%s</td><td>%g<br>%s / %.2f / %s</td><td>%s</td>%s</tr>`, h(r.Symbol), h(r.Mode), h(r.ID), clockQuant(a.At), j+1, h(a.Trigger), h(v.Model), h(v.Verdict), h(v.Reason), h(r.FinalDecision), a.Price, pctString(a.Momentum), a.Avg30, pctValueString(a.IndexPct), ret, quantCells(a.Indicators))
				}
			}
		}
	}
	if count == 0 {
		return b.String() + "<p>유보 이력이 없습니다.</p></section>"
	}
	slices.Sort(keys)
	b.WriteString(`<div style="overflow:auto;max-height:320px"><table><thead><tr><th>모드 · 회차 · 모델 · 판단</th><th>관측 / 전체</th><th>승률</th><th>평균 수익률</th><th>평균 MFE</th><th>평균 MAE</th></tr></thead><tbody>`)
	for _, k := range keys {
		z := stats[k]
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%d / %d</td>", h(k), z.done, z.total)
		if z.done == 0 {
			b.WriteString(`<td colspan="4">—</td>`)
		} else {
			n := float64(z.done)
			fmt.Fprintf(&b, "<td>%.1f%%</td><td>%s</td><td>%s</td><td>%s</td>", 100*float64(z.wins)/n, pctString(z.ret/n), pctString(z.mfe/n), pctString(z.mae/n))
		}
		b.WriteString("</tr>")
	}
	return b.String() + `</tbody></table></div><details><summary>최근 유보 신호 30건 · 회차별 지표와 판단 근거</summary><div style="overflow:auto;max-height:540px"><table><thead><tr><th>종목 · 신호</th><th>시각 · 계기</th><th>모델 판단</th><th>최종 결정</th><th>가격 · 모멘텀 / 30분 평균 / 지수</th><th>15분 / MFE / MAE</th><th>관측</th><th>VWAP</th><th>RVOL</th><th>RS</th><th>ROC 1/5/15/30</th><th>EMA 5/20</th><th>ATR</th><th>스프레드</th></tr></thead><tbody>` + details.String() + "</tbody></table></div></details></section>"
}
