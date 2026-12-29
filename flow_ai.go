package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Separate from comparisons, model judgments and order state. Neither reading
// the dashboard nor replaying a previous session starts a paid review.
type flowVote struct {
	At, Done                      int64
	Action, Model, Reason, Detail string
	Usage                         *tokenUsage `json:",omitempty"`
}

const flowDailyLimit = 40

// The scheduler is the only writer. Never make the trading loop wait for a
// previous batch of reviews, even when its HTTP requests have not completed.
var flowMu sync.Mutex

func (s *store) flowFile(day string) string {
	return s.path("flow-ai-" + day + ".json")
}

func (s *store) flowVotes(day string) map[string]flowVote {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return nil
	}
	data, err := os.ReadFile(s.flowFile(day))
	rows := make(map[string]flowVote)
	if errors.Is(err, os.ErrNotExist) {
		return rows
	}
	// Fail closed on read errors. A corrupt reservation must not trigger a retry.
	if err != nil || json.Unmarshal(data, &rows) != nil {
		return nil
	}
	return rows
}

// Read immutable snapshots without changing the trading store's read-failure
// flags. Writes to these files are atomic renames.
func (s *store) flowRead(name string, target any) bool {
	b, err := os.ReadFile(s.path(name))
	return err == nil && json.Unmarshal(b, target) == nil
}

// Only samples from the signal tick and earlier are eligible. Do not treat a
// missing minute as a flat price or allow a later session high to leak in.
func flowContext(st *State, sym string, at int64, price float64, ind *Indicators) string {
	var px [6]float64
	for _, p := range st.Snapshots[sym] {
		age := at - int64(p[0])
		if age < 0 {
			return ""
		}
		m := (age + 30) / 60
		if m >= 0 && m < 6 && positive(p[1]) && math.Abs(float64(age-m*60)) <= 10 && (m != 0 || age == 0) {
			px[m] = p[1]
		}
	}
	if !positive(price) || px[0] != price || px[1] == 0 {
		return ""
	}
	low := 0
	var detail []string
	for i, p := range px {
		if p == 0 {
			continue
		}
		if p < px[low] {
			low = i
		}
		if i == 1 || i == 3 || i == 5 {
			detail = append(detail, fmt.Sprintf("%d분 변화 %s", i, pctString(price/p-1)))
		}
	}
	if px[2] > 0 {
		detail = append(detail, fmt.Sprintf("직전 분 대비 1분 상승률 변화 %+.2f%%p", 100*(price/px[1]-px[1]/px[2])))
	}
	detail = append(detail, fmt.Sprintf("최근 5분 관측 저점(%d분 전) 대비 회복 %s", low, pctString(price/px[low]-1)))
	if h := st.DayHigh[sym]; h >= price {
		detail = append(detail, "장중 관측 최고가 대비 "+pctString(price/h-1))
	}
	if ind != nil && positive(ind.Values["rvol5"]) {
		detail = append(detail, fmt.Sprintf("상대 거래량 %.2f배", ind.Values["rvol5"]))
	}
	return strings.Join(detail, " · ")
}

func (s *store) reviewFlow(now time.Time) {
	s.reviewFlowAt(now, gptHTTP, time.Now)
}

func (s *store) flowSettings() (TradingSettings, gptSettings, bool) {
	var cfg Config
	var c gptSettings
	if !s.flowRead("config.json", &cfg) || !s.flowRead("gpt.json", &c) {
		return TradingSettings{}, c, false
	}
	set := cfg.settings()
	models := c.reviewModels()
	if set.DisableShadowReview || set.Mode == "off" || c.Key == "" || len(models) == 0 || models[0] == "" {
		return set, c, false
	}
	c.Model = models[0]
	return set, c, true
}

func (s *store) reviewFlowAt(now time.Time, client *http.Client, clock func() time.Time) {
	now = now.In(kst)
	if !krxDay(now).beforeForce(now) || !flowMu.TryLock() {
		return
	}
	defer flowMu.Unlock()
	day := now.Format(time.DateOnly)
	var st State
	if !s.flowRead("state.json", &st) || st.Date != day || (st.PendingDecision == nil && st.PendingSell == nil && len(st.OtherSells) == 0) {
		return
	}
	set, c, enabled := s.flowSettings()
	if !enabled {
		return
	}
	rows := s.flowVotes(day)
	if rows == nil {
		return
	}
	run := func(id, sym, mode string, created, expires int64, price float64, ind *Indicators, trigger float64, ask func(string) (opinion, *tokenUsage)) {
		at := clock().Unix()
		if _, found := rows[id]; found || !enabled || id == "" || mode != set.Mode || len(rows) >= flowDailyLimit || created > at || at-created > 45 || at >= expires {
			return
		}
		detail := flowContext(&st, sym, created, price, ind)
		if detail == "" {
			return
		}
		if trigger > 0 {
			detail += " · 트레일링 매도 기준선 대비 " + pctString(price/trigger-1)
		}
		v := flowVote{At: at, Action: "pending", Model: c.Model, Detail: detail}
		rows[id] = v
		if err := writeJSONAtomic(s.flowFile(day), rows); err != nil {
			log.Printf("모의 AI 검토 예약 실패: %v", err)
			enabled = false
			return
		}
		result, usage := ask(detail)
		v.Done, v.Action, v.Reason, v.Usage = clock().Unix(), result.Verdict, result.Reason, usage
		current, next, ok := s.flowSettings()
		if !ok || current.Mode != mode || next.Revision != c.Revision || next.Key != c.Key || next.Model != c.Model {
			v.Action, v.Reason = "error", "모의 검토 설정 변경"
			enabled = false
		} else if v.Done >= expires || v.Done-v.At > 30 {
			v.Action, v.Reason = "error", "응답 기한 만료"
		}
		rows[id] = v
		if err := writeJSONAtomic(s.flowFile(day), rows); err != nil {
			log.Printf("모의 AI 검토 결과 저장 실패: %v", err)
			enabled = false
		}
	}
	for _, ps := range st.sells() {
		if ps.Reason != "트레일링 매도" || ps.EntryPrice <= 0 || ps.MuseAction != "" {
			continue
		}
		req := *ps
		// PendingSell may omit the indicators stored with the original signal.
		if req.Indicators == nil {
			req.Indicators = s.latestIndicators(ps.Symbol, ps.CreatedAt)
		}
		line := math.Max(ps.EntryPrice, ps.HighPrice*(1-set.TrailingDropPct/100))
		run(ps.ID, ps.Symbol, ps.Mode, ps.CreatedAt, ps.ExpiresAt, ps.Price, req.Indicators, line, func(detail string) (opinion, *tokenUsage) {
			// The isolated profit-protection prompt accepts a holding context.
			req.Reason, req.Detail = shadowReason, "트레일링 매도 신호 · "+detail
			return requestSellOpinion(client, c, req)
		})
	}
	if p := st.PendingDecision; p != nil && p.Avg30 > 0 && p.Round <= 1 && p.MuseAction == "" && p.ReviewRevision == c.Revision {
		req := *p
		run(p.ID, p.Symbol, p.Mode, p.CreatedAt, p.ExpiresAt, p.Price, p.Indicators, 0, func(detail string) (opinion, *tokenUsage) {
			req.ReviewContext = detail
			return askGPT(client, c, req)
		})
	}
}
