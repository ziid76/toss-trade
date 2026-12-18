package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Pausing or removing the key never delegates authority to an external caller.
func (c gptSettings) internal() bool { return c.Mode == "internal" || c.Mode == "paused" }

func (c gptSettings) pick(r *comparison, now int64) modelReview {
	if r == nil || c.Mode != "internal" || c.Key == "" || c.Revision == "" || r.Revision != c.Revision || r.Model != c.Model || r.Created > now {
		return modelReview{}
	}
	valid := func(v string) bool {
		return r.Side == "BUY" && (v == "approve" || v == "reject") || r.Side == "SELL" && (v == "sell" || v == "hold")
	}
	first := r.reviews()[0]
	// A deliberate abstention remains a valid response even after the wait window.
	if first.Verdict == "abstain" || (first.Verdict == "error" && (first.Reason == "시세 데이터 오류" || first.Reason == "설정 변경으로 취소")) {
		return modelReview{}
	}
	deadline := r.Created + int64(c.Wait)
	if n := len(r.Rounds); n > 1 {
		deadline = r.Rounds[n-1].At + int64(c.Wait)
	}
	if valid(first.Verdict) && (first.Verdict == "reject" || first.Verdict == "hold" || r.PrimaryAt == 0 || r.PrimaryAt <= deadline || c.BackupModel == "") {
		return first
	}
	if c.BackupModel == "" || c.BackupModel != r.BackupModel || c.BackupModel == c.Model {
		return modelReview{}
	}
	timedOut := now >= deadline && (first.Verdict == "pending" || valid(first.Verdict) && r.PrimaryAt > deadline)
	if first.Verdict != "error" && !timedOut {
		return modelReview{}
	}
	for _, v := range r.Observers {
		if v.Model == c.BackupModel && valid(v.Verdict) {
			return v
		}
	}
	return modelReview{}
}

type roleSignal struct {
	id, symbol, side, mode string
	created, expires, qty  int64
}

func buyRole(p *PendingDecision) roleSignal {
	return roleSignal{p.ID, p.Symbol, "BUY", p.Mode, p.CreatedAt, p.ExpiresAt, p.QtyEst}
}
func sellRole(p *PendingSell) roleSignal {
	return roleSignal{p.ID, p.Symbol, "SELL", p.Mode, p.CreatedAt, p.ExpiresAt, p.Qty}
}
func (p roleSignal) matches(r *comparison, now int64) bool {
	return r != nil && r.ID == p.id && r.Side == p.side && r.Symbol == p.symbol && r.Mode == p.mode && r.Created == p.created && r.QtyEst == p.qty && p.qty > 0 && now >= p.created && now < p.expires && (p.mode == "live" || p.mode == "paper")
}

// Resolve one decision under store.mu. The administrator's consent is bound
// to a specific signal, revision and model; reference votes never participate.
func (s *store) resolveInternal(c gptSettings, p roleSignal, now int64) string {
	rows := s.comparisons()
	r := rows.find(p.id)
	if !p.matches(r, now) || r.Revision != c.Revision || c.Mode != "internal" || c.Key == "" || r.Used != "" {
		return "cancel"
	}
	v := c.pick(r, now)
	action := v.Verdict
	if action == "" {
		return ""
	}
	if p.mode == "live" && (action == "approve" || action == "sell") {
		if r.Leader != v.Model || r.Human == "" {
			return ""
		}
		if r.Human == "reject" {
			if p.side == "SELL" {
				action = "hold"
			} else {
				action = "reject"
			}
		} else if r.Human != "approve" {
			return ""
		}
	}
	r.Leader = v.Model
	r.Used = v.Model + " · " + action
	r.FinalDecision = action
	if !s.saveComparisons(rows) {
		return "cancel"
	}
	s.updateSignalResult(p.id, action, 0, false)
	judgments := s.loadModelJudgments()
	for _, j := range judgments {
		if j.DecisionID == p.id && j.Side == p.side && j.Model == v.Model && j.Action == action {
			j.Applied = true
			break
		}
	}
	s.saveModelJudgments(judgments)
	s.engineLog("모델 판단 반영 " + p.symbol + " " + p.side + " · " + r.Used)
	return action
}
func (s *store) internalBuy(c gptSettings, p *PendingDecision, now int64) string {
	if p.ReviewRevision != c.Revision {
		return "cancel"
	}
	return s.resolveInternal(c, buyRole(p), now)
}
func (s *store) internalSell(c gptSettings, p *PendingSell, now int64) string {
	action := s.resolveInternal(c, sellRole(p), now)
	if action == "cancel" {
		return "hold"
	}
	return action
}

func liveReviews(st *State) []roleSignal {
	var list []roleSignal
	for _, p := range st.Rechecks {
		if p != nil && p.Mode == "live" {
			list = append(list, buyRole(p))
		}
	}
	if p := st.PendingDecision; p != nil && p.Mode == "live" {
		list = append(list, buyRole(p))
	}
	for _, p := range st.sells() {
		if p.Mode != "live" || mechanicalSellReason(p.Reason) {
			continue
		}
		if pos := st.findPosition(p.Symbol); pos != nil && pos.Mode == p.Mode && pos.Qty >= p.Qty && pos.EntryTime <= p.CreatedAt {
			list = append(list, sellRole(p))
		}
	}
	return list
}
func (c gptSettings) reviewable(p roleSignal, r *comparison, now int64) modelReview {
	if !p.matches(r, now) || r.Human != "" || r.Used != "" || r.FinalDecision != "" {
		return modelReview{}
	}
	v := c.pick(r, now)
	if v.Verdict == "sell" || v.Verdict == "approve" {
		return v
	}
	return modelReview{}
}
func (s *store) confirmRole(c gptSettings, f url.Values) string {
	cfg := s.loadConfig()
	if cfg == nil || !cfg.settings().RequireMuse || cfg.settings().Mode != "live" {
		return "실거래 검토가 비활성 상태입니다."
	}
	rows := s.comparisons()
	for _, p := range liveReviews(s.loadState()) {
		if p.id != f.Get("signal") {
			continue
		}
		r := rows.find(p.id)
		v := c.reviewable(p, r, time.Now().Unix())
		if v.Model == "" || v.Model != f.Get("leader") || f.Get("revision") != c.Revision {
			break
		}
		r.Human = f.Get("gpt_action")
		r.Leader = v.Model
		if !s.saveComparisons(rows) {
			return "승인 저장 실패"
		}
		return "관리자 판단 저장 완료 · 다음 엔진 실행 시 유효 조건을 확인합니다."
	}
	return "검토가 만료되었거나 모델 또는 신호가 변경됐습니다."
}
func (s *store) roleForms(csrf string, c gptSettings, rows comparisons) string {
	var b strings.Builder
	for _, p := range liveReviews(s.loadState()) {
		r := rows.find(p.id)
		v := c.reviewable(p, r, time.Now().Unix())
		if v.Model == "" {
			continue
		}
		action := "매수"
		if n := len(r.Rounds); n > 1 {
			action = fmt.Sprintf("매수 %d차 (판단가 %s원)", n, fmtNum(r.Rounds[n-1].Price))
		}
		if p.side == "SELL" {
			action = "매도"
		}
		fmt.Fprintf(&b, `<form method="post" class="warn">%s<input type="hidden" name="signal" value="%s"><input type="hidden" name="leader" value="%s"><input type="hidden" name="revision" value="%s"><strong>실거래 %s · %s · %s</strong><p>신호가 %s원 · 예상 %d주 · %s까지</p><p>%s</p><button name="gpt_action" value="approve" onclick="return confirm('실거래 %s를 승인할까요?')">%s 승인</button> <button name="gpt_action" value="reject">거절</button></form>`, csrf, h(p.id), h(v.Model), h(c.Revision), action, h(s.symbolLabel(p.symbol)), h(v.Model), fmtNum(r.SignalPrice), p.qty, time.Unix(p.expires, 0).In(kst).Format("15:04:05"), h(v.Reason), action, action)
	}
	return b.String()
}

func (s *store) changePrimary(model string, admin bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.gptSettings()
	if !admin && (c.internal() || c.Key != "") {
		return "주도 모델 변경은 관리자 로그인 후 가능합니다."
	}
	if c.internal() || c.Key != "" {
		if c.Key == "" {
			return "관리자에서 GPT 키를 먼저 저장하세요."
		}
		if model == "gpt" {
			model = c.Model
		}
		if !slices.Contains(c.choices(), model) || model == "muse" {
			return "관리자에 등록된 GPT 모델을 선택하세요. Muse는 참고 전용입니다."
		}
		if c.BackupModel == model {
			c.BackupModel = c.Model
		}
		if c.BackupModel == model {
			c.BackupModel = ""
		}
		if c.BackupModel != "" && c.Wait > 480 {
			return "관리자에서 백업 대기 시간을 480초 이하로 먼저 설정하세요."
		}
		c.CompareModels = slices.DeleteFunc(c.CompareModels, func(id string) bool { return id == model || id == c.BackupModel })
		c.Model = model
		c.Mode = "internal"
		c.Revision = randomHex(12)
		if writeJSONAtomic(s.path("gpt.json"), c) != nil {
			return "주도 모델 저장 실패"
		}
		return "GPT 주도 모델 변경 완료 · " + model
	}
	cfg := s.loadConfig()
	if cfg == nil {
		return "거래 설정을 찾지 못했습니다."
	}
	set := cfg.settings()
	set.PrimaryModel = model
	cfg.Trading = set
	cfg.TradingSet = true
	if s.saveConfig(cfg) != nil {
		return "저장 실패"
	}
	return "외부 모델 설정 저장 · 내부 판단은 관리자에서 GPT 키와 역할을 설정하세요."
}
