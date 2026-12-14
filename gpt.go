package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type gptSettings struct {
	Key, Model, Mode, Revision string
	Wait                       int
}

func (s *store) gptSettings() gptSettings {
	var c gptSettings
	if !readJSON(s.path("gpt.json"), &c) {
		return gptSettings{Mode: "off", Model: "gpt-4.1-mini", Wait: 180}
	}
	return c
}
func (c gptSettings) backup() bool { return c.Mode == "backup" || c.Mode == "both" }
func (c gptSettings) due(p *PendingDecision, now int64) bool {
	return c.Key != "" && now < p.ExpiresAt && (c.Mode == "compare" || c.Mode == "both" || c.Mode == "backup" && now >= p.CreatedAt+int64(c.Wait))
}

type opinion struct {
	Verdict string
	Reason  string
}
type comparison struct {
	SignalPrice, LaterPrice                       float64
	ObservedAt                                    int64
	Human                                         string
	ID, Symbol, Mode, Model, Revision, Muse, Used string
	Created                                       int64
	opinion
}
type comparisons []comparison

func (s *store) comparisons() comparisons {
	var rows comparisons
	readJSON(s.path("gpt-reviews.json"), &rows)
	return rows
}
func (rows comparisons) find(id string) *comparison {
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	return nil
}
func (s *store) saveComparisons(rows comparisons) bool {
	if len(rows) > 500 {
		rows = rows[len(rows)-500:]
	}
	if writeJSONAtomic(s.path("gpt-reviews.json"), rows) != nil {
		s.engineLog("GPT 비교 기록 저장 실패")
		return false
	}
	return true
}

var gptHTTP = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func askGPT(client *http.Client, c gptSettings, p PendingDecision) opinion {
	fail := opinion{"error", "응답 검증 실패"}
	input, err := json.Marshal(map[string]any{"symbol": p.Symbol, "price": p.Price, "momentum_ratio": p.Momentum, "avg30": p.Avg30, "signal_unix": p.CreatedAt})
	if err != nil {
		return fail
	}
	schema := json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","reject","abstain"]},"reason":{"type":"string"}},"required":["verdict","reason"],"additionalProperties":false}`)
	body, err := json.Marshal(map[string]any{
		"model": c.Model, "store": false, "max_output_tokens": 400,
		"instructions": "단기 모멘텀 신호의 추세 지속 근거와 과열 위험을 비교 평가한다. 제공된 수치만 사용하고 뉴스나 거래량을 추측하지 않는다. 근거가 충분하면 approve, 위험이 우세하면 reject, 판단 불충분이면 abstain. 이유를 한국어 한 문장으로 작성한다.",
		"input":        string(input), "text": map[string]any{"format": map[string]any{"name": "review", "type": "json_schema", "strict": true, "schema": schema}},
	})
	if err != nil {
		return fail
	}
	req, err := http.NewRequest("POST", "https://api.openai.com/v1/responses", bytes.NewReader(body))
	if err != nil {
		return fail
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return opinion{"error", "연결 실패 또는 시간 초과"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return opinion{"error", fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var out struct {
		Status string
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(data, &out) != nil || out.Status != "completed" {
		return fail
	}
	var result opinion
	for _, item := range out.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || len(item.Content) != 1 || item.Content[0].Type != "output_text" || result.Verdict != "" {
			return fail
		}
		if json.Unmarshal([]byte(item.Content[0].Text), &result) != nil {
			return fail
		}
	}
	if strings.TrimSpace(result.Reason) == "" || (result.Verdict != "approve" && result.Verdict != "reject" && result.Verdict != "abstain") {
		return fail
	}
	result.Reason = truncateRunes(result.Reason, 250)
	return result
}

// Called under store.mu. Persist the reservation before starting network I/O.
func (s *store) startReview(p PendingDecision, now int64) {
	c := s.gptSettings()
	if !c.due(&p, now) {
		return
	}
	rows := s.comparisons()
	if rows.find(p.ID) != nil {
		return
	}
	rows = append(rows, comparison{ID: p.ID, Symbol: p.Symbol, SignalPrice: p.Price, Created: p.CreatedAt, Mode: p.Mode, Model: c.Model, Revision: c.Revision, opinion: opinion{"pending", "분석 중"}})
	if !s.saveComparisons(rows) {
		return
	}
	client := gptHTTP
	go func() {
		result := askGPT(client, c, p)
		s.mu.Lock()
		defer s.mu.Unlock()
		rows := s.comparisons()
		if row := rows.find(p.ID); row != nil {
			if s.gptSettings().Revision != c.Revision {
				result = opinion{"error", "설정 변경으로 취소"}
			}
			row.opinion = result
			s.saveComparisons(rows)
		}
	}()
}

// Record one forward observation from already fetched quotes, including rejected signals.
func (s *store) markReviews(prices map[string]float64, now int64) {
	if len(prices) == 0 {
		return
	}
	rows := s.comparisons()
	changed := false
	for i := range rows {
		r := &rows[i]
		age := now - r.Created
		if age >= 900 && age < 1020 && r.SignalPrice > 0 && r.ObservedAt == 0 && prices[r.Symbol] > 0 {
			r.LaterPrice = prices[r.Symbol]
			r.ObservedAt = now
			changed = true
		}
	}
	if changed {
		s.saveComparisons(rows)
	}
}

func (s *store) recordMuse(id, action string) {
	rows := s.comparisons()
	if row := rows.find(id); row != nil {
		row.Muse = action
		s.saveComparisons(rows)
	}
}

func (c gptSettings) ready(p *PendingDecision, r *comparison, now int64) bool {
	return p != nil && r != nil && c.backup() && c.Key != "" && r.Revision == c.Revision && r.ID == p.ID && r.Mode == p.Mode && r.Symbol == p.Symbol && r.Muse == "" && r.Used == "" && now >= p.CreatedAt+int64(c.Wait) && now < p.ExpiresAt && (r.Verdict == "approve" || r.Verdict == "reject")
}

func (s *store) backupAction(p *PendingDecision, now int64) string {
	c := s.gptSettings()
	if !c.backup() {
		return ""
	}
	rows := s.comparisons()
	r := rows.find(p.ID)
	if !c.ready(p, r, now) {
		return ""
	}
	if p.Mode == "live" {
		if r.Human != "approve" || r.Verdict != "approve" {
			return ""
		}
		r.Used = "관리자 " + r.Human
	} else if p.Mode == "paper" {
		r.Used = "모의 " + r.Verdict
	} else {
		return ""
	}
	if !s.saveComparisons(rows) {
		return ""
	}
	if p.Mode == "live" {
		return r.Human
	}
	return r.Verdict
}
