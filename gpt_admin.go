package main

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var modelName = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,100}$`)

func (s *store) gptAdmin(f url.Values) string {
	action := f.Get("gpt_action")
	if action == "test" {
		c := s.gptSettings()
		if c.Key == "" {
			return "먼저 GPT 키를 저장하세요."
		}
		result := askGPT(gptHTTP, c, PendingDecision{Symbol: "000000", Price: 101, Avg30: 100, Momentum: 0.01, CreatedAt: time.Now().Unix()})
		if result.Verdict == "error" {
			return "GPT 연결 실패 · " + result.Reason
		}
		return "GPT 연결 및 응답 형식 확인 완료"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.gptSettings()
	switch action {
	case "save":
		if key := strings.TrimSpace(f.Get("gpt_key")); key != "" {
			if !strings.HasPrefix(key, "sk-") || len(key) > 1024 || strings.ContainsAny(key, " \t\r\n") {
				return "API 키 형식을 확인하세요."
			}
			c.Key = key
		}
		c.Model = strings.TrimSpace(f.Get("gpt_model"))
		c.Mode = f.Get("gpt_mode")
		wait, err := strconv.Atoi(f.Get("gpt_wait"))
		if err != nil || wait < 60 || wait > 900 || !modelName.MatchString(c.Model) || (!c.backup() && c.Mode != "compare" && c.Mode != "off") {
			return "모델, 작동 방식과 대기 시간(60~900초)을 확인하세요."
		}
		if c.Mode != "off" && c.Key == "" {
			return "GPT 키가 필요합니다."
		}
		c.Wait = wait
	case "delete":
		c.Key = ""
		c.Mode = "off"
	case "approve", "reject":
		st := s.loadState()
		p := st.PendingDecision
		cfg := s.loadConfig()
		if p == nil || p.ID != f.Get("signal") || p.Mode != "live" || cfg == nil || cfg.settings().Mode != "live" || !cfg.settings().RequireMuse || s.loadDecision() != nil {
			return "유효한 실거래 대기 신호가 없거나 다른 명령이 접수됐습니다."
		}
		rows := s.comparisons()
		r := rows.find(p.ID)
		if !c.ready(p, r, time.Now().Unix()) || r.Human != "" || action == "approve" && r.Verdict != "approve" {
			return "승인할 수 없는 신호입니다."
		}
		if action == "reject" {
			st.PendingDecision, st.Approved = nil, nil
			st.Cooldown[p.Symbol] = time.Now().Unix() + 1800
			if s.saveState(st) != nil {
				return "거절 저장 실패"
			}
			r.Used = "관리자 reject"
			s.saveComparisons(rows)
			return "대기 신호 취소 완료 · 30분간 해당 종목 진입 중단"
		}
		r.Human = action
		if !s.saveComparisons(rows) {
			return "검토 결과 저장 실패"
		}
		return "관리자 검토 저장 완료 · 다음 틱에 Muse 응답을 우선 확인합니다."
	default:
		return "지원하지 않는 요청입니다."
	}
	c.Revision = randomHex(12)
	if writeJSONAtomic(s.path("gpt.json"), c) != nil {
		return "GPT 설정 저장 실패"
	}
	if action == "delete" {
		return "GPT 키 삭제 및 기능 끄기 완료"
	}
	return "GPT 설정 저장 완료 · 새 신호부터 적용됩니다."
}

func (s *store) gptPanel(csrf string, p *PendingDecision) string {
	c := s.gptSettings()
	status := "미등록"
	if c.Key != "" {
		status = "등록됨"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<section class="card"><h2 class="card-title">GPT 비교 및 백업</h2>
 <p>OpenAI API 키 · %s</p>
 <form method="post">%s
 <label class="field">API 키 (비우면 기존 키 유지)</label>
 <input type="password" name="gpt_key" autocomplete="new-password" placeholder="sk-…">
 <label class="field">모델</label><input type="text" name="gpt_model" value="%s">
 <label class="field">작동 방식</label><select name="gpt_mode">`, status, csrf, h(c.Model))
	for _, opt := range [][2]string{{"off", "꺼짐 · Muse만"}, {"compare", "A/B 비교 · Muse만 반영"}, {"backup", "Muse 무응답 시 GPT 호출"}, {"both", "A/B 비교 + 무응답 시 백업"}} {
		selected := ""
		if opt[0] == c.Mode {
			selected = " selected"
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, opt[0], selected, opt[1])
	}
	fmt.Fprintf(&b, `</select><label class="field">Muse 응답 대기 (초)</label><input type="number" min="60" max="900" name="gpt_wait" value="%d">
 <p class="card-sub">기계적 진입이 꺼져 있어야 합니다. 비교 시 즉시, 백업만 선택하면 대기 후 신호 수치를 OpenAI에 전송합니다. API 비용이 발생합니다. 설정 변경 시 이전 GPT 의견은 사용할 수 없습니다.</p>
 <div class="btn-row"><button class="primary" name="gpt_action" value="save">GPT 설정 저장</button></div></form>
 <form method="post">%s<div class="btn-row"><button name="gpt_action" value="test">저장된 키 연결 테스트 (유료 호출)</button>
 <button name="gpt_action" value="delete" onclick="return confirm('GPT 키를 삭제하고 기능을 끌까요?')">키 삭제</button></div></form>
 <p class="warn">백업은 모의투자에서 자동 반영합니다. 실거래는 GPT 찬성 시 새로고침 후 직접 승인하세요. 다음 틱 전에 도착한 Muse 판단이 우선합니다.</p>`, c.Wait, csrf)
	rows := s.comparisons()
	if p != nil {
		r := rows.find(p.ID)
		if p.Mode == "live" && c.ready(p, r, time.Now().Unix()) && r.Human == "" {
			fmt.Fprintf(&b, `<form method="post">%s<input type="hidden" name="signal" value="%s"><p>실거래 검토 · %s · 신호가 %s원 · 예상 %d주 · GPT %s</p><p>%s</p><div class="btn-row">`, csrf, h(p.ID), h(p.Symbol), fmtNum(p.Price), p.QtyEst, h(r.Verdict), h(r.Reason))
			if r.Verdict == "approve" {
				b.WriteString(`<button name="gpt_action" value="approve" onclick="return confirm('실제 매수 진입을 승인할까요?')">실거래 매수 승인</button>`)
			}
			b.WriteString(`<button name="gpt_action" value="reject">백업 거절</button></div></form>`)
		}
	}
	total, agree := 0, 0
	for _, r := range rows {
		if r.Muse != "" && (r.Verdict == "approve" || r.Verdict == "reject") {
			total++
			if r.Muse == r.Verdict {
				agree++
			}
		}
	}
	fmt.Fprintf(&b, `<div class="sub-title">Muse와 GPT 일치 %d / 공동 판단 %d건 · 최근 10건</div><ul class="list-clean">`, agree, total)
	for i := len(rows) - 1; i >= 0 && i >= len(rows)-10; i-- {
		r := rows[i]
		muse := r.Muse
		if muse == "" {
			muse = "응답 없음"
		}
		outcome := "관측 전 또는 시세 없음"
		if r.ObservedAt > 0 && r.SignalPrice > 0 {
			outcome = fmt.Sprintf("신호 %d초 후 %+.2f%%", (r.ObservedAt - r.Created), (r.LaterPrice/r.SignalPrice-1)*100)
		}
		fmt.Fprintf(&b, "<li>%s · %s (%s) · Muse %s · GPT %s (%s) %s · %s<br>%s</li>", time.Unix(r.Created, 0).In(kst).Format("01/02 15:04"), h(r.Symbol), h(r.Mode), h(muse), h(r.Verdict), h(r.Model), h(r.Used), outcome, h(r.Reason))
	}
	return b.String() + "</ul></section>"
}
