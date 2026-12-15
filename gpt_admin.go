package main

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var modelPresets = []string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol"}

// Keep previously configured IDs selectable without accepting arbitrary new IDs.
func (c gptSettings) choices() []string {
	ids := slices.Clone(modelPresets)
	for _, id := range append([]string{c.Model, c.BackupModel, c.FinalModel}, c.CompareModels...) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *store) gptAdmin(f url.Values) string {
	action := f.Get("gpt_action")
	if action == "test" {
		c := s.gptSettings()
		if c.Key == "" {
			return "먼저 GPT 키를 저장하세요."
		}
		if id := f.Get("test_model"); id != "" {
			if !slices.Contains(c.choices(), id) {
				return "테스트 모델을 확인하세요."
			}
			c.Model = id
		}
		result, usage := askGPT(gptHTTP, c, PendingDecision{Price: 101, Avg30: 100, Momentum: 0.01})
		if result.Verdict == "error" {
			return c.Model + " 연결 실패 · " + result.Reason + " · " + usage.label()
		}
		return c.Model + " 연결 및 응답 형식 확인 완료 · " + usage.label()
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
		options := c.choices()
		c.Model = f.Get("gpt_model")
		c.BackupModel = f.Get("backup_model")
		c.FinalModel = f.Get("final_model")
		if !slices.Contains(options, c.finalModel()) {
			return "최종 검토 모델을 확인하세요."
		}
		if !slices.Contains(options, c.Model) || !slices.Contains(options, c.backupModel()) {
			return "목록에서 모델을 선택하세요."
		}
		c.CompareModels = nil
		for _, id := range f["compare_model"] {
			if !slices.Contains(options, id) {
				return "비교 모델을 확인하세요."
			}
			if id != c.Model && !slices.Contains(c.CompareModels, id) {
				c.CompareModels = append(c.CompareModels, id)
			}
		}
		if len(c.CompareModels) > 2 {
			return "추가 비교 모델은 최대 2개입니다."
		}
		c.Mode = f.Get("gpt_mode")
		wait, err := strconv.Atoi(f.Get("gpt_wait"))
		if err != nil || wait < 60 || wait > 900 || (!c.backup() && !c.twoStage() && c.Mode != "compare" && c.Mode != "off") {
			return "모델, 작동 방식과 대기 시간(60~900초)을 확인하세요."
		}
		if c.Mode != "off" && c.Key == "" {
			return "GPT 키가 필요합니다."
		}
		c.Wait = wait
		if c.Mode == "both" {
			c.Wait = max(360, c.Wait)
		}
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
		now := time.Now().Unix()
		final := c.manualFinal(p, r, now)
		if final != (f.Get("review_stage") == "final") || !final && !c.ready(p, r, now) || r.Human != "" || !final && action == "approve" && r.Verdict != "approve" {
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
		return "관리자 검토 저장 완료 · 다음 틱에 가격과 지수를 재검증합니다."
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

func modelOptions(ids []string, chosen string) string {
	var b strings.Builder
	for _, id := range ids {
		selected := ""
		if id == chosen {
			selected = " selected"
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, h(id), selected, h(id))
	}
	return b.String()
}

func (s *store) gptPanel(csrf string, p *PendingDecision) string {
	c := s.gptSettings()
	status := "키 미등록"
	if c.Key != "" {
		status = "키 등록됨"
	}
	ids := c.choices()
	var b strings.Builder
	fmt.Fprintf(&b, `<section class="card ai">
 <div class="card-head"><h2 class="card-title">GPT 비교 및 백업</h2><span class="ai-badge">%s</span></div>
 <form method="post" id="ai-settings">%s
 <div class="ai-grid">
 <label class="field">OpenAI API 키<input type="password" name="gpt_key" autocomplete="new-password" placeholder="변경할 때만 입력"></label>
 <label class="field">작동 방식<select name="gpt_mode">`, status, csrf)
	for _, opt := range [][2]string{{"off", "꺼짐 · Muse만"}, {"staged", "2단계 판단 · Muse 필수"}, {"both", "2단계 판단 + 무응답 백업"}, {"compare", "1차 비교만 · Muse 결정"}, {"backup", "Muse 무응답 시 백업만"}} {
		selected := ""
		if opt[0] == c.Mode {
			selected = " selected"
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, opt[0], selected, opt[1])
	}
	fmt.Fprintf(&b, `</select></label>
 <label class="field">Muse 대기 시간 (초)<input type="number" required min="60" max="900" name="gpt_wait" value="%d"></label>
 </div>
 <div class="ai-block">
 <div class="ai-grid">
 <label class="field">장중 시그널 평가<select name="gpt_model">%s</select></label>
 <label class="field">Muse 무응답 백업<select name="backup_model"><option value="">장중 평가 모델과 동일</option>%s</select></label>
 <label class="field">Muse 검토 후 최종 판단<select name="final_model"><option value="">장중 평가 모델과 동일</option>%s</select></label>
 </div>
 <fieldset><legend>장중 추가 비교 모델 · 최대 2개</legend><div class="ai-picks">`, c.Wait, modelOptions(ids, c.Model), modelOptions(ids, c.BackupModel), modelOptions(ids, c.FinalModel))
	for _, id := range ids {
		checked := ""
		if slices.Contains(c.CompareModels, id) {
			checked = " checked"
		}
		fmt.Fprintf(&b, `<label><input type="checkbox" name="compare_model" value="%s"%s>%s</label>`, h(id), checked, h(id))
	}
	b.WriteString(`</div></fieldset>
 <p id="ai-count" class="card-sub" aria-live="polite">모델별로 API 요금이 발생하며 같은 모델은 한 번만 호출합니다.</p>
 </div><div class="ai-actions"><button class="primary" name="gpt_action" value="save">GPT 설정 저장</button><span class="card-sub">저장하면 이전 신호의 GPT 의견은 백업에 사용할 수 없습니다.</span></div></form>`)
	fmt.Fprintf(&b, `<form method="post" class="ai-block ai-tools">%s
 <label class="field">연결 테스트 모델<select name="test_model">%s</select></label>
 <button name="gpt_action" value="test">저장된 키 테스트 · 유료</button>
 <button class="danger" name="gpt_action" value="delete" onclick="return confirm('GPT 키를 삭제하고 기능을 끌까요?')">키 삭제</button></form>
 <p class="ai-note">기계적 진입을 끄세요. 2단계 판단은 신호 발생 시 1차 평가 후 Muse 검토가 오면 최종 모델을 호출합니다. Muse 거절은 진입을 차단합니다. 실거래는 관리자 승인도 필요합니다. 2단계 무응답 백업은 최소 360초 후 적용합니다.</p>
 <script>
 (()=>{
 const f=document.getElementById('ai-settings'), field=n=>f.elements.namedItem(n).value;
 function update(){
 const mode=field('gpt_mode'),main=field('gpt_model'),backup=field('backup_model')||main;
 const staged=mode==='both'||mode==='staged',comparison=staged||mode==='compare';
 const models=new Set(comparison?[main]:[]);
 const boxes=Array.from(f.querySelectorAll('[name=compare_model]'));
 for(const box of boxes){
 if(box.value===main)box.checked=false;
 box.disabled=box.value===main;
 if(comparison&&box.checked)models.add(box.value);
 }
 if(mode==='both'||mode==='backup')models.add(backup);
 const count=boxes.filter(x=>x.checked).length;
 const msg=count>2?'추가 모델을 2개까지만 선택하세요.':mode==='off'?'GPT 호출이 꺼져 있습니다.':(mode==='backup'?'Muse 무응답 시 ':'신호 발생 즉시 ')+models.size+'개 모델 호출 · 같은 모델은 한 번만 호출합니다.';
 document.getElementById('ai-count').textContent=staged&&count<=2?'신호당 1차 '+models.size+'회 + Muse 응답 후 최종 1회 · 각 호출에 요금이 발생합니다.':msg;
 f.querySelector('button').disabled=count>2;
 }
 f.addEventListener('change',update);update();
 })();
 </script>`, csrf, modelOptions(ids, c.Model))
	rows := s.comparisons()
	if p != nil {
		r := rows.find(p.ID)
		if c.manualFinal(p, r, time.Now().Unix()) && r.Human == "" {
			fmt.Fprintf(&b, `<form class="warn" method="post">%s<input type="hidden" name="review_stage" value="final"><input type="hidden" name="signal" value="%s"><strong>최종 검토 · %s · 신호가 %s원 · 예상 %d주</strong><p>Muse 승인 · %s</p><p>%s 승인 · %s</p><div class="btn-row"><button name="gpt_action" value="approve" onclick="return confirm('실거래 진입을 승인할까요?')">실거래 매수 승인</button><button name="gpt_action" value="reject">진입 거절</button></div></form>`, csrf, h(p.ID), h(s.symbolLabel(p.Symbol)), fmtNum(p.Price), p.QtyEst, h(r.MuseReason), h(r.Final.Model), h(r.Final.Reason))
		} else if p.Mode == "live" && c.ready(p, r, time.Now().Unix()) && r.Human == "" {
			fmt.Fprintf(&b, `<form method="post">%s<input type="hidden" name="signal" value="%s"><p>실거래 검토 · %s · 신호가 %s원 · 예상 %d주 · %s %s</p><p>%s</p><div class="btn-row">`, csrf, h(p.ID), h(p.Symbol), fmtNum(p.Price), p.QtyEst, h(r.Model), h(verdictLabel(r.Verdict)), h(r.Reason))
			if r.Verdict == "approve" {
				b.WriteString(`<button name="gpt_action" value="approve" onclick="return confirm('실제 매수 진입을 승인할까요?')">실거래 매수 승인</button>`)
			}
			b.WriteString(`<button name="gpt_action" value="reject">백업 거절</button></div></form>`)
		}
	}
	b.WriteString(`</section><section class="card ai"><div class="card-head"><h2 class="card-title">장중 시그널 비교</h2><span class="card-sub">최근 10개 신호</span></div>`)
	if len(rows) == 0 {
		return b.String() + `<div class="ai-tip">아직 평가한 신호가 없습니다. 장중 비교를 켜면 모델별 판단과 근거가 표시됩니다.</div></section>`
	}
	labels := s.candidateNames()
	if len(rows) > 0 {
		for _, tr := range s.loadTrades() {
			if tr != nil && tr.Name != "" && labels[tr.Symbol] == "" {
				labels[tr.Symbol] = tr.Name
			}
		}
	}
	b.WriteString(reviewTable(rows, labels))
	type metric struct{ calls, paired, agree, errors int }
	stats := map[string]*metric{}
	var names []string
	var sum tokenUsage
	measured := 0
	for _, r := range rows {
		if r.Final != nil && r.Final.Usage != nil {
			u := r.Final.Usage
			measured++
			sum.Input += u.Input
			sum.Output += u.Output
			sum.Details.Reasoning += u.Details.Reasoning
		}
		for _, v := range r.reviews() {
			if stats[v.Model] == nil {
				names = append(names, v.Model)
				stats[v.Model] = &metric{}
			}
			m := stats[v.Model]
			m.calls++
			if v.Verdict == "error" {
				m.errors++
			}
			if r.Muse != "" && (v.Verdict == "approve" || v.Verdict == "reject") {
				m.paired++
				if v.Verdict == r.Muse {
					m.agree++
				}
			}
			if u := v.Usage; u != nil {
				measured++
				sum.Input += u.Input
				sum.Output += u.Output
				sum.Details.Reasoning += u.Details.Reasoning
			}
		}
	}
	b.WriteString(`<div class="ai-stats">`)
	for _, id := range names {
		m := stats[id]
		fmt.Fprintf(&b, `<div><strong>%s</strong><br>Muse 일치 %d / 공동 판단 %d건<br>요청 %d건 · 오류 %d건</div>`, h(id), m.agree, m.paired, m.calls, m.errors)
	}
	b.WriteString("</div>")
	if measured > 0 {
		fmt.Fprintf(&b, `<p class="card-sub">보관 신호 중 사용량 확인 %d건 합계 · %s · 연결 테스트 제외</p>`, measured, sum.label())
	}
	for i := len(rows) - 1; i >= 0 && i >= len(rows)-10; i-- {
		r := rows[i]
		muse := "응답 없음"
		if r.Muse != "" {
			muse = verdictLabel(r.Muse)
		}
		outcome := "관측 전 또는 시세 없음"
		if r.ObservedAt > 0 && r.SignalPrice > 0 {
			outcome = fmt.Sprintf("신호 %d초 후 %+.2f%%", r.ObservedAt-r.Created, (r.LaterPrice/r.SignalPrice-1)*100)
		}
		open := ""
		if i == len(rows)-1 {
			open = " open"
		}
		fmt.Fprintf(&b, `<details class="ai-result"%s><summary>%s · %s (%s) · Muse %s <span class="card-sub">%s %s</span></summary>`, open, time.Unix(r.Created, 0).In(kst).Format("01/02 15:04:05"), h(r.label(labels)), h(r.Mode), h(muse), outcome, h(r.Used))
		if r.Muse != "" {
			fmt.Fprintf(&b, `<p>Muse %s · %s</p>`, h(muse), h(r.MuseReason))
		}
		if r.Final != nil {
			fmt.Fprintf(&b, `<p>최종 %s %s · %s<br><span class="card-sub">%s</span></p>`, h(r.Final.Model), reviewBadge(r.Final.Verdict), h(r.Final.Reason), r.Final.Usage.label())
		}
		for _, v := range r.reviews() {
			role := ""
			if v.Model != "" && v.Model == r.BackupModel {
				role = " · 백업"
			}
			fmt.Fprintf(&b, `<div class="ai-row"><strong>%s%s</strong><span class="ai-badge" data-v="%s">%s</span><div>%s<div class="card-sub">%s</div></div></div>`, h(v.Model), role, h(v.Verdict), h(verdictLabel(v.Verdict)), h(v.Reason), v.Usage.label())
		}
		b.WriteString("</details>")
	}
	return b.String() + "</section>"
}

func (r comparison) reviews() []modelReview {
	return append([]modelReview{{Model: r.Model, opinion: r.opinion, Usage: r.Usage}}, r.Observers...)
}

func verdictLabel(v string) string {
	return map[string]string{"approve": "승인", "reject": "거절", "abstain": "유보", "pending": "분석 중", "error": "오류"}[v]
}

func (r comparison) label(names map[string]string) string {
	name := r.Name
	if name == "" || name == r.Symbol {
		name = names[r.Symbol]
	}
	if name == "" || name == r.Symbol {
		return r.Symbol
	}
	return name + " (" + r.Symbol + ")"
}

func reviewBadge(v string) string {
	label := verdictLabel(v)
	switch v {
	case "approve":
		label = "승인"
	case "pending":
		label = "대기"
	case "":
		return "—"
	}
	return `<span class="ai-badge" data-v="` + h(v) + `">` + h(label) + `</span>`
}

func reviewTable(rows comparisons, names map[string]string) string {
	rows = rows[max(0, len(rows)-10):]
	var models []string
	for i := len(rows) - 1; i >= 0; i-- {
		for _, v := range rows[i].reviews() {
			if !slices.Contains(models, v.Model) {
				models = append(models, v.Model)
			}
		}
	}
	var b strings.Builder
	b.WriteString(`<div class="review-scroll" tabindex="0"><table class="review-grid"><thead><tr><th>신호 시각 · KST</th><th>종목</th><th>신호가 / 예상 금액</th>`)
	for _, id := range models {
		fmt.Fprintf(&b, "<th>1차<br>%s</th>", h(id))
	}
	b.WriteString("<th>Muse</th><th>최종 판단</th><th>판단 반영</th></tr></thead><tbody>")
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		amount := "—"
		if r.QtyEst > 0 {
			amount = fmtNum(r.SignalPrice*float64(r.QtyEst)) + "원"
		}
		fmt.Fprintf(&b, `<tr><td>%s<br><small>%s</small></td><td>%s</td><td>%s원<br><small>%s</small></td>`, time.Unix(r.Created, 0).In(kst).Format("01/02 15:04:05"), h(r.Mode), h(r.label(names)), fmtNum(r.SignalPrice), amount)
		first := map[string]string{}
		for _, v := range r.reviews() {
			first[v.Model] = v.Verdict
		}
		for _, id := range models {
			fmt.Fprintf(&b, "<td>%s</td>", reviewBadge(first[id]))
		}
		final, used := "", r.Used
		if r.Final != nil {
			final = r.Final.Verdict
		}
		if used == "" {
			used = "—"
		}
		if r.Muse == "reject" {
			used = "Muse 거절"
		} else if r.Human == "approve" && r.Used == "" {
			used = "관리자 승인"
		} else if r.Mode == "live" && final == "approve" && r.Used == "" && time.Now().Unix() < r.Created+decisionWaitSeconds {
			used = "관리자 대기"
		}
		fmt.Fprintf(&b, "<td>%s</td><td>%s<br><small>%s</small></td><td>%s</td></tr>", reviewBadge(r.Muse), reviewBadge(final), h(r.FinalModel), h(used))
	}
	return b.String() + "</tbody></table></div>"
}
