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
		if c.internal() && f.Get("gpt_mode") != "internal" && f.Get("gpt_mode") != "paused" {
			return "이전 설정 화면입니다. 새로고침 후 다시 저장하세요."
		}
		if key := strings.TrimSpace(f.Get("gpt_key")); key != "" {
			if !strings.HasPrefix(key, "sk-") || len(key) > 1024 || strings.ContainsAny(key, " \t\r\n") {
				return "API 키 형식을 확인하세요."
			}
			c.Key = key
		}
		options := c.choices()
		c.MorningModel = f.Get("morning_model")
		c.MorningInclude = c.MorningModel != "" && f.Get("morning_include") == "1"
		c.MorningLive = c.MorningInclude && f.Get("morning_live") == "1"
		if c.MorningModel != "" && (!slices.Contains(modelPresets, c.MorningModel) || c.Key == "") {
			return "오전 검토에 사용할 등록된 모델과 키를 확인하세요."
		}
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
		if err != nil || wait < 60 || wait > 900 || (!c.internal() && !c.backup() && !c.twoStage() && c.Mode != "compare" && c.Mode != "off") {
			return "모델, 작동 방식과 대기 시간(60~900초)을 확인하세요."
		}
		if c.internal() {
			if c.Model == "muse" || c.BackupModel == "muse" || c.Model == c.BackupModel {
				return "주도 모델과 백업 모델은 서로 다른 GPT로 지정하세요."
			}
			c.CompareModels = slices.DeleteFunc(c.CompareModels, func(id string) bool { return id == c.BackupModel })
			if c.BackupModel != "" && wait > 480 {
				return "매도 검토 만료 전 백업 적용을 위해 480초 이하로 설정하세요."
			}
		}
		if c.Mode != "off" && c.Mode != "paused" && c.Key == "" {
			return "GPT 키가 필요합니다."
		}
		if f.Has("retry_count") {
			p, err := parseRetryPolicy(f)
			if err != nil {
				return err.Error()
			}
			c.Retry = &p
		}
		c.Wait = wait
		if c.Mode == "both" {
			c.Wait = max(360, c.Wait)
		}
	case "delete":
		c.MorningModel = ""
		c.Key = ""
		if c.internal() {
			c.Mode = "paused"
		} else {
			c.Mode = "off"
		}
	case "approve", "reject":
		if c.internal() {
			return s.confirmRole(c, f)
		}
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
 <div class="card-head"><h2 class="card-title">장중 주도 · 백업 · 참고 모델</h2><span class="ai-badge">%s</span></div>
 <form method="post" id="ai-settings">%s
 <div class="ai-grid">
 <label class="field">OpenAI API 키<input type="password" name="gpt_key" autocomplete="new-password" placeholder="변경할 때만 입력"></label>
 <label class="field">작동 방식<select name="gpt_mode">`, status, csrf)
	opts := [][2]string{{"internal", "내부 GPT 주도 · Muse 참고 전용"}, {"paused", "AI 판단 중지 · Muse 참고 전용"}}
	if !c.internal() {
		opts = append(opts, [2]string{c.Mode, "기존 Muse 설정 유지 (" + c.Mode + ")"})
	}
	for _, opt := range opts {
		selected := ""
		if opt[0] == c.Mode {
			selected = " selected"
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, h(opt[0]), selected, h(opt[1]))
	}
	fmt.Fprintf(&b, `</select></label>
 <label class="field">주도 모델 무응답 대기 · 백업 시 60~480 (초)<input type="number" required min="60" max="900" name="gpt_wait" value="%d"></label>
 </div>
 <div class="ai-block">
 <div class="ai-grid">
 <label class="field">주도 모델<select name="gpt_model">%s</select></label>
 <label class="field">백업 모델<select name="backup_model"><option value="">사용 안 함</option>%s</select></label>
 <label class="field" id="legacy-final">기존 Muse 검토 후 최종 판단<select name="final_model"><option value="">장중 평가 모델과 동일</option>%s</select></label>
 </div>
 <fieldset><legend>참고 모델 · Muse 고정 + GPT 최대 2개</legend><div class="ai-picks">`, c.Wait, modelOptions(ids, c.Model), modelOptions(ids, c.BackupModel), modelOptions(ids, c.FinalModel))
	for _, id := range ids {
		checked := ""
		if slices.Contains(c.CompareModels, id) {
			checked = " checked"
		}
		fmt.Fprintf(&b, `<label><input type="checkbox" name="compare_model" value="%s"%s>%s</label>`, h(id), checked, h(id))
	}
	fmt.Fprintf(&b, `</div></fieldset><label class="field">평일 오전 8시 GPT 독립 선정 · 별도 유료 웹 검색<select name="morning_model"><option value="">사용 안 함</option>%s</select></label>
 <p class="card-sub">Muse 목록 없이 국내 주식을 검색합니다. 평일 휴장일에도 비용이 발생합니다. 미편입 시에도 선정 성과를 추적합니다.</p>`, modelOptions(modelPresets, c.MorningModel))
	check := func(v bool) string {
		if v {
			return "checked"
		}
		return ""
	}
	fmt.Fprintf(&b, `<label><input type="checkbox" name="morning_include" value="1" %s> GPT 당일 종목을 엔진 후보에 편입 (모의)</label><br><label><input type="checkbox" name="morning_live" value="1" %s> 실거래에도 편입 (위 항목 필수)</label><p class="card-sub">실거래 편입 시 기존 주문 규칙이 적용됩니다. 종목과 뉴스의 정확성은 보장되지 않습니다.</p>`, check(c.MorningInclude), check(c.MorningLive))
	b.WriteString(retryFields(c.retryPolicy()))
	b.WriteString(`
 <p id="ai-count" class="card-sub" aria-live="polite">모델별로 API 요금이 발생하며 같은 모델은 회차별로 한 번만 호출합니다.</p>
 </div><div class="ai-actions"><button class="primary" name="gpt_action" value="save">GPT 설정 저장</button><span class="card-sub">저장하면 이전 신호의 GPT 의견은 백업에 사용할 수 없습니다.</span></div></form>`)
	fmt.Fprintf(&b, `<form method="post" class="ai-block ai-tools">%s
 <label class="field">연결 테스트 모델<select name="test_model">%s</select></label>
 <button name="gpt_action" value="test">저장된 키 테스트 · 유료</button>
 <div class="billing" aria-live="polite">
   <span>이번 달 조직 사용액<strong id="monthCost">—</strong></span>
   <span>기준 이후 사용액<strong id="creditUsed">—</strong></span>
   <span>추정 선불 잔액<strong id="creditLeft">—</strong></span>
   <button type="button" id="refreshCost">비용 갱신</button>
 </div>
 <button class="danger" name="gpt_action" value="delete" onclick="return confirm('GPT 키를 삭제하고 기능을 끌까요?')">키 삭제</button></form>
 <div class="ai-block">
 <div class="billing-meta" id="costStatus" role="status">조직 비용 조회 중…</div>
 <a href="https://platform.openai.com/settings/organization/billing/overview" rel="noopener noreferrer" target="_blank">OpenAI 실제 잔액 확인 ↗</a>
 <details><summary>선불 기준 잔액 설정 · 충전 후 갱신</summary>
 <p class="card-sub">해당 조직의 현재 잔액을 입력하면 이후 조직 전체 사용액을 차감해 추정합니다. 무료 크레딧, 자동 충전, 만료, 환불, 비용 집계 지연으로 실제 잔액과 다를 수 있습니다. 충전 후 다시 입력하세요.</p>
 <form class="ai-tools" id="creditForm"><label>현재 잔액 (USD)<input type="number" name="balance" step="any" required></label>
 <button type="submit">기준 잔액 저장</button></form></details></div>
 <p class="ai-note">기계적 진입을 끄세요. 내부 GPT 모드는 매수·매도·정기 검토에 적용합니다. 주도 모델의 API 오류 또는 응답 시간 초과 시에만 백업을 적용합니다. 매수 유보 시 설정한 횟수만큼 재검토합니다. 실거래 GPT 매수·매도는 새로고침 후 직접 승인하세요. 손절과 강제 청산은 유지됩니다.</p>
 <script>
 (()=>{
 const f=document.getElementById('ai-settings'), field=n=>f.elements.namedItem(n).value;
 const credit=document.getElementById('creditForm'),reload=document.getElementById('refreshCost'),costStatus=document.getElementById('costStatus');
 const usd=new Intl.NumberFormat('en-US',{style:'currency',currency:'USD',minimumFractionDigits:2,maximumFractionDigits:4});
 async function billing(save){
   if(reload.disabled)return;
   reload.disabled=credit.querySelector('button').disabled=true;
   costStatus.textContent='조직 비용 조회 중…';
   const params=new URLSearchParams({csrf:field('csrf')});
   if(save)params.set('balance',credit.elements.balance.value);
   try{
     const response=await fetch('admin?format=billing',{method:'POST',body:params,cache:'no-store'});
     const data=await response.json();
     if(!response.ok)throw Error(data.error||'비용 조회 실패');
     for(const [id,key] of [['monthCost','month'],['creditUsed','used'],['creditLeft','estimate']]){
       document.getElementById(id).textContent=data[key]==null?'—':usd.format(data[key]);
     }
     costStatus.textContent='월 집계 UTC · 조회 '+data.updated+' KST · '+(data.since?'잔액 기준 '+data.since+' KST':'실제 잔액을 한 번 입력하면 추정 잔액을 표시합니다.');
     if(save)credit.reset();
   }catch(err){
     for(const id of ['monthCost','creditUsed','creditLeft'])document.getElementById(id).textContent='—';
     costStatus.textContent=err.message;
   }finally{reload.disabled=credit.querySelector('button').disabled=false;}
 }
 credit.addEventListener('submit',event=>{event.preventDefault();billing(true);});
 reload.addEventListener('click',()=>billing(false));
 billing(false);
 function update(){
 const mode=field('gpt_mode'),main=field('gpt_model'),backup=field('backup_model')||main;
 const internal=mode==='internal',staged=mode==='both'||mode==='staged',comparison=internal||staged||mode==='compare';
 const models=new Set(comparison?[main]:[]);
 const boxes=Array.from(f.querySelectorAll('[name=compare_model]'));
 for(const box of boxes){
 box.disabled=box.value===main||(internal&&box.value===backup);
 if(box.disabled)box.checked=false;
 if(comparison&&box.checked)models.add(box.value);
 }
 if(internal||mode==='both'||mode==='backup')models.add(backup);
 const count=boxes.filter(x=>x.checked).length;
 const msg=count>2?'추가 모델을 2개까지만 선택하세요.':mode==='off'?'GPT 호출이 꺼져 있습니다.':(mode==='backup'?'Muse 무응답 시 ':'신호 발생 즉시 ')+models.size+'개 모델 호출 · 같은 모델은 한 번만 호출합니다.';
 document.getElementById('legacy-final').style.display=internal||mode==='paused'?'none':'';
 document.getElementById('retry-settings').hidden=!internal;
 document.getElementById('ai-count').textContent=mode==='paused'?'장중 GPT 호출 중지':internal?'최초 '+models.size+'개 GPT 병렬 호출 · 백업과 참고 모델, 재판단도 과금됩니다.':msg;
 f.querySelector('button').disabled=count>2;
 }
 f.addEventListener('change',update);update();
 })();
 </script>`, csrf, modelOptions(ids, c.Model))
	rows := s.comparisons()
	if c.internal() {
		b.WriteString(s.roleForms(csrf, c, rows))
	} else if p != nil {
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
	// 모델별 장중 시그널 비교와 판단 사유 메시지는 모델 백테스트 화면으로 통합했습니다.
	b.WriteString(`<p class="ai-note">모델별 장중 시그널 비교, 판단 사유, 종목·시그널 금액별 결과는 <a href="backtest">모델 백테스트</a> 화면에서 확인하세요. 이 화면에서는 GPT 설정과 실거래 승인만 다룹니다.</p>`)
	return b.String() + "</section>"
}
func (r comparison) reviews() []modelReview {
	return append([]modelReview{{Model: r.Model, opinion: r.opinion, Usage: r.Usage}}, r.Observers...)
}

func verdictLabel(v string) string {
	return map[string]string{"approve": "승인", "reject": "거절", "sell": "매도", "hold": "보유", "abstain": "유보", "pending": "분석 중", "error": "오류"}[v]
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
