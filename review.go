package main

import "time"

func (s *store) signalProgress(p *PendingDecision) string {
	if !p.TwoStage {
		return "Muse 판단 대기"
	}
	r := s.comparisons().find(p.ID)
	if r == nil {
		return "1차 기록 확인 중"
	}
	if r.Muse == "" {
		return "Muse 검토 대기"
	}
	if r.Final == nil || r.Final.Verdict == "pending" {
		return "GPT 최종 검토 중"
	}
	if r.Muse != "approve" || r.Final.Verdict != "approve" {
		return "진입 보류"
	}
	if p.Mode == "live" && r.Human != "approve" {
		return "관리자 승인 대기"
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
	return p != nil && p.TwoStage && c.twoStage() && c.Key != "" && r != nil && p.ReviewRevision == c.Revision && r.Revision == c.Revision && r.ID == p.ID && r.Symbol == p.Symbol && r.Mode == p.Mode && r.FinalModel == c.finalModel()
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
	// A prior manual backup approval never authorizes the final review.
	r.Human = ""
	if !s.saveComparisons(rows) {
		return false
	}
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
	client := gptHTTP
	go func(snapshot comparison) {
		verdict, usage := requestOpinion(client, c, p, &snapshot)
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
		s.saveComparisons(history)
	}(*r)
}

func (c gptSettings) manualFinal(p *PendingDecision, r *comparison, now int64) bool {
	return c.matches(p, r) && p.Mode == "live" && now < p.ExpiresAt && r.Used == "" && r.Muse == "approve" && r.Final != nil && r.Final.Verdict == "approve"
}

// Resolve only a recorded decision. A model response cannot place an order.
func (s *store) reviewAction(p *PendingDecision, now int64) string {
	c := s.gptSettings()
	rows := s.comparisons()
	r := rows.find(p.ID)
	if !c.matches(p, r) || now >= p.ExpiresAt || r.Used != "" {
		return "cancel"
	}
	if r.Muse == "" {
		return s.backupAction(p, now)
	}
	if r.Final == nil {
		s.triggerFinal(*p)
		return ""
	}
	if r.Final.Verdict == "pending" {
		if now-r.FinalStarted < 90 {
			return ""
		}
		r.Final.opinion = opinion{"error", "최종 응답 시간 초과"}
	}
	action := "reject"
	if r.Muse == "approve" && r.Final.Verdict == "approve" {
		if p.Mode == "live" && r.Human != "approve" {
			return ""
		}
		if p.Mode == "paper" || p.Mode == "live" {
			action = "approve"
		}
	}
	r.Used = "최종 " + verdictLabel(action)
	if !s.saveComparisons(rows) {
		return "cancel"
	}
	return action
}
