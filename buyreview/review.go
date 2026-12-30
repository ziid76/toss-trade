package buyreview

import (
	"context"
	"fmt"
	"time"
)

type Panel func(context.Context, [3]string) ([3]Decision, error)
type Refresh func(context.Context) (Point, bool, error) // fresh quote and all original risk checks
func Decide(v [3]Decision) Decision {
	yes := 0
	for _, d := range v {
		switch d.Action {
		case Buy:
			yes++
		case Reject, Recheck, Wait:
		default:
			return Decision{Recheck, "AI 응답 형식 오류"}
		}
		if d.Reason == "" {
			return Decision{Recheck, "AI 근거 누락"}
		}
	}
	if v[1].Action == Reject {
		return Decision{Reject, "위험 검토 거절"}
	}
	for _, d := range v {
		if d.Action == Recheck {
			return Decision{Recheck, "AI 재검토 요청"}
		}
	}
	if yes >= 2 && v[2].Action == Buy && v[1].Action == Buy {
		return Decision{Buy, "위험·진입 검토 승인"}
	}
	if yes == 0 && v[0].Action == Reject && v[2].Action == Reject {
		return Decision{Reject, "추세·진입 거절"}
	}
	return Decision{Wait, "진입 조건 합의 대기"}
}
func (p Pair) checkQuote(q Point, now int64, riskOK bool) Decision {
	s, c := p.Data.Signal, p.Config
	if !riskOK {
		return Decision{Reject, "주문 직전 공통 한도 또는 거래 조건 차단"}
	}
	if !valid(q.Price) || q.At < s.At || q.At > now || now-q.At > 10 || now-s.At > int64(c.MaxAgeSec) || day(now) != day(s.At) {
		return Decision{Recheck, "호가 또는 신호 유효시간 경과"}
	}
	move := pct(q.Price, s.Price)
	if move >= c.MaxRisePct-1e-9 || move <= -c.MaxDropPct+1e-9 {
		return Decision{Recheck, fmt.Sprintf("신호 대비 %+.2f%% 변동", move)}
	}
	if p.Data.Breakout && q.Price <= p.Data.PreviousHigh {
		return Decision{Wait, "돌파 가격 이탈"}
	}
	if !p.Data.Breakout && q.Price >= p.Data.High {
		return Decision{Wait, "신규 돌파 재확인"}
	}
	if p.Data.RewardRisk != nil && *p.Data.RewardRisk >= c.MinRewardRisk && pct(p.Data.High, q.Price)/s.StopPct < c.MinRewardRisk {
		return Decision{Wait, "가격 변화로 손익비 기준 미달"}
	}
	return Decision{Buy, "AI 검토 및 직전 재검증 통과"}
}

// Evaluate has no order transport. Run the unchanged legacy classifier on an independent
// copy of the snapshot. The legacy result is attached by Journal.Attach, never read here.
func Evaluate(ctx context.Context, s Signal, t Tape, c Config, panel Panel, refresh Refresh, clock func() time.Time) (p Pair) {
	x, d := Prepare(s, t, c)
	p = Pair{Version: "entry-v2.1", Config: c, Data: x, Improved: d, Shadow: Decision{Missing, "기존 판정 미수집"}}
	defer func() {
		if p.Improved.Action == Recheck || p.Improved.Action == Wait || p.Improved.Action == Reject && len(p.Votes) > 0 {
			p.NextAt = s.At + 180
			if s.At < s.FirstReviewAt() {
				p.NextAt = s.FirstReviewAt()
			}
			if s.History.Stop.At > 0 && c.AllowReentry {
				p.NextAt = max(p.NextAt, s.History.Stop.At+int64(c.CooldownMinutes)*60)
			}
		}
	}()
	if d.Action != "" {
		return
	}
	p.Improved = Decision{Recheck, "AI 검토 또는 시세 갱신 불가"}
	if panel == nil || refresh == nil || clock == nil || ctx.Err() != nil {
		return
	}
	prompts, err := Prompts(x)
	if err != nil {
		return
	}
	votes, err := panel(ctx, prompts)
	if err != nil || ctx.Err() != nil {
		return
	}
	for i, v := range votes {
		p.Votes = append(p.Votes, Vote{roles[i], v})
	}
	p.Improved = Decide(votes)
	if p.Improved.Action != Buy {
		return
	}
	p.Improved = Decision{Recheck, "주문 직전 시세 확인 실패"}
	q, ok, err := refresh(ctx)
	if err != nil || ctx.Err() != nil {
		return
	}
	if valid(q.Price) {
		p.Quote = q
	}
	p.Improved = p.checkQuote(q, clock().Unix(), ok)
	return
}

// Due returns at most one recent re-evaluation per symbol. It is not an order.
// A fresh signal, snapshot, limits and AI review are required on each new attempt.
func Due(rows []Pair, now int64) []string {
	latest := map[string]Pair{}
	for _, r := range rows {
		s := r.Data.Signal
		if day(s.At) == day(now) && s.At <= now && s.At >= latest[s.Symbol].Data.Signal.At {
			latest[s.Symbol] = r
		}
	}
	var out []string
	for k, r := range latest {
		if r.NextAt > 0 && now >= r.NextAt && now < r.NextAt+60 {
			out = append(out, k)
		}
	}
	return out
}

// Classifier is the unchanged pure legacy verdict function, including legacy AI, without order methods.
type Classifier func(context.Context, Signal, Tape) (Decision, error)
type Observer struct {
	s      Signal
	t      Tape
	legacy Classifier
	j      *Journal
}

// Record prepares an independent legacy input before running the improved logic.
// The caller queues Observer.Run on a bounded, separate worker. Errors do not imply a BUY.
func (j *Journal) Record(ctx context.Context, s Signal, t Tape, c Config, panel Panel, refresh Refresh, clock func() time.Time, legacy Classifier) (Pair, Observer, error) {
	frozen := Tape{}
	for ts, b := range t {
		if ts >= s.Session && ts+60 <= s.At {
			frozen[ts] = b
		}
	}
	p := Evaluate(ctx, s, frozen, c, panel, refresh, clock)
	if err := j.Save(p); err != nil {
		return Pair{}, Observer{}, err
	}
	return p, Observer{s, frozen, legacy, j}, nil
}
func (o Observer) Run(ctx context.Context) error {
	if o.legacy == nil || o.j == nil {
		return fmt.Errorf("기존 판정기 미연결")
	}
	d, err := o.legacy(ctx, o.s, o.t)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return o.j.Attach(o.s, d)
}

// Verify again at the dispatch boundary. Never upgrade a non-BUY.
// The host retains responsibility for atomic reservation, fills and broker idempotency.
func (p Pair) Verify(q Point, now int64, riskOK bool) Decision {
	if p.Improved.Action != Buy {
		return p.Improved
	}
	return p.checkQuote(q, now, riskOK)
}
