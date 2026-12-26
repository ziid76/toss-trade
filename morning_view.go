package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const morningCSS = `
.morning-box{border-top:3px solid #2563eb;overflow-wrap:anywhere}
.morning-head,.morning-counts,.morning-list{display:flex;flex-wrap:wrap;align-items:center;gap:8px}
.morning-head h2{font-size:17px;margin:0 4px 0 0}
.morning-head small{color:var(--muted);font-size:13px}
.morning-box b,.morning-list span{background:#eff6ff;color:#1e40af;border-radius:8px;padding:5px 9px;font-size:13px}
.morning-box .ok{background:#ecfdf5;color:#047857}
.morning-box .wait{background:#fff7ed;color:#92400e}
.morning-counts,.morning-list,.morning-box details,.morning-box p{margin:10px 0 0}
.morning-box p,.morning-box details{font-size:13px;line-height:1.65}
.morning-box summary{cursor:pointer;color:#1d4ed8;font-weight:600}
.morning-box pre{white-space:pre-wrap;font:inherit;max-height:360px;overflow:auto}
`

func (s *store) morningForDay(day string, current bool) morningReport {
	var r morningReport
	if readJSON(s.path("morning.json"), &r) && r.Date == day {
		return r
	}
	if !current && dateRe.MatchString(day) {
		r = morningReport{}
		if readJSON(s.path("morning-"+day+".json"), &r) && r.Date == day {
			return r
		}
	}
	return morningReport{}
}

func (s *store) morningSummary(now time.Time, day string) string {
	today := now.In(kst).Format(time.DateOnly)
	if day == "" {
		day = today
	}
	return s.renderMorning(now, day, s.morningForDay(day, day == today), true)
}

// 관리 화면은 독립 목록을, 거래 화면은 통합 목록 아래 보고서만 표시한다.
func (s *store) renderMorning(now time.Time, day string, r morningReport, showList bool) string {
	now = now.In(kst)
	current := day == now.Format(time.DateOnly)
	session := krxDay(now)
	c := s.gptSettings()
	status, style := r.Status, "wait"
	if r.Date != day || status == "" {
		r = morningReport{}
		switch {
		case !current:
			status = "선택한 날짜의 보고서 없음"
		case c.MorningModel == "":
			status = "오전 추천 모델 미설정"
		case c.Key == "":
			status = "GPT 키 미설정"
		case session.reason() != "":
			status = session.reason() + " · 자동 실행 없음"
		case now.Before(session.morning()):
			status = session.morning().Format("15:04") + " 실행 예정"
		case now.Before(session.open):
			status = "실행 대기 중"
		default:
			status = "오늘 실행 기록 없음"
		}
	} else if status == morningDone {
		style = "ok"
	} else if status == morningRunning && now.Unix()-r.StartedAt > int64(morningTimeout/time.Second)+60 {
		status = "검색 지연 · 실행 상태 확인 필요"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<section class="card morning-box"><div class="morning-head"><h2>오전 GPT 종목 추천</h2><b class="%s">%s</b><small>%s`, style, h(status), h(day))
	if r.StartedAt > 0 {
		fmt.Fprintf(&b, " · %s 시작 · %d번째 시도", time.Unix(r.StartedAt, 0).In(kst).Format("15:04:05"), r.Attempts)
	}
	if r.FinishedAt >= r.StartedAt && r.FinishedAt > 0 {
		fmt.Fprintf(&b, " · %s 종료", time.Unix(r.FinishedAt, 0).In(kst).Format("15:04:05"))
	}
	if r.Model != "" {
		fmt.Fprintf(&b, " · %s", h(r.Model))
	}
	b.WriteString("</small></div>")
	if r.Detail != "" {
		fmt.Fprintf(&b, "<p>%s</p>", h(r.Detail))
	}
	if r.Status != morningDone {
		return b.String() + "</section>"
	}
	var labels, notes []string
	if showList {
		var included, excluded, pending, shared int
		var active, muse []string
		var f stockInfoFile
		if current {
			active = s.effectiveUniverse(day)
			muse = s.museUniverse(day)
			f = s.loadStockInfo(day)
		}
		for _, p := range r.Picks {
			label := h(p.Name) + " " + h(p.Symbol)
			class := ""
			if current {
				info, known := f.Rows[p.Symbol]
				why := pickProblem(p, info, known)
				switch {
				case !known || why == "거래대금 미확인":
					pending++
					notes = append(notes, label+" · "+h(why))
					continue
				case why != "":
					excluded++
					notes = append(notes, label+" · "+h(why))
					continue
				case !slices.Contains(active, p.Symbol):
					label += " · 미편입"
					class = "wait"
				default:
					included++
					class = "ok"
					if slices.Contains(muse, p.Symbol) {
						shared++
						label += " · Muse 중복"
					}
				}
			}
			labels = append(labels, `<span class="`+class+`">`+label+"</span>")
		}
		fmt.Fprintf(&b, `<div class="morning-counts"><b>추천 %d종목</b>`, len(r.Picks))
		if current {
			fmt.Fprintf(&b, `<b class="ok">감시 목록 포함 %d종목</b><b class="wait">제외 %d종목</b>`, included, excluded)
			if pending > 0 {
				fmt.Fprintf(&b, `<b>검증 대기 %d종목</b>`, pending)
			}
			fmt.Fprintf(&b, "<small>전체 감시 %d종목 · 추천 중 Muse 중복 %d종목</small>", len(active), shared)
		}
		b.WriteString("</div>")
	}
	if current {
		var note string
		switch {
		case len(s.dailyPicks(day)) == 0:
			note = "보고서의 후보 형식 또는 출처를 확인하세요."
		case !c.MorningInclude:
			note = "GPT 후보 자동 편입이 꺼져 있습니다."
		case c.MorningModel == "" || c.Key == "":
			note = "GPT 모델 또는 키 설정을 확인하세요."
		case s.tradingSettings().Mode == "live" && !c.MorningLive:
			note = "실거래 후보 편입이 꺼져 있습니다."
		case s.tradingSettings().Mode == "off":
			note = "거래 모드가 꺼져 있습니다."
		}
		if note != "" {
			fmt.Fprintf(&b, "<p>%s</p>", note)
		}
	}
	if len(labels) > 0 {
		b.WriteString(`<div class="morning-list">` + strings.Join(labels, "") + "</div>")
	}
	if len(notes) > 0 {
		b.WriteString("<p>" + strings.Join(notes, "<br>") + "</p>")
	}
	if r.Text != "" {
		fmt.Fprintf(&b, "<details><summary>추천 보고서와 출처 보기</summary><pre>%s</pre>", h(r.Text))
		for i, link := range r.Links {
			if sourceURL(link) {
				fmt.Fprintf(&b, `<a href="%s" target="_blank" rel="noopener noreferrer">출처 %d</a> `, h(link), i+1)
			}
		}
		b.WriteString("</details>")
	}
	return b.String() + "</section>"
}
