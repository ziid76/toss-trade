package main

import "time"

// 같은 신호에 대한 Muse 참고 판단 및 주모델 명령 중복 방지.
//
// 배경(2026-12-18): 승인 후에도 진입 틱이 돌기 전까지 pendingDecision이
// 그대로 조회돼 5분 장중 점검이 같은 신호를 다시 판단했고, approve 뒤에
// hold가 두 번 더 전송됐습니다. 매수 hold는 대기 신호를 소멸시키지 않으므로
// 점검 주기와 충돌합니다.
//
// 규칙:
//   - approve/reject(매수), sell/hold(매도)는 그 신호에 대한 최종 판단입니다.
//     같은 decisionId로 다시 온 명령은 기록·반영 없이 duplicate로 응답합니다.
//   - 매수 hold는 최종 판단이 아니라 재판단 대기입니다. hold 후
//     museHoldSuppressSeconds 동안은 재판단 명령을 받지 않고(5분 점검 한 번을
//     건너뜀), 그 뒤 한 번만 재판단을 허용합니다. hold가 두 번이면 그 신호는
//     만료까지 다시 판단하지 않습니다.
const museHoldSuppressSeconds = 540 // 9분: 5분 점검 1회 건너뛰고 다음 점검에서 재판단

// buyDecisionDuplicate는 이미 판단된 매수 신호에 대한 명령인지 알려줍니다.
func buyDecisionDuplicate(pd *PendingDecision, now int64) bool {
	if pd == nil || pd.MuseAction == "" {
		return false
	}
	if pd.MuseAction != "hold" {
		return true // approve/reject는 최종 판단
	}
	if pd.MuseHoldCount >= 2 {
		return true
	}
	return now < pd.MuseActionAt+museHoldSuppressSeconds
}

// markBuyDecision은 수신 즉시 판단 완료를 표시해, 진입 틱이 돌기 전에도
// state 조회에서 판단 완료로 보이게 합니다.
func markBuyDecision(pd *PendingDecision, action string, now int64) {
	if pd == nil {
		return
	}
	if action == "hold" {
		pd.MuseHoldCount++
	}
	pd.MuseAction = action
	pd.MuseActionAt = now
}

// Reconstruct old signals from recorded votes without rewriting the audit log.
// A repeated hold must not hide an earlier approval or rejection.
func priorDecision(rows []*ModelJudgment, id, model string, sell bool) (PendingDecision, *ModelJudgment) {
	var state PendingDecision
	var last *ModelJudgment
	for _, j := range rows {
		if j == nil || j.DecisionID != id || normalizeModelName(j.Model) != model {
			continue
		}
		if sell {
			if j.Action == "sell" || j.Action == "hold" {
				return PendingDecision{MuseAction: j.Action, MuseActionAt: j.ReceivedAt}, j
			}
			continue
		}
		switch j.Action {
		case "approve", "reject":
			markBuyDecision(&state, j.Action, j.ReceivedAt)
			return state, j
		case "hold":
			if !buyDecisionDuplicate(&state, j.ReceivedAt) {
				markBuyDecision(&state, j.Action, j.ReceivedAt)
				last = j
			}
		}
	}
	return state, last
}

// A view for reporting only. Preserve raw submissions for auditing.
func reportJudgments(rows []*ModelJudgment) []*ModelJudgment {
	final := map[string]*ModelJudgment{}
	for _, j := range rows {
		if j != nil && normalizeModelName(j.Model) == "muse" && j.DecisionID != "" && j.Side != "SELL" && (j.Action == "approve" || j.Action == "reject") && final[j.DecisionID] == nil {
			final[j.DecisionID] = j
		}
	}
	out := make([]*ModelJudgment, 0, len(rows))
	for _, j := range rows {
		if j == nil {
			continue
		}
		if f := final[j.DecisionID]; f != nil && j != f && normalizeModelName(j.Model) == "muse" {
			continue
		}
		out = append(out, j)
	}
	return out
}

func (s *store) museStatus(pd *PendingDecision, now int64) map[string]any {
	state, last := priorDecision(s.loadModelJudgments(), pd.ID, "muse", false)
	reason := ""
	if last != nil {
		reason = last.Reason
	}
	if pd.MuseAction != "" && (state.MuseAction == "" || state.MuseAction == "hold" && pd.MuseActionAt >= state.MuseActionAt) {
		state = *pd
	}
	if r := s.comparisons().find(pd.ID); r != nil && r.Muse != "" && r.Muse != "hold" {
		state.MuseAction, state.MuseActionAt, reason = r.Muse, r.MuseAt, r.MuseReason
	}
	info := map[string]any{"museReviewed": buyDecisionDuplicate(&state, now), "museAction": state.MuseAction, "museActionAt": indexFetchedAtJSON(state.MuseActionAt), "museReason": reason, "museHoldCount": state.MuseHoldCount}
	if state.MuseAction == "hold" {
		until := state.MuseActionAt + museHoldSuppressSeconds
		if state.MuseHoldCount >= 2 || until > pd.ExpiresAt {
			until = pd.ExpiresAt
		}
		info["museHoldUntil"] = indexFetchedAtJSON(until)
	}
	return info
}

func (s *store) museBuySummary(date string) []string {
	rows := reportJudgments(s.loadModelJudgments())
	seen := map[string]bool{}
	out := []string{}
	for i := len(rows) - 1; i >= 0 && len(out) < 5; i-- {
		j := rows[i]
		if normalizeModelName(j.Model) != "muse" || j.Side == "SELL" || seen[j.DecisionID] || j.Action == "sell" {
			continue
		}
		when := time.Unix(j.ReceivedAt, 0).In(kst)
		if when.Format("2006-01-02") != date {
			continue
		}
		seen[j.DecisionID] = true
		action := verdictLabel(j.Action)
		if j.Action == "hold" {
			action = "매수 보류"
		}
		if !j.Applied {
			action += " (참고)"
		}
		out = append(out, when.Format("15:04:05")+" · "+s.symbolLabel(j.Symbol)+" · "+action+" · "+j.Reason)
	}
	return out
}
