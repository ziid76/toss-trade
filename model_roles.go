package main

import (
	"slices"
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

// Apply the selected model once. The engine rechecks order conditions.
func (s *store) resolveInternal(c gptSettings, p roleSignal, now int64) string {
	rows := s.comparisons()
	r := rows.find(p.id)
	usable := p.matches(r, now) && r.Revision == c.Revision && c.Mode == "internal" && c.Key != ""
	// 이미 반영한 '매도' 판단은 주문이 실제로 나갈 때까지 같은 답을 돌려줍니다.
	// 첫 틱에 주문이 실패(보유 확인 실패·거부 등)해도 매도 판단이 사라지지 않게 합니다.
	if usable && p.side == "SELL" && r.Used != "" && r.FinalDecision == "sell" {
		return "sell"
	}
	if !usable || r.Used != "" {
		return "cancel"
	}
	v := c.pick(r, now)
	action := v.Verdict
	if action == "" {
		return ""
	}
	if r.Human == "reject" {
		return "cancel"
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

// 반환: sell | hold | ""(판단 대기) | cancel(쓸 수 있는 판단이 없음).
// cancel은 모델의 '보유' 판단이 아닙니다. 호출자가 보유로 취급해 재신호를 막으면 안 됩니다.
func (s *store) internalSell(c gptSettings, p *PendingSell, now int64) string {
	return s.resolveInternal(c, sellRole(p), now)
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
