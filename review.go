package main

import "time"

func (s *store) signalProgress(p *PendingDecision) string {
	// GPT 모델들이 1차 판단을 기록하고, 최종 결정은 Muse(주모델) 검토가 내립니다.
	r := s.comparisons().find(p.ID)
	if c := s.gptSettings(); c.internal() {
		if r != nil && p.Mode == "live" && r.Human == "" && c.pick(r, time.Now().Unix()).Verdict == "approve" {
			return "GPT 매수 의견 · 관리자 승인 대기"
		}
		return "GPT 주도 모델 판단 대기"
	}
	if r == nil {
		return "GPT 1차 판단·Muse 검토 대기"
	}
	if r.Muse == "" {
		return "GPT 1차 판단 완료·Muse 검토 대기"
	}
	if r.Muse != "approve" {
		return "진입 보류"
	}
	return "주문 조건 재검증 대기"
}

// A nonzero deadline belongs to an existing signal, never a new scan.
func entryWindow(now time.Time, deadline int64) bool {
	hm := now.In(kst).Format("15:04")
	if hm < entryStart || hm >= forceCloseTime {
		return false
	}
	if deadline == 0 {
		return hm <= entryEnd
	}
	return now.Unix() < deadline
}

func validSignal(p *PendingDecision, now time.Time) bool {
	if p == nil || p.CreatedAt > now.Unix() || p.ExpiresAt <= 0 {
		return false
	}
	created := time.Unix(p.CreatedAt, 0).In(kst)
	return created.Format("2006-01-02") == now.In(kst).Format("2006-01-02") && entryWindow(created, 0) && entryWindow(now, min(p.ExpiresAt, p.CreatedAt+decisionWaitSeconds))
}

func (c gptSettings) twoStage() bool { return c.Mode == "staged" || c.Mode == "both" }
func (c gptSettings) finalModel() string {
	if c.FinalModel != "" {
		return c.FinalModel
	}
	return c.Model
}

func (c gptSettings) matches(p *PendingDecision, r *comparison) bool {
	return p != nil && p.TwoStage && c.Key != "" && r != nil && p.ReviewRevision == c.Revision && r.Revision == c.Revision && r.ID == p.ID && r.Symbol == p.Symbol && r.Mode == p.Mode
}

// Caller holds store.mu. Muse delivery and the last initial response can arrive in either order.
func (s *store) receiveReview(p PendingDecision, d DecisionData) bool {
	rows := s.comparisons()
	r := rows.find(p.ID)
	if !s.gptSettings().matches(&p, r) || d.DecisionID != p.ID || (d.Action != "approve" && d.Action != "reject") || r.Used != "" {
		return false
	}
	if r.Muse != "" {
		return r.Muse == d.Action
	}
	r.Muse, r.MuseReason, r.MuseAt = d.Action, d.Reason, d.ReceivedAt
	r.FinalDecision = d.Action
	if !s.saveComparisons(rows) {
		return false
	}
	s.syncJudgmentsFromComparison(r)
	s.updateSignalResult(p.ID, d.Action, 0, false)
	// GPT 최종 검토는 성과 기록용으로만 병행합니다(결정을 막지 않음).
	s.triggerFinal(p)
	return true
}

func (s *store) triggerFinal(p PendingDecision) {
	c := s.gptSettings()
	rows := s.comparisons()
	r := rows.find(p.ID)
	now := time.Now().Unix()
	if !c.matches(&p, r) || r.Muse == "" || r.Final != nil || r.Used != "" || now >= p.ExpiresAt {
		return
	}
	ok := false
	for _, v := range r.reviews() {
		if v.Verdict == "pending" && now-p.CreatedAt < 90 {
			return
		}
		if v.Verdict == "approve" || v.Verdict == "reject" || v.Verdict == "abstain" {
			ok = true
		}
	}
	r.Final = &modelReview{Model: r.FinalModel, opinion: opinion{"pending", "최종 검토 중"}}
	if !ok {
		r.Final.opinion = opinion{"error", "유효한 1차 평가 없음"}
		s.saveComparisons(rows)
		return
	}
	r.FinalStarted = now
	if !s.saveComparisons(rows) {
		return
	}
	c.Model = r.FinalModel
	p.Indicators = s.latestIndicators(p.Symbol, now)
	client := gptHTTP
	go func(snapshot comparison) {
		verdict, usage := requestOpinion(client, c, p, &snapshot)
		stamp := s.stamp(c.Model+"(최종)", p.Symbol)
		s.mu.Lock()
		defer s.mu.Unlock()
		history := s.comparisons()
		row := history.find(p.ID)
		if row == nil || row.Revision != c.Revision || row.Final == nil || row.Final.Verdict != "pending" {
			return
		}
		row.FinalAt = time.Now().Unix()
		if s.gptSettings().Revision != c.Revision || row.FinalAt >= p.ExpiresAt {
			verdict = opinion{"error", "만료 또는 설정 변경"}
		}
		row.Final.opinion, row.Final.Usage = verdict, usage
		if s.saveComparisons(history) {
			s.syncJudgmentsFromComparison(row, stamp)
		}
	}(*r)
}

func (c gptSettings) manualFinal(p *PendingDecision, r *comparison, now int64) bool {
	return c.matches(p, r) && p.Mode == "live" && now < p.ExpiresAt && r.Used == "" && r.Muse == "approve" && r.Final != nil && r.Final.Verdict == "approve"
}

// 매수 최종 결정은 Muse(주모델) 검토 결과입니다. GPT 1차·최종 판단은
// 기록과 비교용이며 결정을 막지 않습니다. Muse 판단이 없으면 기존 백업
// 모드 규칙(설정 시)만 적용되고, 그 외에는 만료까지 대기합니다.
func (s *store) reviewAction(p *PendingDecision, now int64) string {
	c := s.gptSettings()
	if c.internal() {
		return s.internalBuy(c, p, now)
	}
	rows := s.comparisons()
	r := rows.find(p.ID)
	if r == nil || r.ID != p.ID || r.Symbol != p.Symbol || now >= p.ExpiresAt || r.Used != "" {
		if r != nil && r.Used != "" {
			return "cancel"
		}
		if now >= p.ExpiresAt {
			return "cancel"
		}
		// GPT 기록이 아직 없어도 Muse 판단 경로는 막지 않습니다.
		return s.backupAction(p, now)
	}
	if r.Muse == "" {
		return s.backupAction(p, now)
	}
	action := "reject"
	if r.Muse == "approve" && (p.Mode == "paper" || p.Mode == "live") {
		action = "approve"
	}
	r.Used = "주모델 " + verdictLabel(action)
	r.FinalDecision = action
	if !s.saveComparisons(rows) {
		return "cancel"
	}
	s.syncJudgmentsFromComparison(r)
	s.updateSignalResult(p.ID, action, 0, false)
	_ = c
	return action
}
