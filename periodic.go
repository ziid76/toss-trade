package main

import (
	"fmt"
	"time"
)

const periodicReason = "정기 보유 검토"

// 정기 검토의 매도 판정은 한 번으로 주문하지 않습니다. 첫 판정 뒤 이 시간이 지나 새 시세로
// 다시 검토해 연속으로 매도일 때만 주문합니다. 2026-12-23 삼성SDS·LG씨엔에스처럼 보유 15분 첫 검토에서
// 정상 변동 폭 안의 하락(-0.5% 안팎)을 손실 확대로 보고 판 뒤 반등한 경우를 줄이기 위한 것입니다.
// 손절·본전 손절·트레일링·강제 청산은 이 절차와 무관하게 그대로 동작합니다.
const periodicConfirmSeconds = 180

func (t TradingSettings) reviewMinutes() int {
	if t.PeriodicMinutes == nil {
		return 15
	}
	if *t.PeriodicMinutes < 5 || *t.PeriodicMinutes > 120 {
		return 0
	}
	return *t.PeriodicMinutes
}

func periodicEnabled(t TradingSettings, p *Position, now time.Time) bool {
	hm := now.Format("15:04")
	// 트레일링 분할 익절 뒤 잔여분은 모델 검토 없이 기준선으로만 따라갑니다(trailing_split.go).
	if p != nil && p.BEHold != nil {
		return false
	}
	if p != nil && p.PartialSold && p.TrailingActive && normalizeSellMode(t.SellMode) == sellModeTrailing {
		return false
	}
	return p != nil && t.RequireMuse && t.reviewMinutes() > 0 && p.Mode == t.Mode && (t.Mode == "paper" || t.Mode == "live" && t.PeriodicLive) && p.EntryTime > 0 && p.Date == now.Format("2006-01-02") && hm >= "09:00" && hm < forceCloseTime
}

func (e *engine) endPeriodic(st *State, outcome string) {
	if ps := st.PendingSell; ps != nil && ps.Reason == periodicReason {
		e.store.updateSignalResult(ps.ID, outcome, 0, false)
		e.log(periodicReason + " 종료: " + e.label(ps.Symbol) + " · " + outcome)
		st.PendingSell = nil
	}
}

// Evaluate independently, keeping the broker's one-order-at-a-time invariant.
func (e *engine) periodicExit(st *State, set TradingSettings, prices map[string]float64, now time.Time) *Position {
	var first *PendingSell
	for _, pos := range st.positions() {
		st.focusSell(pos.Symbol)
		if p := e.periodicOne(st, set, prices, now, pos); p != nil {
			return p
		}
		if ps := st.PendingSell; ps != nil && (first == nil || ps.CreatedAt < first.CreatedAt || ps.CreatedAt == first.CreatedAt && pos.EntryTime < st.findPosition(first.Symbol).EntryTime) {
			first = ps
		}
	}
	if first != nil {
		st.focusSell(first.Symbol)
	}
	st.restoreSell()
	return nil
}
func (e *engine) periodicOne(st *State, set TradingSettings, prices map[string]float64, now time.Time, target *Position) *Position {
	now = now.In(kst)
	sec := now.Unix()
	if ps := st.PendingSell; ps != nil {
		if ps.Reason != periodicReason {
			return nil
		}
		p := st.findPosition(ps.Symbol)
		action := ps.MuseAction
		if c := e.store.gptSettings(); c.internal() && periodicEnabled(set, p, now) && p.EntryTime <= ps.CreatedAt && ps.Qty == p.Qty && ps.Mode == p.Mode && positive(prices[p.Symbol]) {
			action = e.store.internalSell(c, ps, sec)
		}
		// 재확인이 매도로 끝나지 않으면(보유·만료·취소) 연속 판정이 끊긴 것으로 보고 처음부터 다시 셉니다.
		reset := func() {
			if p != nil {
				p.PeriodicSell = 0
			}
		}
		switch {
		case !periodicEnabled(set, p, now) || p.EntryTime > ps.CreatedAt || ps.Qty != p.Qty || ps.Mode != p.Mode:
			reset()
			e.endPeriodic(st, "cancelled")
		case sec >= ps.ExpiresAt:
			reset()
			e.endPeriodic(st, "expired")
		case action == "hold":
			if p.PeriodicSell > 0 {
				e.log("정기 보유 검토 재확인: " + e.label(p.Symbol) + " 보유 판정 · 직전 매도 판정을 취소하고 보유를 이어갑니다")
			}
			reset()
			e.endPeriodic(st, "hold")
		case action == "sell" && positive(prices[p.Symbol]):
			if p.PeriodicSell > 0 && ps.CreatedAt > p.PeriodicSell {
				return p // 연속 두 번째 매도 판정
			}
			p.PeriodicSell = sec
			e.log(fmt.Sprintf("정기 보유 검토 매도 판정 1회차: %s · 주문하지 않고 약 %d분 뒤 새 시세로 재확인합니다(연속 매도일 때만 주문)", e.label(p.Symbol), periodicConfirmSeconds/60))
			e.endPeriodic(st, "recheck")
		default:
			return nil
		}
	}
	due := target
	if !periodicEnabled(set, due, now) || !positive(prices[due.Symbol]) || due.SellHoldUntil > sec {
		return nil
	}
	next := max(due.EntryTime, due.LastPeriodicAt) + int64(set.reviewMinutes())*60
	if due.PeriodicSell > 0 {
		next = due.PeriodicSell + periodicConfirmSeconds // 매도 판정 재확인은 정기 간격을 기다리지 않습니다
	}
	if next > sec {
		return nil
	}
	price := prices[due.Symbol]
	detail := periodicContext(st, due, prices, sec, e.store.effectiveUniverse(due.Date))
	id := e.recordSellSignal(st, due, price, due.Qty, periodicReason, detail, "", sec)
	due.LastPeriodicAt = sec
	st.PendingSell = &PendingSell{ID: id, Symbol: due.Symbol, Name: e.store.candidateNames()[due.Symbol], Price: price, EntryPrice: due.EntryPrice, HighPrice: due.HighPrice, Qty: due.Qty, Reason: periodicReason, Detail: detail, Mode: due.Mode, CreatedAt: sec, ExpiresAt: sec + sellReviewWaitSeconds}
	return nil
}

func periodicContext(st *State, p *Position, prices map[string]float64, now int64, universe []string) string {
	detail := fmt.Sprintf("보유 %d분", (now-p.EntryTime)/60)
	var ref, lo, hi float64
	var first, refTime int64
	for _, pt := range st.Snapshots[p.Symbol] {
		ts := int64(pt[0])
		if ts < p.EntryTime || ts > now || ts < now-900 || !positive(pt[1]) {
			continue
		}
		if first == 0 || ts < first {
			first = ts
		}
		if lo == 0 || pt[1] < lo {
			lo = pt[1]
		}
		hi = max(hi, pt[1])
		if ts >= now-360 && ts <= now-300 && ts > refTime {
			ref, refTime = pt[1], ts
		}
	}
	if ref > 0 {
		detail += " · 약 5분 변화 " + pctString(prices[p.Symbol]/ref-1)
		if (TradingSettings{}).entryWindow(time.Unix(now, 0), 0) {
			var best float64
			count := 0
			for _, sym := range universe {
				if !positive(prices[sym]) || st.findPosition(sym) != nil || st.Cooldown[sym] > now {
					continue
				}
				for _, pt := range st.Snapshots[sym] {
					if int64(pt[0]) != refTime || !positive(pt[1]) {
						continue
					}
					change := prices[sym]/pt[1] - 1
					if count == 0 || change > best {
						best = change
					}
					count++
					break
				}
			}
			if count > 0 {
				detail += fmt.Sprintf(" · 같은 기간 미보유 후보 %d개 중 최고 %s (매수 조건 미검증)", count, pctString(best))
			}
		}
	}
	if first > 0 && now-first >= 240 {
		detail += fmt.Sprintf(" · 최근 %d분 고저폭 %.2f%%", (now-first)/60, (hi/lo-1)*100)
	}
	return detail
}
