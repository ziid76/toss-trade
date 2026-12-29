package main

// 매도 신호 판단 흐름과 모델별 판단 기록 통합.
//
// 흐름: 매도 신호(트레일링 활성화 익절 검토·트레일링·익절·부분 익절) 발생 → GPT 모델들이 추가 보유/매도를
// 1차 판단 → Muse(주모델)가 5분 점검에서 검토해 sell/hold 결정 → 그 결과대로 매도.
// 본전 손절은 GPT 연장 설정을 따릅니다. 일반 손절·15:15 강제 청산·전일 청산은 판단 대기를 거치지 않고 기계적으로
// 실행되며, GPT 판단은 기록용으로만 병행 호출됩니다.
// GPT 호출이 실패·지연돼도 Muse 판단 경로와 기계적 안전 규칙은 막히지 않습니다.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Muse 매도 검토 대기 시간. 기한 내 검토가 없으면 트레일링 등 매도 신호를
// 기계적으로 실행해 이익 보호가 늦어지지 않게 합니다.
const sellReviewWaitSeconds = 600

// 모델 판단을 model_judgments.json에 upsert합니다. 같은 시그널·모델·구분의
// 기록은 최신 판단으로 갱신해 모델별 성과 트래킹에 사용합니다.
// 호출자는 store.mu를 보유해야 합니다.
type judgmentStamp struct {
	model   string
	at      int64
	metrics *Indicators
}

func (s *store) stamp(model, symbol string) judgmentStamp {
	at := time.Now().Unix()
	return judgmentStamp{model, at, s.latestIndicators(symbol, at)}
}
func (s *store) upsertModelJudgment(decisionID, model, action, reason, symbol, side string, signalPrice float64, qty int64, applied bool, stamps ...judgmentStamp) {
	if decisionID == "" || model == "" || action == "" {
		return
	}
	rows := s.loadModelJudgments()
	for _, r := range rows {
		if r.DecisionID == decisionID && r.Model == model && r.Side == side {
			if side == "BUY" && model == "muse" && r.Action == "hold" && action != "hold" {
				continue
			}
			if r.Action == "abstain" && len(stamps) > 0 && stamps[0].model == model {
				r.ReceivedAt, r.Indicators = stamps[0].at, stamps[0].metrics
			}
			r.Action, r.Reason, r.Symbol = action, reason, symbol
			r.SignalPrice, r.Qty, r.Applied = signalPrice, qty, r.Applied || applied
			s.saveModelJudgments(rows)
			return
		}
	}
	point := s.stamp(model, symbol)
	if len(stamps) > 0 && stamps[0].model == model {
		point = stamps[0]
	}
	rows = append(rows, &ModelJudgment{
		Indicators:  point.metrics,
		ID:          "mj" + time.Now().In(kst).Format("060102150405") + randomHex(3),
		DecisionID:  decisionID,
		Model:       model,
		Action:      action,
		Reason:      reason,
		Symbol:      symbol,
		Applied:     applied,
		ReceivedAt:  point.at,
		Side:        side,
		SignalPrice: signalPrice,
		Qty:         qty,
	})
	s.saveModelJudgments(rows)
}

// comparison 행의 모든 모델 판단(GPT 1차·최종·Muse)을 판단 기록에 반영합니다.
func (s *store) syncJudgmentsFromComparison(r *comparison, stamps ...judgmentStamp) {
	if r == nil {
		return
	}
	side := r.Side
	if side == "" {
		side = "BUY"
	}
	for _, v := range r.reviews() {
		if v.Verdict == "pending" || v.Verdict == "error" || v.Verdict == "" {
			continue
		}
		s.upsertModelJudgment(r.ID, v.Model, v.Verdict, v.Reason, r.Symbol, side, r.SignalPrice, r.QtyEst, false, stamps...)
	}
	if r.Final != nil && r.Final.Verdict != "pending" && r.Final.Verdict != "error" && r.Final.Verdict != "" {
		s.upsertModelJudgment(r.ID, r.Final.Model+"(최종)", r.Final.Verdict, r.Final.Reason, r.Symbol, side, r.SignalPrice, r.QtyEst, false, stamps...)
	}
	if r.Muse != "" {
		s.upsertModelJudgment(r.ID, "muse", r.Muse, r.MuseReason, r.Symbol, side, r.SignalPrice, r.QtyEst, true)
	}
}

// 시그널 기록의 최종 결정·실현손익을 갱신합니다.
func (s *store) updateSignalResult(id, finalDecision string, pnl float64, hasResult bool) {
	if id == "" {
		return
	}
	signals := s.loadSignals()
	changed := false
	for _, sig := range signals {
		if sig.ID != id {
			continue
		}
		if finalDecision != "" {
			if sig.Side == "SELL" && finalDecision == "hold" && sig.Follow == nil {
				sig.Follow = &followUp{At: time.Now().Unix()}
			}
			if sig.FinalDecision != finalDecision {
				sig.DecisionAt = time.Now().Unix()
			}
			sig.FinalDecision = finalDecision
			changed = true
		}
		if hasResult {
			sig.ResultPnL += pnl
			sig.HasResult = true
			changed = true
		}
	}
	if changed {
		s.saveSignals(signals)
	}
	rows := s.comparisons()
	if r := rows.find(id); r != nil {
		if finalDecision != "" {
			r.FinalDecision = finalDecision
		}
		if hasResult {
			r.ResultPnL += pnl
			r.HasResult = true
			if r.SignalPrice > 0 && r.QtyEst > 0 {
				r.ResultRate = r.ResultPnL / (r.SignalPrice * float64(r.QtyEst))
			}
		}
		s.saveComparisons(rows)
	}
}

// GPT 모델에 매도 여부(추가 보유/매도)를 묻습니다. verdict: sell | hold | abstain.
func requestSellOpinion(client *http.Client, c gptSettings, ps PendingSell) (opinion, *tokenUsage) {
	fail := opinion{"error", "응답 검증 실패"}
	if ps.Price <= 0 || ps.EntryPrice <= 0 {
		return opinion{"error", "시세 데이터 오류"}, nil
	}
	values := map[string]any{
		"reason":        ps.Reason,
		"return_pct":    pctString(ps.Price/ps.EntryPrice - 1),
		"from_high_pct": pctString(ps.Price/math.Max(ps.HighPrice, ps.Price) - 1),
	}
	if ps.Reason == beReason || ps.Reason == periodicReason || ps.Reason == shadowReason || ps.Reason == trailingActivationReason {
		values["holding_context"] = ps.Detail
	}
	if ps.Indicators != nil {
		ratios := map[string]string{}
		ps.Indicators.addRatios(ratios)
		values["indicators"] = ratios
		// 지표는 직전 완성 분봉 기준이라 급변 직후에는 현재가와 어긋납니다(trailing_split.go).
		if gap, ok := barGap(ps.Indicators, ps.Price); ok {
			values["price_vs_bar_close_pct"] = pctString(gap)
		}
		if note := staleBarNote(ps.Indicators, ps.Price); note != "" {
			values["indicator_note"] = note
		}
	}
	input, err := json.Marshal(values)
	if err != nil {
		return fail, nil
	}
	schema := json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string","enum":["sell","hold","abstain"]},"reason":{"type":"string"}},"required":["verdict","reason"],"additionalProperties":false}`)
	payload := map[string]any{
		"model": c.Model, "store": false, "max_output_tokens": 400,
		"instructions": "보유 종목 매도 신호 검토. 수익률·최고가 대비 하락폭·매도 사유를 평가하라. 모든 수치는 표기된 % 단위 그대로다. 예를 들어 +2.92%는 2.92%이며 29.2%가 아니다. 사유가 트레일링 활성화 익절 검토이면 지금 익절할지 트레일링으로 추가 상승을 노릴지 판단하라. 이익 보호가 우선이면 sell, 추가 상승 근거가 충분하면 hold, 근거 부족이면 abstain. 누락값은 추측하지 않는다. 이유는 한국어 한 문장.",
		"input":        string(input), "text": map[string]any{"format": map[string]any{"name": "sell_review", "type": "json_schema", "strict": true, "schema": schema}},
	}
	if ps.Reason == trailingActivationReason {
		payload["instructions"] = trailingReviewInstructions
	}
	if ps.Reason == periodicReason {
		payload["instructions"] = "정기 보유 검토. 보유 시간, 현재 수익률, 고점 대비 하락, 단기 방향과 고저폭으로 손실 확대 위험과 자금이 묶이는 비용을 평가한다. 흐름 악화로 청산 근거가 충분하면 sell, 상승 지속 또는 비용 대비 보유가 유리하면 hold, 근거 부족은 abstain. 시간만으로 매도하지 말고 대체 기회나 거래 비용을 추측하지 않는다. 수치는 표시된 % 그대로 해석한다. 이유는 한국어 한 문장."
	}
	if ps.Reason == beReason {
		payload["instructions"] = "본전 손절의 추가 관찰 여부를 판단하세요. 단기 반등 근거가 충분할 때만 hold, 즉시 청산은 sell, 불확실하면 abstain입니다. 제공된 현재 수익률과 하한, 남은 시간을 고려하고 누락된 수치는 추측하지 마세요. 이유는 한국어 한 문장으로 작성하세요."
	}
	if ps.Reason == shadowReason {
		payload["instructions"] = "수익 보호 모의 검토. 기본 hold. 일시적 눌림은 보유하고 단기 상승 근거가 여러 지표에서 무너지고 비용 차감 후 이익 보호가 유리할 때만 sell. 추가 관찰은 abstain. 누락된 정보는 추측하지 말고 이유는 한국어 한 문장."
	}
	switch c.Model {
	case "gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol":
		payload["reasoning"] = map[string]string{"effort": "low"}
		payload["max_output_tokens"] = 1024
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fail, nil
	}
	req, err := http.NewRequest("POST", "https://api.openai.com/v1/responses", bytes.NewReader(body))
	if err != nil {
		return fail, nil
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return opinion{"error", "연결 실패 또는 시간 초과"}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return opinion{"error", fmt.Sprintf("HTTP %d", resp.StatusCode)}, nil
	}
	var out struct {
		Usage  *tokenUsage
		Status string
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(data, &out) != nil || out.Status != "completed" {
		return fail, out.Usage
	}
	var result opinion
	for _, item := range out.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || len(item.Content) != 1 || item.Content[0].Type != "output_text" || result.Verdict != "" {
			return fail, out.Usage
		}
		if json.Unmarshal([]byte(item.Content[0].Text), &result) != nil {
			return fail, out.Usage
		}
	}
	if strings.TrimSpace(result.Reason) == "" || (result.Verdict != "sell" && result.Verdict != "hold" && result.Verdict != "abstain") {
		return fail, out.Usage
	}
	result.Reason = truncateRunes(result.Reason, 250)
	return result, out.Usage
}

// 트레일링 익절 검토 지침. 기준선이 이미 이익을 지키고 있어 보유가 기본이며,
// '이익 확정'이나 '추가 상승 근거 부족'만으로는 매도하지 않게 합니다(2026-12-22 마크로젠).
const trailingReviewInstructions = "트레일링 익절 검토. 기본은 hold다. holding_context의 매도 기준선이 이미 최소 이익(확보 수익률)을 지키고 있어 보유를 이어가도 하락 위험은 제한되고, 기준선에 닿으면 자동 매도된다. sell은 고점 대비 의미 있는 되밀림, 거래량을 동반한 반락, 시장 지수 급락 같은 구체적 반전 근거가 둘 이상 확인될 때만 판단한다. '이익 확정이 낫다'나 '추가 상승 근거 부족'은 sell 근거가 아니며 그럴 때는 hold다. indicator_note가 있으면 지표는 급변 이전 분봉 기준이므로 그 지표의 약세나 낮은 거래량을 반전 근거로 쓰지 않는다. sell이면 holding_context에 적힌 수량만 매도되고 나머지는 기준선으로 계속 따라간다. 판단이 어려우면 abstain. 모든 수치는 표기된 % 단위 그대로다. 이유는 한국어 한 문장."

// 매도 신호에 대해 GPT 모델들의 1차 판단을 시작합니다. 호출자는 store.mu 보유.
// GPT 설정이 꺼져 있거나 키가 없으면 아무것도 하지 않으며, Muse 판단만으로 진행됩니다.
func (s *store) startSellReview(ps PendingSell) { s.startExitReview(ps, nil) }
func (s *store) startExitReview(ps PendingSell, trial *beTrial) {
	c := s.gptSettings()
	if c.Key == "" {
		return
	}
	models := c.reviewModels()
	if len(models) == 0 {
		return
	}
	rows := s.comparisons()
	if rows.find(ps.ID) != nil {
		return
	}
	pending := opinion{"pending", "분석 중"}
	entry := comparison{
		ID: ps.ID, Symbol: ps.Symbol, Name: ps.Name, QtyEst: ps.Qty,
		SignalPrice: ps.Price, Created: ps.CreatedAt, Mode: ps.Mode,
		Model: models[0], Revision: c.Revision, Side: "SELL",
		EntryPrice: ps.EntryPrice, opinion: pending,
	}
	for _, id := range models[1:] {
		entry.Observers = append(entry.Observers, modelReview{Model: id, opinion: pending})
	}
	if c.internal() {
		entry.BackupModel = c.BackupModel
	}
	rows = append(rows, entry)
	if !s.saveComparisons(rows) {
		return
	}
	for _, id := range models {
		request := c
		request.Model = id
		if trial != nil && trial.Applied && id == trial.Model {
			continue
		}
		go s.runSellReview(gptHTTP, request, ps)
	}
	if trial != nil && trial.Applied {
		// This call already holds store.mu. Do not wait for a goroutine taking it.
		remaining := time.Until(time.Unix(trial.Start, 0).Add(beTimeout))
		if remaining <= 0 {
			s.saveExitReview(c, ps, opinion{"error", "본전 손절 응답 기한 초과"}, nil, s.stamp(c.Model, ps.Symbol))
			return
		}
		client := &http.Client{Transport: gptHTTP.Transport, CheckRedirect: gptHTTP.CheckRedirect, Timeout: min(beTimeout, remaining)}
		result, usage := requestSellOpinion(client, c, ps)
		stamp := s.stamp(c.Model, ps.Symbol)
		if stamp.at > trial.Start+int64(beTimeout/time.Second) {
			result = opinion{"error", "본전 손절 응답 기한 초과"}
		}
		s.saveExitReview(c, ps, result, usage, stamp)
	}
}

func (s *store) runSellReview(client *http.Client, c gptSettings, ps PendingSell) {
	result, usage := requestSellOpinion(client, c, ps)
	stamp := s.stamp(c.Model, ps.Symbol)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveExitReview(c, ps, result, usage, stamp)
}
func (s *store) saveExitReview(c gptSettings, ps PendingSell, result opinion, usage *tokenUsage, stamp judgmentStamp) {
	rows := s.comparisons()
	row := rows.find(ps.ID)
	if row == nil || row.Revision != c.Revision {
		return
	}
	if s.gptSettings().Revision != c.Revision {
		result = opinion{"error", "설정 변경으로 취소"}
	}
	if row.Model == c.Model {
		row.PrimaryAt = stamp.at
		row.opinion = result
		row.Usage = usage
	} else {
		for i := range row.Observers {
			if row.Observers[i].Model == c.Model {
				row.Observers[i].opinion = result
				row.Observers[i].Usage = usage
				break
			}
		}
	}
	if s.saveComparisons(rows) {
		s.syncJudgmentsFromComparison(row, stamp)
		if result.Verdict == "sell" || result.Verdict == "hold" {
			s.engineLog(fmt.Sprintf("GPT 매도 1차 판단(%s): %s %s - %s", c.Model, s.symbolLabel(ps.Symbol), result.Verdict, result.Reason))
		}
	}
}

// 매도 신호의 GPT 1차 판단 목록(상태 조회·Muse 검토용).
func (s *store) sellOpinions(id string) []map[string]any {
	r := s.comparisons().find(id)
	if r == nil {
		return nil
	}
	out := []map[string]any{}
	for _, v := range r.reviews() {
		out = append(out, map[string]any{"model": v.Model, "verdict": v.Verdict, "reason": v.Reason})
	}
	return out
}

// 기계적 매도(판단 대기 없음)인지 여부. 손절·강제 청산은 Muse 검토를 기다리지 않습니다.
func mechanicalSellReason(reason string) bool {
	switch reason {
	case "손절", "본전 손절", "수동 강제 청산", "전일 포지션 청산", "장 마감 전 강제 청산", lossLimitReason, trailingRestReason, trailingSplitReason:
		return true
	}
	return false
}

// 매도 신호를 기록하고 GPT 1차 판단을 시작합니다(중복 방지).
func (e *engine) recordSellSignal(st *State, pos *Position, price float64, qty int64, reason, detail, finalDecision string, nowUnix int64) string {
	return e.recordExit(st, pos, price, qty, reason, detail, finalDecision, nowUnix, nil)
}
func (e *engine) recordExit(st *State, pos *Position, price float64, qty int64, reason, detail, finalDecision string, nowUnix int64, trial *beTrial) string {
	today := time.Unix(nowUnix, 0).In(kst).Format("2006-01-02")
	id := "sell" + time.Unix(nowUnix, 0).In(kst).Format("060102150405") + randomHex(3)
	metrics := e.store.latestIndicators(pos.Symbol, time.Now().Unix())
	names := e.store.candidateNames()
	e.recordSignal(&SignalRecord{BE: trial,
		Reason:     strings.TrimSpace(reason + " " + detail),
		Indicators: metrics, EntryID: pos.SignalID, Mode: pos.Mode,
		ID: id, Date: today, Symbol: pos.Symbol, Name: names[pos.Symbol],
		Side: "SELL", SignalPrice: price, CreatedAt: nowUnix,
		Outcome: "PENDING", QtyEst: qty, FinalDecision: finalDecision,
	})
	ps := PendingSell{
		Indicators: metrics,
		ID:         id, Symbol: pos.Symbol, Name: names[pos.Symbol], Price: price,
		EntryPrice: pos.EntryPrice, HighPrice: pos.HighPrice, Qty: qty,
		Reason: reason, Detail: detail, Mode: pos.Mode,
		CreatedAt: nowUnix, ExpiresAt: nowUnix + sellReviewWaitSeconds,
	}
	if trial != nil {
		ps.Detail += fmt.Sprintf(" · 관찰 하한 %.2f원, 최대 %d초", trial.Floor, trial.Until-trial.Start)
	}
	if reason != beReason || pos.BEHold == nil {
		e.store.startExitReview(ps, trial)
	}
	e.log(fmt.Sprintf("매도 신호: %s %s %d주 @ %s원 (진입가 %s원, 최고가 %s원)",
		reason, e.label(pos.Symbol), qty, fmtNum(price), fmtNum(pos.EntryPrice), fmtNum(pos.HighPrice)))
	return id
}

// 매도 실행 여부를 판단합니다. true면 이번 틱에 매도 주문을 진행합니다.
// 내부 GPT 모드에서도 기한 내 유효한 매도 판단이 없으면 익절·부분 익절·트레일링 매도는
// 기계적으로 실행합니다(정기 보유 검토는 periodic.go에서 보유 유지).
func (e *engine) gateSell(st *State, pos *Position, price float64, qty int64, reason, detail string, set TradingSettings, nowUnix int64) bool {
	return e.gateExit(st, pos, price, qty, reason, detail, set, nowUnix, nil)
}
func (e *engine) gateExit(st *State, pos *Position, price float64, qty int64, reason, detail string, set TradingSettings, nowUnix int64, trial *beTrial) bool {
	st.focusSell(pos.Symbol)
	defer st.restoreSell()
	if ps := st.PendingSell; ps != nil && (mechanicalSellReason(reason) && ps.Reason != reason || !set.RequireMuse || ps.Reason != periodicReason && (ps.Reason != reason || ps.Qty != qty || ps.Mode != "" && ps.Mode != pos.Mode || pos.EntryTime > ps.CreatedAt)) {
		e.store.updateSignalResult(ps.ID, "cancelled", 0, false)
		st.PendingSell = nil
	}
	// Never reuse a periodic sell/hold for a different exit rule or quantity.
	e.endPeriodic(st, "superseded")
	if mechanicalSellReason(reason) {
		// 본전 손절 이외의 기계적 청산은 GPT 판단을 절대 기다리지 않는다.
		if reason != beReason || !set.RequireMuse || pos.BEUsed || trial != nil && (price <= trial.Floor || trial.Qty != qty || trial.Buy != pos.EntryPrice) {
			trial = nil
		}
		if st.PendingSell == nil || st.PendingSell.Symbol != pos.Symbol {
			id := e.recordExit(st, pos, price, qty, reason, detail, "mechanical", nowUnix, trial)
			if trial != nil {
				pos.BEUsed = true
				if trial.Applied && e.applyBE(st, pos, trial, id) {
					return false
				}
			}
			st.PendingSell = &PendingSell{
				ID: id, Symbol: pos.Symbol, Price: price, EntryPrice: pos.EntryPrice,
				HighPrice: pos.HighPrice, Qty: qty, Reason: reason, Detail: detail,
				Mode: pos.Mode, CreatedAt: nowUnix, ExpiresAt: nowUnix,
			}
		}
		return true
	}
	if !set.RequireMuse {
		if reason == trailingActivationReason {
			// 검토자가 없는 기계 모드에서는 활성화만으로 익절하지 않고
			// 트레일링을 이어갑니다(신호와 GPT 판단은 기록용으로 남깁니다).
			pos.TrailingReviewDone = true
			e.recordSellSignal(st, pos, price, qty, reason, detail, "hold", nowUnix)
			e.log("트레일링 활성화 익절 검토: Muse 검토가 꺼져 있어 트레일링 보유를 이어갑니다: " + e.label(pos.Symbol))
			return false
		}
		e.recordSellSignal(st, pos, price, qty, reason, detail, "mechanical", nowUnix)
		return true
	}
	if ps := st.PendingSell; ps != nil && ps.Symbol == pos.Symbol {
		action := ps.MuseAction
		if c := e.store.gptSettings(); c.internal() {
			if ps.Qty != qty || ps.Reason != reason || ps.Mode != pos.Mode || pos.EntryTime > ps.CreatedAt || ps.Mode != set.Mode {
				e.store.updateSignalResult(ps.ID, "cancelled", 0, false)
				st.PendingSell = nil
				return false
			}
			action = e.store.internalSell(c, ps, nowUnix)
			// 쓸 수 있는 판단이 없거나(일시 중지·키 삭제·설정 변경·호출 오류) 기한까지 답이 없으면
			// '보유'로 치지 않습니다. 이익 보호 매도는 아래에서 기계적으로 실행합니다.
			if action == "cancel" || action == "" && nowUnix >= ps.ExpiresAt {
				action = "unavailable"
			}
		}
		switch {
		case action == "unavailable":
			pos.TrailingReviewDone = true
			e.store.updateSignalResult(ps.ID, "expired", 0, false)
			if ps.Reason == trailingActivationReason {
				// 활성화 검토는 '지금 익절할지'만 묻는 것이라, 답이 없으면 트레일링을 이어갑니다.
				st.PendingSell = nil
				e.log("주도 모델 판단이 없어 트레일링 보유를 이어갑니다: " + e.label(pos.Symbol) + " (기준선 도달 시 매도)")
				return false
			}
			e.alert("sell-review-unavailable", "주도 모델의 매도 판단을 받지 못해 이익 보호 매도("+ps.Reason+")를 기계적으로 실행합니다: "+e.label(pos.Symbol))
			return true
		case action == "sell":
			pos.TrailingReviewDone = true
			e.log("주도 모델 매도 검토 승인으로 매도 실행: " + e.label(pos.Symbol))
			return true
		case action == "hold":
			pos.TrailingReviewDone = true
			st.PendingSell = nil
			if ps.Reason == trailingActivationReason {
				// 활성화 검토에서 보유를 택하면 재신호 억제를 걸지 않습니다.
				// 고점 대비 기준선에 닿으면 곧바로 매도 신호가 다시 발생합니다.
				e.log(fmt.Sprintf("트레일링 보유를 이어갑니다: %s (기준선 도달 시 재검토)", e.label(pos.Symbol)))
				return false
			}
			pos.SellHoldUntil = nowUnix + 1800
			pos.SellHoldHigh = pos.HighPrice
			e.log(fmt.Sprintf("매도 보류: %s (새 고점 또는 30분 후 재검토)", e.label(pos.Symbol)))
			return false
		case nowUnix >= ps.ExpiresAt:
			// 활성화 검토도 기한 내 검토가 없으면 익절을 확정하는 기계 매도를 유지합니다.
			pos.TrailingReviewDone = true
			e.log("Muse 매도 검토 기한 초과로 기계적 매도 실행: " + e.label(pos.Symbol))
			e.store.updateSignalResult(ps.ID, "expired", 0, false)
			return true
		default:
			return false // GPT 1차 판단·Muse 검토 대기 중
		}
	}
	if st.PendingSell != nil {
		// 같은 종목의 기존 요청을 유지합니다.
		return false
	}
	// Muse 보유 판단 후에는 새 고점을 찍거나 억제 기한이 지날 때까지 재신호하지 않습니다.
	// 활성화 검토 신호는 억제 대상이 아닙니다(검토 자체가 한 번뿐입니다).
	if reason != trailingActivationReason && pos.SellHoldUntil > nowUnix && pos.HighPrice <= pos.SellHoldHigh {
		return false
	}
	// 급등·급락 직후에는 지표가 그 움직임을 담은 분봉으로 갱신될 때까지 익절 검토를 미룹니다.
	if reason == trailingActivationReason && e.awaitFreshBar(pos, price, nowUnix) {
		return false
	}
	// 새 매도 신호: 기록 + GPT 호출 후 Muse 검토를 기다립니다.
	id := e.recordSellSignal(st, pos, price, qty, reason, detail, "", nowUnix)
	names := e.store.candidateNames()
	st.PendingSell = &PendingSell{
		ID: id, Symbol: pos.Symbol, Name: names[pos.Symbol], Price: price,
		EntryPrice: pos.EntryPrice, HighPrice: pos.HighPrice, Qty: qty,
		Reason: reason, Detail: detail, Mode: pos.Mode,
		CreatedAt: nowUnix, ExpiresAt: nowUnix + sellReviewWaitSeconds,
	}
	return false
}
