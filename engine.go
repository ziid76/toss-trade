package main

// 자동매매 엔진. 서버 프로세스 안에서 1분마다 틱이 돕니다.
// 안전 원칙: 기본 꺼짐, 총 투입 2,000만 원 하드캡(전 포지션 합산), 동시 보유 최대 3종목,
// 하루 거래/손실 제한, 익절 +2% / 손절 -1.2%(포지션별, 매도 방식은 sell_mode.go) / 장 마감 15분 전 전 포지션 강제 청산(오버나잇 금지),
// 미체결·상태 불명 시 신규 주문 금지. 고가 종목 1주를 사고 남은 한도로 다른 종목에 추가 진입할 수 있습니다.
// 신규 매수 신호는 60초 안에 재검증하며, 손절/익절/강제 청산은 판단과 무관하게 기계적으로 실행됩니다.

import (
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	br "toss-aws-server/buyreview"
)

type engine struct {
	clock       func() time.Time
	sampleLocks sync.Map
	retryBusy   map[string]bool // guarded by store.mu
	quantMu     sync.Mutex
	volumes     sync.Map
	noted       sync.Map // 하루에 한 번만 남기는 안내 로그 키
	store       *store
	toss        *tossClient
	// 틱 중복 실행 방지 (PHP flock 대응)
	tickMu sync.Mutex
}

func (e *engine) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

func (e *engine) log(msg string) { e.store.engineLog(msg) }
func (e *engine) label(symbol string) string {
	return e.store.symbolLabel(symbol)
}

// Muse 판단 파일 처리. 승인/거절/조기청산/보유를 상태에 반영하고 파일을 소비합니다.
func (e *engine) processDecisionFile(st *State) {
	d := e.store.loadDecision()
	if d == nil {
		return
	}
	if e.store.gptSettings().internal() {
		e.store.clearDecision()
		return
	}
	pending := st.PendingDecision
	if d.DecisionID != "" && d.DecisionID == st.LastDecisionID {
		e.store.clearDecision()
		return
	}
	if pending != nil && pending.ID == d.DecisionID && (d.Action == "approve" || d.Action == "reject") {
		if pending.TwoStage {
			if validSignal(pending, e.now(), e.store.tradingSettings()) {
				e.store.receiveReview(*pending, *d)
			}
			e.store.clearDecision()
			return
		}
		e.store.recordMuse(pending.ID, d.Action)
		e.store.updateSignalResult(pending.ID, d.Action, 0, false)
	}
	switch d.Action {
	case "approve":
		if pending != nil && d.DecisionID == pending.ID {
			st.Approved = &ApprovedDecision{ID: d.DecisionID, Reason: d.Reason, At: time.Now().Unix()}
			msg := "Muse 판단 수신: 진입 승인 " + e.label(pending.Symbol)
			if d.Reason != "" {
				msg += " - " + d.Reason
			}
			e.log(msg)
		} else {
			e.log("Muse 승인 명령을 무시합니다(대기 중인 신호와 일치하지 않음, id=" + d.DecisionID + ").")
		}
	case "reject":
		if pending != nil && d.DecisionID == pending.ID {
			msg := "Muse 판단 수신: 진입 보류(거절) " + e.label(pending.Symbol)
			if d.Reason != "" {
				msg += " - " + d.Reason
			}
			e.finishBuyReview(st, pending, "reject", d.Reason, e.now().Unix())
			st.Cooldown[pending.Symbol] = time.Now().Unix() + 1800
			if rejectIsIndexRelated(pending, d.Reason, e.store.tradingSettings()) && markIndexWatch(st, pending.Symbol, pending.Market, time.Now()) {
				msg += " - 해당 종목 30분 쿨다운(지수 회복 확인 시 재신호)"
			} else {
				msg += " - 해당 종목 30분 쿨다운"
			}
			e.log(msg)
			st.PendingDecision = nil
			st.Approved = nil
		} else {
			e.log("Muse 거절 명령을 무시합니다(대기 중인 신호와 일치하지 않음, id=" + d.DecisionID + ").")
		}
	case "sell":
		if pos := st.positions(); d.Scope == "all" {
			// 전 포지션 청산 명령(decisionId 없는 sell 또는 scope=all).
			if len(pos) == 0 {
				e.log("Muse 조기 청산 명령을 무시합니다(보유 포지션 없음).")
				break
			}
			st.ForceClose = true
			labels := make([]string, 0, len(pos))
			for _, p := range pos {
				labels = append(labels, e.label(p.Symbol))
			}
			msg := "Muse 명령 수신: 보유분 전량 조기 청산 " + fmt.Sprintf("%v", labels)
			if d.Reason != "" {
				msg += " - " + d.Reason
			}
			e.log(msg)
		} else if ps := st.sellByID(d.DecisionID); ps != nil {
			if ps.Reason == periodicReason && time.Now().Unix() >= ps.ExpiresAt {
				break
			}
			ps.MuseAction, ps.MuseReason = "sell", d.Reason
			e.store.upsertModelJudgment(ps.ID, "muse", "sell", d.Reason, ps.Symbol, "SELL", ps.Price, ps.Qty, true)
			e.store.updateSignalResult(ps.ID, "sell", 0, false)
			e.log("Muse 매도 검토 수신: 매도 " + e.label(ps.Symbol) + " - " + d.Reason)
		} else if strings.HasPrefix(d.DecisionID, "sell") {
			e.log("종료된 매도 검토 응답 무시: " + d.DecisionID)
		} else {
			// 틀리거나 지난 decisionId가 붙은 sell은 전량 청산으로 번지지 않게 무시합니다.
			e.log("일치하는 매도 검토가 없는 sell 명령을 무시합니다(전량 청산은 decisionId 없이 또는 scope=all): " + d.DecisionID)
		}
	case "hold":
		if ps := st.sellByID(d.DecisionID); ps != nil {
			ps.MuseAction, ps.MuseReason = "hold", d.Reason
			e.store.upsertModelJudgment(ps.ID, "muse", "hold", d.Reason, ps.Symbol, "SELL", ps.Price, ps.Qty, true)
			e.store.updateSignalResult(ps.ID, "hold", 0, false)
			e.log("Muse 매도 검토 수신: 추가 보유 " + e.label(ps.Symbol) + " - " + d.Reason)
		}
		msg := "Muse 판단 수신: 보유 유지"
		if d.Reason != "" {
			msg += " - " + d.Reason
		}
		e.log(msg)
	}
	// A buy hold leaves the signal open for one later decision with the same ID.
	if d.DecisionID != "" && !(d.Action == "hold" && pending != nil && pending.ID == d.DecisionID) {
		st.LastDecisionID = d.DecisionID
	}
	e.store.clearDecision()
}

func (e *engine) finalizeBuy(st *State, symbol, mode, orderID string, filledQty int64, avgPrice, fee float64) {
	if filledQty <= 0 {
		st.Cooldown[symbol] = time.Now().Unix() + 600
		e.log("매수 미체결 종료: " + e.label(symbol))
		return
	}
	now := e.now()
	nowUnix := now.Unix()
	today := now.In(kst).Format("2006-01-02")
	if existing := st.findPosition(symbol); existing != nil {
		// 같은 종목 중복 진입은 진입 단계에서 막지만, 체결이 겹친 경우 평균단가로 합칩니다.
		totalQty := existing.Qty + filledQty
		existing.EntryPrice = (existing.EntryPrice*float64(existing.Qty) + avgPrice*float64(filledQty)) / float64(totalQty)
		existing.Qty = totalQty
		existing.BuyFee += fee
	} else {
		pos := &Position{
			Symbol:     symbol,
			Qty:        filledQty,
			EntryPrice: avgPrice,
			EntryTime:  nowUnix,
			Date:       today,
			Mode:       mode,
			BuyOrderID: orderID,
			BuyFee:     fee,
			StopPct:    st.StopPlan[symbol],
		}
		delete(st.StopPlan, symbol)
		// 가장 최근의 같은 종목 매수 시그널과 연결해 성과 금액을 남깁니다.
		signals := e.store.loadSignals()
		for i := len(signals) - 1; i >= 0; i-- {
			if signals[i].Symbol == symbol && signals[i].Side == "BUY" && signals[i].Date == today {
				pos.SignalID = signals[i].ID
				break
			}
		}
		st.Positions = append(st.positions(), pos)
	}
	e.restoreEntries(st)
	st.markEntered(mode, symbol)
	st.TradesToday++

	// 거래 이력(trades.json)에 매수 기록 추가
	trades := e.store.loadTrades()
	names := e.store.candidateNames()
	trades = append(trades, &TradeRecord{
		Origin: e.store.entryOrigin(st.findPosition(symbol).SignalID), EntryID: st.findPosition(symbol).SignalID, Tracked: true,
		ID:         "tr" + now.In(kst).Format("060102150405") + randomHex(3),
		Date:       today,
		Symbol:     symbol,
		Name:       names[symbol],
		Mode:       mode,
		Qty:        filledQty,
		BuyPrice:   avgPrice,
		BuyTime:    nowUnix,
		BuyOrderID: orderID,
		Status:     "OPEN",
	})
	e.store.saveTrades(trades)

	e.log(fmt.Sprintf("매수 체결: %s %d주 @ %s원 (오늘 %d번째 진입, 보유 %d종목, 투입 합계 %s원)",
		e.label(symbol), filledQty, fmtNum(avgPrice), st.TradesToday,
		len(st.positions()), fmtNum(st.investedAmount())))
}

func (e *engine) closeOpenTrades(symbol, reason string, filledQty int64, avgPrice, commission, tax float64) {
	trades := e.store.loadTrades()
	nowUnix := time.Now().Unix()
	remain := filledQty
	changed := false
	for i := len(trades) - 1; i >= 0 && remain > 0; i-- {
		tr := trades[i]
		if tr.Symbol != symbol || tr.Status != "OPEN" {
			continue
		}
		changed = true
		tr.observe(avgPrice)
		if remain >= tr.Qty {
			sellQty := tr.Qty
			ratio := float64(sellQty) / float64(filledQty)
			commPart := commission * ratio
			taxPart := tax * ratio
			pnl := (avgPrice-tr.BuyPrice)*float64(sellQty) - commPart - taxPart
			cost := tr.BuyPrice * float64(sellQty)
			retRate := 0.0
			if cost > 0 {
				retRate = pnl / cost
			}
			tr.Status = "CLOSED"
			tr.SellPrice = avgPrice
			tr.Follow = &followUp{At: nowUnix, Base: avgPrice}
			tr.StopSim = newStopSim(reason)
			tr.SellTime = nowUnix
			tr.SellReason = reason
			tr.Commission = commPart
			tr.Tax = taxPart
			tr.PnL = pnl
			tr.ReturnRate = retRate
			remain -= sellQty
		} else {
			// 부분 매도: 매도된 수량만큼 새 CLOSED 레코드로 분리하고 기존 OPEN 수량 차감
			sellQty := remain
			ratio := float64(sellQty) / float64(filledQty)
			commPart := commission * ratio
			taxPart := tax * ratio
			pnl := (avgPrice-tr.BuyPrice)*float64(sellQty) - commPart - taxPart
			cost := tr.BuyPrice * float64(sellQty)
			retRate := 0.0
			if cost > 0 {
				retRate = pnl / cost
			}
			closed := &TradeRecord{
				Shadow: tr.Shadow, Origin: tr.Origin, Follow: &followUp{At: nowUnix, Base: avgPrice}, EntryID: tr.EntryID, MFE: tr.MFE, MAE: tr.MAE, Tracked: tr.Tracked,
				ID:         tr.ID + "-p" + randomHex(2),
				Date:       tr.Date,
				Symbol:     tr.Symbol,
				Name:       tr.Name,
				Mode:       tr.Mode,
				Qty:        sellQty,
				BuyPrice:   tr.BuyPrice,
				BuyTime:    tr.BuyTime,
				BuyOrderID: tr.BuyOrderID,
				Status:     "CLOSED",
				SellPrice:  avgPrice,
				SellTime:   nowUnix,
				SellReason: reason,
				Commission: commPart,
				Tax:        taxPart,
				PnL:        pnl,
				ReturnRate: retRate,
			}
			tr.Qty -= sellQty
			trades = append(trades, closed)
			remain = 0
		}
	}
	if changed {
		e.store.saveTrades(trades)
	}
}

func (e *engine) finalizeSell(st *State, symbol, reason string, filledQty int64, avgPrice, commission, tax float64) {
	pos := st.findPosition(symbol)
	if pos == nil {
		e.log("매도 체결됐으나 포지션 기록이 없습니다. 수동 확인 필요: " + e.label(symbol))
		return
	}
	if filledQty <= 0 {
		e.log("매도 미체결 종료: " + e.label(pos.Symbol) + " 포지션 유지")
		return
	}
	// 매수 때 낸 수수료를 매도 수량 비율만큼 이번 손익에 반영합니다.
	if pos.BuyFee > 0 && pos.Qty > 0 {
		part := pos.BuyFee * math.Min(1, float64(filledQty)/float64(pos.Qty))
		pos.BuyFee -= part
		commission += part
	}
	pnl := (avgPrice-pos.EntryPrice)*float64(filledQty) - commission - tax
	st.RealizedToday += pnl
	if pos.SignalID != "" {
		e.store.updateSignalResult(pos.SignalID, "", pnl, true)
	}
	st.focusSell(symbol)
	defer st.restoreSell()
	if ps := st.PendingSell; ps != nil && ps.Symbol == symbol {
		e.store.updateSignalResult(ps.ID, "", pnl, true)
		st.PendingSell = nil
	}
	// 부분 익절이 체결되면 잔여분은 본전 손절선으로 보호합니다(sell_mode.go).
	if strings.HasPrefix(reason, "부분 익절") {
		pos.PartialSold = true
		pos.StopPrice = pos.EntryPrice
	}
	// 트레일링 익절 검토의 분할 매도가 체결되면 잔여분은 기계적 트레일링으로 넘어갑니다(trailing_split.go).
	if (strings.HasPrefix(reason, trailingActivationReason) || strings.HasPrefix(reason, trailingSplitReason)) && filledQty < pos.Qty {
		pos.PartialSold = true
		pos.TrailingReviewDone = true
		e.log(fmt.Sprintf("트레일링 분할 익절: %s 잔여 %d주는 모델 검토 없이 기준선으로 따라갑니다", e.label(pos.Symbol), pos.Qty-filledQty))
	}
	e.closeOpenTrades(pos.Symbol, reason, filledQty, avgPrice, commission, tax)
	e.log(fmt.Sprintf("매도 체결(%s): %s %d주 @ %s원, 실현손익 %s원, 오늘 누적 %s원",
		reason, e.label(pos.Symbol), filledQty, fmtNum(avgPrice), fmtNum(pnl), fmtNum(st.RealizedToday)))
	if filledQty >= pos.Qty {
		sym := pos.Symbol
		st.removePosition(sym)
		st.Cooldown[sym] = time.Now().Unix() + 600
		if isStopLossReason(reason) {
			set := defaultTrading()
			if cfg := e.store.loadConfig(); cfg != nil {
				set = cfg.settings()
			}
			applyStopLossReentryRule(st, sym, set, time.Now().Unix(), e.log, e.label(sym))
		}
	} else {
		pos.Qty -= filledQty
	}
	if len(st.positions()) == 0 {
		st.ForceClose = false
	}
}

// 진행 중 주문 상태 확인. 반환: true면 이번 틱은 여기서 종료(신규 주문 금지)
func (e *engine) reconcilePending(cfg *Config, st *State, accountSeq string) bool {
	pending := st.Pending
	if pending == nil {
		return false
	}
	if pending.Mode == "paper" {
		st.Pending = nil
		return false
	}
	status, data, _, err := e.toss.apiCall(cfg, "GET",
		"/api/v1/orders/"+url.PathEscape(pending.OrderID), nil, nil, accountSeq)
	if status != 200 {
		pending.LookupFails++
		e.log(fmt.Sprintf("주문 상태 조회 실패 HTTP %d %v (연속 %d회) - 신규 주문 보류", status, err, pending.LookupFails))
		if pending.LookupFails >= 3 {
			// 조회가 계속 실패하면 미체결 목록과 보유 수량으로 대조하는 경로로 넘깁니다.
			e.log("주문 상태 조회가 계속 실패해 미체결·보유 대조로 전환합니다: " + pending.OrderID)
			if time.Now().Unix()-pending.PlacedAt > 300 {
				e.cancelOrder(cfg, accountSeq, pending.OrderID)
			}
			st.Unknown = &UnknownOrder{
				SignalID: pending.SignalID, Symbol: pending.Symbol, Side: pending.Side, Qty: pending.Qty,
				PlacedAt: pending.PlacedAt, Reason: pending.Reason, RefPrice: pending.RefPrice,
				ClientOrderID: pending.ClientOrderID,
			}
			st.Pending = nil
		}
		return true
	}
	pending.LookupFails = 0
	order := asMap(apiResult(data))
	oStatus := ""
	var exec map[string]interface{}
	if order != nil {
		oStatus = toString(order["status"])
		exec = asMap(order["execution"])
	}
	filledQtyF, _ := toFloat(exec["filledQuantity"])
	filledQty := int64(filledQtyF)
	avgPrice := pending.RefPrice
	if v, ok := toFloat(exec["averageFilledPrice"]); ok && v > 0 {
		avgPrice = v
	}
	commission, _ := toFloat(exec["commission"])
	tax, _ := toFloat(exec["tax"])
	age := time.Now().Unix() - pending.PlacedAt

	switch oStatus {
	case "FILLED", "CANCELED", "REJECTED", "REPLACED", "CANCEL_REJECTED", "REPLACE_REJECTED":
		if pending.Side == "BUY" {
			e.finalizeBuy(st, pending.Symbol, pending.Mode, pending.OrderID, filledQty, avgPrice, commission+tax)
		} else {
			e.finalizeSell(st, pending.Symbol, pending.Reason, filledQty, avgPrice, commission, tax)
		}
		e.store.recordOrderStatus(pending.SignalID, fmt.Sprintf("%s · 체결 %d/%d주", oStatus, filledQty, pending.Qty))
		st.Pending = nil
		return false
	}
	// PENDING / PARTIAL_FILLED 등 진행 중
	if age > 300 {
		e.log(fmt.Sprintf("주문이 5분 넘게 미체결/부분체결 상태라 취소를 요청합니다: %s 상태 %s 체결 %d주",
			pending.OrderID, oStatus, filledQty))
		e.cancelOrder(cfg, accountSeq, pending.OrderID)
	}
	return true
}

// 응답 불명 주문 해결 시도. 반환: true면 신규 주문 금지
func (e *engine) resolveUnknown(cfg *Config, st *State, accountSeq string) bool {
	u := st.Unknown
	if u == nil {
		return false
	}
	open := e.fetchOpenOrders(cfg, accountSeq)
	if open == nil {
		return true
	}
	for _, o := range open {
		if id := toString(o["clientOrderId"]); id != "" && id != u.ClientOrderID {
			continue
		}
		if toString(o["symbol"]) == u.Symbol && toString(o["side"]) == u.Side && toString(o["orderId"]) != "" {
			e.log("상태 불명 주문을 미체결 목록에서 찾았습니다: " + toString(o["orderId"]))
			st.Pending = &PendingOrder{
				SignalID: u.SignalID, OrderID: toString(o["orderId"]), Symbol: u.Symbol, Side: u.Side,
				Qty: u.Qty, Mode: "live", PlacedAt: u.PlacedAt,
				Reason: u.Reason, RefPrice: u.RefPrice, ClientOrderID: u.ClientOrderID,
			}
			st.Unknown = nil
			return true
		}
	}
	holdings := e.fetchHoldings(cfg, accountSeq)
	if holdings == nil {
		return true
	}
	heldQty := holdings[u.Symbol].Qty
	engineQty := int64(0)
	if p := st.findPosition(u.Symbol); p != nil {
		engineQty = p.Qty
	}
	// 엔진 보유분이 없던 종목이면 계좌 평균 매입가가 곧 이 주문의 체결가입니다.
	buyPrice := u.RefPrice
	if avg := holdings[u.Symbol].Avg; engineQty == 0 && avg > 0 {
		buyPrice = avg
	}
	if u.Side == "BUY" && heldQty >= float64(engineQty+u.Qty) {
		e.log("상태 불명 매수가 체결된 것으로 추정합니다(보유 확인): " + e.label(u.Symbol))
		e.finalizeBuy(st, u.Symbol, "live", "", u.Qty, buyPrice, buyPrice*float64(u.Qty)*commissionRate)
		e.store.recordOrderStatus(u.SignalID, "매수 체결 추정 · 보유 확인")
		st.Unknown = nil
		return false
	}
	if u.Side == "SELL" && engineQty > 0 && heldQty <= float64(engineQty-u.Qty) {
		e.log("상태 불명 매도가 체결된 것으로 추정합니다(보유 감소 확인): " + e.label(u.Symbol))
		e.finalizeSell(st, u.Symbol, u.Reason, u.Qty, u.RefPrice, u.RefPrice*float64(u.Qty)*commissionRate, u.RefPrice*float64(u.Qty)*sellTaxRate)
		st.Unknown = nil
		return false
	}
	if time.Now().Unix()-u.PlacedAt > 600 {
		// 일부만 체결된 매수는 버리지 않고 실제 보유 증가분을 포지션으로 편입합니다.
		// 편입하지 않으면 그 주식은 손절·강제 청산 대상에서 빠집니다.
		if partial := int64(heldQty) - engineQty; u.Side == "BUY" && partial > 0 {
			if partial > u.Qty {
				partial = u.Qty
			}
			e.log(fmt.Sprintf("상태 불명 매수의 부분 체결분을 포지션으로 편입합니다: %s %d/%d주", e.label(u.Symbol), partial, u.Qty))
			e.finalizeBuy(st, u.Symbol, "live", "", partial, buyPrice, buyPrice*float64(partial)*commissionRate)
			e.store.recordOrderStatus(u.SignalID, fmt.Sprintf("매수 부분 체결 추정 %d/%d주 · 보유 확인", partial, u.Qty))
		}
		e.alert("order-unknown", "주문 상태가 10분 넘게 불명입니다. 오늘 신규 진입을 중단합니다. 수동 확인 필요: "+
			u.Side+" "+e.label(u.Symbol)+" clientOrderId="+u.ClientOrderID)
		st.Unknown = nil
		st.HaltedDate = time.Now().In(kst).Format("2006-01-02")
		e.store.recordOrderStatus(u.SignalID, "접수 불명 · 당일 신규 진입 중단")
		return false
	}
	return true
}

// 미해결 주문(주 슬롯 + 옮겨 둔 주문)을 모두 정리 시도합니다.
// 반환: 아직 정리되지 않은 주문이 걸린 종목. 비어 있으면 새 주문을 낼 수 있습니다.
func (e *engine) settleOrders(cfg *Config, st *State, accountSeq string) map[string]bool {
	queue := st.Parked
	st.Parked = nil
	if st.Pending != nil || st.Unknown != nil {
		queue = append(queue, &orderSlot{Pending: st.Pending, Unknown: st.Unknown})
	}
	busy := map[string]bool{}
	var left []*orderSlot
	for _, o := range queue {
		st.Pending, st.Unknown = o.Pending, o.Unknown
		if e.resolveUnknown(cfg, st, accountSeq) || e.reconcilePending(cfg, st, accountSeq) {
			slot := &orderSlot{Pending: st.Pending, Unknown: st.Unknown}
			left = append(left, slot)
			busy[slot.symbol()] = true
		}
	}
	st.Pending, st.Unknown = nil, nil
	if len(left) > 0 {
		// 화면과 구버전 호환을 위해 가장 오래된 한 건은 기존 자리에 둡니다.
		st.Pending, st.Unknown = left[0].Pending, left[0].Unknown
		st.Parked = left[1:]
	}
	return busy
}

// 주 슬롯에 남아 있는 미해결 주문을 옮겨 두고 새 주문을 낼 자리를 비웁니다.
func (st *State) parkOrders() {
	if st.Pending != nil || st.Unknown != nil {
		st.Parked = append(st.Parked, &orderSlot{Pending: st.Pending, Unknown: st.Unknown})
		st.Pending, st.Unknown = nil, nil
	}
}

func (e *engine) blockLog(st *State, reason string) {
	if st.LastBlock != reason {
		e.log(reason)
		st.LastBlock = reason
	}
}

// 장외에는 시간당 한 번 실잔고 부족 여부만 알린다. 미해결 주문은 매 틱 별도 대조한다.
func (e *engine) checkRestingHoldings(cfg *Config, st *State, account string, busy map[string]bool, now time.Time) {
	var holdings map[string]holding
	for _, p := range st.positions() {
		if p.Mode != "live" || busy[p.Symbol] {
			continue
		}
		if holdings == nil {
			key := "holdings-" + now.Format("2006010215")
			if _, seen := e.noted.LoadOrStore(key, true); seen {
				return
			}
			holdings = e.fetchHoldings(cfg, account)
			if holdings == nil {
				e.noted.Delete(key)
				return
			}
		}
		if holdings[p.Symbol].Qty < float64(p.Qty) {
			e.alert("holding-short-"+p.Symbol, "장외 보유 확인 · 계좌 수량이 관리 수량보다 적습니다: "+e.label(p.Symbol))
		}
	}
}

// 엔진 1회 실행. source: scheduler|web|admin
func (e *engine) tick(source string) string {
	if !e.tickMu.TryLock() {
		return "다른 엔진 실행이 진행 중이라 건너뜁니다."
	}
	defer e.tickMu.Unlock()
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	if id, ok := strings.CutPrefix(source, "buy-review:"); ok {
		if p := e.store.loadState().PendingDecision; p == nil || p.ID != id {
			return "이미 처리된 검토"
		}
	}
	res := e.tickLocked(source)
	if cfg := e.store.loadConfig(); cfg != nil && cfg.ClientID != "" && cfg.ClientSecret != "" {
		st := e.store.loadState()
		e.refreshSamples(cfg, st)
		if st.LastTickResult != res {
			st.LastTickResult = res
			e.store.saveState(st)
		}
	}
	return res
}

func (e *engine) tickLocked(source string) (resultMessage string) {
	reloadKRX()
	cfg := e.store.loadConfig()
	if cfg != nil && source == "scheduler" {
		e.store.scheduleMorning(cfg.settings(), e.now())
	}
	if cfg == nil {
		if msg := e.store.readFailure("config.json"); msg != "" {
			e.alert("config-unreadable", "config.json을 읽지 못해 엔진 실행을 중단합니다: "+msg)
			return "설정 파일 읽기 실패"
		}
	}
	if cfg == nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return "키가 등록되지 않았습니다."
	}
	set := cfg.settings()
	st := e.store.loadState()
	// 읽지 못한 상태를 빈 상태로 보고 진행하면 보유 포지션이 관리 대상에서 빠지고
	// 그 빈 상태가 저장됩니다. 저장도 주문도 하지 않고 다음 틱에 다시 읽습니다.
	if msg := e.store.readFailure("state.json"); msg != "" {
		e.alert("state-unreadable", "state.json을 읽지 못해 엔진 실행을 중단합니다(저장·주문 없음, 보유 포지션 관리 중지): "+msg)
		return "상태 파일 읽기 실패"
	}
	now := e.now().In(kst)
	today := now.Format("2006-01-02")
	hm := now.Format("15:04")
	session := krxDay(now)
	nowUnix := now.Unix()

	if st.Date != today {
		st.IndexQuotes = nil
		st.IndexFailStreak = 0
		st.IndexWatch = nil
		st.Date = today
		st.Snapshots = map[string][][2]float64{}
		st.TradesToday = 0
		st.StopLossCount = nil
		st.FirstBuy = nil
		st.BuyRetry = nil
		st.StopPlan = nil
		st.DayHigh = nil
		st.Entered = nil
		st.RealizedToday = 0
		st.LastBlock = ""
		st.ExcludedHoldings = nil
		for _, p := range st.positions() {
			e.log("경고: 전일 포지션이 남아 있습니다: " + e.label(p.Symbol) +
				" - 장 시작 후 즉시 청산을 시도합니다.")
		}
	}
	st.LastRun = nowUnix
	mode := set.Mode
	roles := e.store.gptSettings()
	e.pruneWatches(st, roles, set, now)
	if pd := st.PendingDecision; pd != nil && (!validSignal(pd, now, set) || pd.Mode != mode || pd.TwoStage && !set.RequireMuse) {
		e.log("신호 만료 또는 모드 변경으로 판단 종료: " + e.label(pd.Symbol))
		if nowUnix >= pd.ExpiresAt && pd.Mode == mode && time.Unix(pd.CreatedAt, 0).In(kst).Format("2006-01-02") == today {
			st.Cooldown[pd.Symbol] = nowUnix + 1200
		}
		st.PendingDecision, st.Approved = nil, nil
	}

	e.processDecisionFile(st)
	if mode == "off" && st.PendingDecision != nil {
		e.log("거래가 꺼져 있어 Muse 판단 대기 중이던 진입 신호를 취소합니다: " +
			e.label(st.PendingDecision.Symbol))
		st.PendingDecision = nil
		st.Approved = nil
	}
	hasPosition := len(st.positions()) > 0
	if st.ForceClose && !hasPosition {
		st.ForceClose = false
	}
	hasOrders := st.Pending != nil || st.Unknown != nil || len(st.Parked) > 0
	if mode == "off" && !hasPosition && !hasOrders && !st.ForceClose {
		e.store.saveState(st)
		return "거래 꺼짐 상태입니다."
	}

	accountSeq := ""
	needAccount := hasOrders || mode == "live" && session.active(now)
	for _, p := range st.positions() {
		if p.Mode == "live" {
			needAccount = true
		}
	}
	if needAccount {
		accountSeq = e.accountSeq(cfg, st)
		if accountSeq == "" {
			e.store.saveState(st)
			return "계좌를 확인하지 못해 중단합니다."
		}
	}

	// 1) 상태 불명/진행 중 주문 먼저 정리. 정리 전에는 신규 주문 금지.
	// 미해결 주문이 남아 있어도, 그 주문과 무관한 보유 종목의 기계적 청산(손절·강제 청산)은
	// 계속 진행합니다. 신규 진입과 판단 대기형 매도는 주문이 정리될 때까지 하지 않습니다.
	busy := e.settleOrders(cfg, st, accountSeq)
	exitOnly := len(busy) > 0
	if exitOnly {
		waiting := "미체결 주문 대기 중"
		if st.Unknown != nil {
			waiting = "상태 불명 주문 확인 중"
		}
		others := false
		for _, p := range st.positions() {
			if !busy[p.Symbol] {
				others = true
			}
		}
		if !others {
			e.store.saveState(st)
			return waiting
		}
		defer func(waiting string) {
			if resultMessage == "" {
				resultMessage = waiting
			}
		}(waiting)
	}

	// 휴장·개장 전에도 위의 미체결/상태 불명 대조를 수행한다.
	// 전일 잔고와 강제 청산 요청을 유지하고 예상가로 청산하지 않는다.
	hasPosition = len(st.positions()) > 0
	if session.issue != "" {
		e.blockLog(st, session.issue+" · 선정·수집·신규 진입 중단")
	}
	if session.closed != "" || now.Before(session.open) || !now.Before(session.close) {
		msg := session.reason()
		if msg == "" && now.Before(session.open) {
			msg = "정규장 개장 대기 · " + session.open.Format("15:04")
			if !now.Before(session.morning()) {
				e.refreshStockInfo(cfg, today, e.store.museUniverse(today))
				e.prepareLiveUniverse(now, session, set)
				// 읽기 전용 수집기는 직접 토큰을 발급할 수 없다.
				if source == "scheduler" && !now.Before(session.open.Add(-11*time.Minute)) {
					if _, err := e.toss.accessToken(cfg, false); err != nil {
						e.blockLog(st, "개장 전 토큰 갱신 실패")
					}
				}
			}
		}
		if msg == "" {
			msg = "장 마감"
		}
		if hasPosition {
			e.checkRestingHoldings(cfg, st, accountSeq, busy, now)
			if session.closed == "" && !now.Before(session.close) && st.AlertedDate != today {
				for _, pos := range st.positions() {
					e.alert("overnight-"+pos.Symbol, "장이 마감됐는데 포지션이 남아 있습니다: "+e.label(pos.Symbol)+" 다음 거래일 장 시작 후 청산합니다.")
				}
				st.AlertedDate = today
			}
			msg += " · 포지션 보유 중"
		}
		e.store.saveState(st)
		return msg
	}

	// 2) 시세 수집과 스냅샷 축적. 일정 오류 시 기존 보유분만 관리한다.
	var symbols []string
	if session.issue == "" {
		e.refreshStockInfo(cfg, today, e.store.museUniverse(today))
		e.prepareLiveUniverse(now, session, set)
		symbols = e.store.effectiveUniverse(today)
	} else if !hasPosition {
		e.store.saveState(st)
		return session.issue
	}
	addSymbol := func(sym string) {
		for _, s := range symbols {
			if s == sym {
				return
			}
		}
		symbols = append(symbols, sym)
	}
	for _, p := range st.positions() {
		addSymbol(p.Symbol)
	}
	if session.issue == "" {
		if st.PendingDecision != nil {
			addSymbol(st.PendingDecision.Symbol)
		}
		for _, p := range st.Rechecks {
			addSymbol(p.Symbol)
		}
		for _, sig := range e.store.loadSignals() {
			if sig != nil && sig.BE != nil && sig.BE.End == 0 && sig.Date == today {
				addSymbol(sig.Symbol)
			}
		}
		e.store.trackAfter(now, addSymbol, nil, nil)
		if session.basketWindow(now) {
			for sym := range e.store.origins(today) {
				addSymbol(sym)
			}
			if !now.Before(session.force()) {
				var days []basket
				if readJSON(e.store.path("baskets.json"), &days) && len(days) > 0 && days[len(days)-1].Day == today {
					for sym := range days[len(days)-1].Rows {
						addSymbol(sym)
					}
				}
			}
		}
	}
	prices, times := e.fetchPrices(cfg, symbols)
	if len(prices) == 0 && hasPosition {
		var held []string
		for _, p := range st.positions() {
			held = append(held, p.Symbol)
		}
		prices, times = e.fetchPrices(cfg, held)
	}
	if session.issue == "" {
		e.store.sampleDay(now, prices, times)
		e.store.trackAfter(now, nil, prices, times)
		e.store.screenQuotes.record(prices, times, nowUnix)
		if len(st.positions()) > 0 {
			e.store.reviewShadow(st, set, prices, times, now)
		}
		e.store.markReviews(prices, nowUnix, times)
	}

	// 강제 청산(수동·전일 포지션·장 마감 전)은 시세가 없어도 시장가로 내야 합니다.
	// 보유 중에 하루 손실 한도(실현 + 평가손익)에 닿으면 남은 포지션을 모두 정리합니다.
	// 진입할 때만 한도를 보면, 이미 들고 있는 종목의 손절로 한도를 넘길 수 있습니다.
	lossStop := len(st.positions()) > 0 && dailyLossHit(set, st, prices)
	if lossStop {
		e.alert("daily-loss-stop", fmt.Sprintf("하루 손실 한도(-%s원) 도달: 보유 포지션을 모두 청산합니다. 실현 %s원, 평가 포함 %s원",
			fmtNum(float64(set.DailyLossLimit)), fmtNum(st.RealizedToday), fmtNum(st.RealizedToday+unrealizedPnL(st, prices))))
	}
	forcedReason := func(pos *Position) string {
		switch {
		case st.ForceClose:
			return "수동 강제 청산"
		case lossStop:
			return lossLimitReason
		case pos.Date != today:
			return "전일 포지션 청산"
		case !now.Before(session.force()):
			return "장 마감 전 강제 청산"
		}
		return ""
	}
	e.trackSignalQuotes(prices, times, today, hm, nowUnix, lossStop || st.ForceClose)
	forcedDue := false
	for _, pos := range st.positions() {
		if pos.Mode != "paper" && !busy[pos.Symbol] && (forcedReason(pos) != "" || pos.BEHold != nil && nowUnix >= pos.BEHold.Until) {
			forcedDue = true
		}
	}
	noQuotes := len(symbols) > 0 && len(prices) == 0
	if noQuotes && !forcedDue {
		e.store.saveState(st)
		return "시세 조회 실패"
	}
	sessionOpen := session.open.Unix()
	for sym, price := range prices {
		if price <= 0 {
			continue
		}
		// 장 시작 전 값(전일 종가·예상가)이 섞이면 장 초반 '모멘텀'이 시초가 갭으로 계산됩니다.
		// 오늘 정규장 개장 이후에 찍힌 시세만 기록합니다.
		if t := indexTime(map[string]any{"timestamp": times[sym]}); t.IsZero() || t.Unix() < sessionOpen || t.Unix() > nowUnix+2 {
			continue
		}
		snaps := append(st.Snapshots[sym], [2]float64{float64(nowUnix), price})
		kept := snaps[:0]
		for _, pt := range snaps {
			if int64(pt[0]) >= nowUnix-2400 {
				kept = append(kept, pt)
			}
		}
		st.Snapshots[sym] = kept
		if st.DayHigh == nil {
			st.DayHigh = map[string]float64{}
		}
		st.DayHigh[sym] = math.Max(st.DayHigh[sym], price)
	}
	e.logCandidates(st, set, prices, times, now)

	// 3) 보유 포지션 청산 판단 (모드 꺼짐이어도 보유분은 관리).
	// 익절/손절은 포지션별, 강제 청산·전일 청산은 전 포지션 대상입니다.
	// 한 틱에 한 포지션만 청산하고, 청산할 게 없으면 잔여 한도로 추가 진입을 평가합니다.
	if len(st.positions()) > 0 {
		var closePos *Position
		var closePrice, closeRate float64
		var closeQty int64
		closeReason, closeDetail := "", ""
		// 포지션이 사라진 매도 검토만 정리합니다. 기한이 지난 검토는 gateSell이 처리합니다
		// (내부 GPT 모드에서도 판단이 없으면 이익 보호 매도를 기계적으로 실행).
		for _, ps := range st.sells() {
			if st.findPosition(ps.Symbol) == nil {
				st.focusSell(ps.Symbol)
				e.store.updateSignalResult(ps.ID, "expired", 0, false)
				st.PendingSell = nil
				st.restoreSell()
			}
		}
		// 일반 손절이나 강제 청산이 필요한 종목은 본전 관찰 응답보다 먼저 처리한다.
		exitOrder := st.positions()
		if set.BEApply && len(exitOrder) > 1 {
			exitOrder = slices.Clone(exitOrder)
			for i, p := range exitOrder {
				if busy[p.Symbol] {
					continue
				}
				copyPos := *p
				d, _ := evaluateExit(&copyPos, prices[p.Symbol], set)
				if forcedReason(p) != "" || d.Reason == "손절" || d.Reason == trailingRestReason || p.BEHold != nil && p.BEHold.stop(nowUnix, prices[p.Symbol]) != "" {
					exitOrder[0], exitOrder[i] = exitOrder[i], exitOrder[0]
					break
				}
			}
		}
		for _, pos := range exitOrder {
			if busy[pos.Symbol] {
				continue // 이 종목은 정리되지 않은 주문이 있어 새 주문을 내지 않습니다.
			}
			forced := forcedReason(pos)
			price, ok := prices[pos.Symbol]
			if !ok || price <= 0 {
				if forced == "" && pos.BEHold != nil && nowUnix >= pos.BEHold.Until {
					forced = beReason
				}
				if forced == "" || pos.Mode == "paper" {
					e.blockLog(st, "보유 종목 현재가를 받지 못해 청산 판단을 보류합니다: "+e.label(pos.Symbol))
					if pos.Mode != "paper" {
						e.alert("quote-missing-"+pos.Symbol, "보유 종목 현재가를 받지 못해 손절·익절 판단이 멈췄습니다: "+e.label(pos.Symbol))
					}
					continue
				}
				// 시장가 매도는 가격이 필요 없습니다. 기록용 기준가는 최근 관측가, 없으면 진입가를 씁니다.
				price = pos.EntryPrice
				if snaps := st.Snapshots[pos.Symbol]; len(snaps) > 0 && snaps[len(snaps)-1][1] > 0 {
					price = snaps[len(snaps)-1][1]
				}
				e.alert("forced-no-quote-"+pos.Symbol, fmt.Sprintf("시세 없이 %s 주문을 냅니다: %s (기록용 기준가 %s원)",
					forced, e.label(pos.Symbol), fmtNum(price)))
			}
			rate := (price - pos.EntryPrice) / pos.EntryPrice
			reason, detail := forced, ""
			qty := pos.Qty
			var trial *beTrial
			if forced == "" {
				// 익절/손절은 관리 화면에서 고른 매도 방식대로 판정합니다(sell_mode.go).
				dec, note := evaluateExit(pos, price, set)
				fresh := freshRetryQuote(times[pos.Symbol], nowUnix)
				dec = e.enforceBE(pos, set, dec, price, nowUnix, fresh)
				if dec.Reason == beReason && fresh && !exitOnly && !pos.BEUsed {
					trial = newBETrial(pos, set, roles, price, nowUnix)
					if trial != nil {
						trial.Applied = set.BEApply
					}
				}
				if note != "" {
					e.log(note)
				}
				reason, qty, detail = dec.Reason, dec.Qty, dec.Detail
				if reason == "" || qty <= 0 {
					// 익절·트레일링 신호가 난 뒤 가격이 기준 아래로 돌아와도, 진행 중인 검토의
					// 결과(매도 판단·기한 초과)는 반영합니다. 그렇지 않으면 한 번 닿은 익절이 버려집니다.
					for _, ps := range st.sells() {
						if ps.Symbol == pos.Symbol && ps.Reason != periodicReason && ps.Reason != trailingActivationReason &&
							!mechanicalSellReason(ps.Reason) && ps.Qty > 0 && ps.Qty <= pos.Qty {
							reason, qty, detail = ps.Reason, ps.Qty, ps.Detail
						}
					}
				}
			}
			if exitOnly && !mechanicalSellReason(reason) {
				continue // 미해결 주문이 있는 동안에는 판단 대기형 매도를 새로 시작하지 않습니다.
			}
			if reason != "" && qty > 0 && e.gateExit(st, pos, price, qty, reason, detail, set, nowUnix, trial) {
				closePos, closePrice, closeRate, closeReason = pos, price, rate, reason
				closeQty, closeDetail = qty, detail
				break
			}
		}
		if closePos == nil && !exitOnly && !noQuotes {
			if p := e.periodicExit(st, set, prices, now); p != nil {
				closePos, closeQty, closeReason = p, p.Qty, periodicReason
				closePrice = prices[p.Symbol]
				closeRate = closePrice/p.EntryPrice - 1
				closeDetail = st.PendingSell.Detail
			}
		}
		if closePos != nil {
			pos, price, rate, reason := closePos, closePrice, closeRate, closeReason
			sellSignalID := ""
			if ps := st.PendingSell; ps != nil && ps.Symbol == pos.Symbol {
				sellSignalID = ps.ID
				defer func() { e.store.recordOrderStatus(ps.ID, resultMessage) }()
			}
			if closeDetail != "" {
				e.log(fmt.Sprintf("매도 판단(%s, %s): %s %d주, 수익률 %+.2f%% - %s",
					sellModeLabel(set.SellMode), reason, e.label(pos.Symbol), closeQty, rate*100, closeDetail))
			}
			if pos.Mode == "paper" {
				// 모의 체결도 실거래와 같은 비용 가정을 씁니다(costs.go): 불리한 체결가, 수수료, 거래세.
				fill := paperSellPrice(price)
				tax := fill * float64(closeQty) * sellTaxRate
				commission := fill * float64(closeQty) * commissionRate
				e.finalizeSell(st, pos.Symbol, reason+" (모의)", closeQty, fill, commission, tax)
				e.store.saveState(st)
				return "모의 청산 완료: " + e.label(pos.Symbol)
			}
			open := e.fetchOpenOrders(cfg, accountSeq)
			if open == nil {
				e.store.saveState(st)
				e.alert("exit-blocked-"+pos.Symbol, "미체결 주문 조회 실패로 청산 주문("+reason+")을 내지 못했습니다: "+e.label(pos.Symbol))
				return "미체결 확인 실패로 청산 보류"
			}
			// 같은 종목의 미체결 주문만 청산을 막습니다. 계좌에 걸어 둔 다른 종목 주문
			// (수동 지정가 등) 때문에 손절·강제 청산이 멈추면 안 됩니다.
			for _, o := range open {
				if toString(o["symbol"]) == pos.Symbol {
					e.blockLog(st, "같은 종목의 미체결 주문이 있어 청산 주문을 보류합니다: "+e.label(pos.Symbol))
					e.alert("open-order-"+pos.Symbol, "같은 종목의 미체결 주문 때문에 청산 주문("+reason+")을 내지 못하고 있습니다: "+e.label(pos.Symbol))
					e.store.saveState(st)
					return "미체결 주문 존재"
				}
			}
			holdings := e.fetchHoldings(cfg, accountSeq)
			if holdings == nil {
				e.store.saveState(st)
				e.alert("exit-blocked-"+pos.Symbol, "보유 조회 실패로 청산 주문("+reason+")을 내지 못했습니다: "+e.label(pos.Symbol))
				return "보유 확인 실패로 청산 보류"
			}
			heldQty := int64(holdings[pos.Symbol].Qty)
			if heldQty <= 0 {
				if ps := st.PendingSell; ps != nil && ps.Symbol == pos.Symbol {
					e.endPeriodic(st, "cancelled")
				}
				e.closeOpenTrades(pos.Symbol, "수동 매도 추정", pos.Qty, price, 0, 0)
				st.removePosition(pos.Symbol)
				if len(st.positions()) == 0 {
					st.ForceClose = false
				}
				if err := e.store.saveState(st); err != nil {
					e.log("포지션 정리 저장 실패: " + e.label(pos.Symbol) + " - " + err.Error())
					return "포지션 정리 저장 실패"
				}
				e.log("보유 내역에 종목이 없어 포지션 기록을 지웁니다(수동 매도 추정): " + e.label(pos.Symbol))
				return "포지션 기록 정리"
			}
			sellQty := closeQty
			if heldQty < sellQty {
				sellQty = heldQty
			}
			clientOrderID := newClientOrderID()
			// 전송 전에 주문 의도를 '상태 불명'으로 먼저 저장합니다. 전송과 저장 사이에
			// 프로세스가 죽어도 다음 실행의 resolveUnknown이 이 주문을 찾아 정리합니다.
			// 매도는 기록에 실패해도 보냅니다: 청산이 더 급하고, 기록이 없어도 다음 틱의
			// 미체결·보유 수량 확인이 중복 매도를 막습니다.
			st.parkOrders() // 다른 종목의 미해결 주문은 옮겨 두고 계속 추적합니다.
			st.Unknown = &UnknownOrder{
				SignalID: sellSignalID, Symbol: pos.Symbol, Side: "SELL", Qty: sellQty, PlacedAt: nowUnix,
				Reason: reason, RefPrice: price, ClientOrderID: clientOrderID,
			}
			if err := e.store.saveState(st); err != nil {
				e.alert("order-record-save", "매도 주문 기록을 저장하지 못했습니다. 주문은 그대로 보냅니다: "+err.Error())
			}
			e.log(fmt.Sprintf("매도 주문(%s, 수익률 %+.2f%%): %s %d주 시장가",
				reason, rate*100, e.label(pos.Symbol), sellQty))
			orderID, result := e.placeMarketOrder(cfg, accountSeq, pos.Symbol, "SELL", sellQty, clientOrderID)
			switch result {
			case "ok":
				st.Unknown = nil
				st.Pending = &PendingOrder{
					SignalID: sellSignalID, OrderID: orderID, Symbol: pos.Symbol, Side: "SELL", Qty: sellQty,
					Mode: "live", PlacedAt: nowUnix, Reason: reason, RefPrice: price,
					ClientOrderID: clientOrderID,
				}
			case "unknown":
				// 미리 저장한 상태 불명 기록을 유지합니다.
			default:
				st.Unknown = nil
				e.alert("sell-rejected-"+pos.Symbol, "매도 주문("+reason+")이 거부됐습니다. 다음 실행에서 다시 시도합니다: "+e.label(pos.Symbol))
			}
			if err := e.store.saveState(st); err != nil {
				e.alert("order-state-save", "매도 주문 후 상태 저장 실패("+orderStatus("매도", result)+") - 수동 확인 필요: "+
					e.label(pos.Symbol)+" clientOrderId="+clientOrderID+" - "+err.Error())
			}
			return orderStatus("매도", result) + " · " + e.label(pos.Symbol)
		}
		// 청산 조건 없음: 아래 진입 평가로 진행합니다(잔여 한도 추가 진입).
	}
	if exitOnly {
		e.store.saveState(st)
		return "" // 미해결 주문 대기 메시지로 채워집니다.
	}
	if noQuotes {
		e.store.saveState(st)
		return "시세 조회 실패"
	}

	// 4) 신규 진입 판단
	if session.issue != "" {
		e.store.saveState(st)
		return session.issue
	}
	if mode == "off" {
		e.store.saveState(st)
		return "거래 꺼짐 (신규 진입 없음)"
	}
	if st.PendingDecision == nil && len(st.Rechecks) == 0 && !set.entryWindow(e.now(), 0) {
		e.store.saveState(st)
		return "신규 신호 생성 시간(" + session.entryStart(set) + "~" + set.entryEndHM() + ")이 아닙니다."
	}
	if st.HaltedDate == today {
		e.blockLog(st, "주문 상태 불명으로 오늘 신규 진입이 중단된 상태입니다.")
		e.store.saveState(st)
		return "오늘 진입 중단 상태"
	}
	effectiveMaxTrades := set.MaxTrades
	if effectiveMaxTrades > hardMaxTrades {
		effectiveMaxTrades = hardMaxTrades
	}
	if st.TradesToday >= effectiveMaxTrades {
		e.blockLog(st, fmt.Sprintf("하루 최대 거래 횟수(%d회)에 도달해 진입하지 않습니다.", effectiveMaxTrades))
		e.store.saveState(st)
		return "하루 거래 횟수 한도 도달"
	}
	// 실현손실만 보면 손실 중인 포지션을 들고도 계속 진입하게 됩니다. 미실현 손실도 합산합니다
	// (미실현 이익은 확정된 것이 아니라 더하지 않습니다).
	if dayPnL := st.RealizedToday + math.Min(0, unrealizedPnL(st, prices)); dayPnL <= -float64(set.DailyLossLimit) {
		e.blockLog(st, fmt.Sprintf("하루 손실 한도(-%s원)에 도달해 오늘 진입을 중단합니다. 실현 %s원, 미실현 포함 %s원",
			fmtNum(float64(set.DailyLossLimit)), fmtNum(st.RealizedToday), fmtNum(dayPnL)))
		e.store.saveState(st)
		return "하루 손실 한도 도달"
	}
	if set.Budget <= 0 {
		e.store.saveState(st)
		return "투입 한도가 0원입니다."
	}
	if len(st.positions()) >= maxPositions {
		e.blockLog(st, fmt.Sprintf("동시 보유 상한(%d종목)에 도달해 추가 진입하지 않습니다.", maxPositions))
		e.store.saveState(st)
		return "동시 보유 상한 도달"
	}
	// 이번 진입에 쓸 금액 = min(잔여 총 한도, 종목당 상한). costs.go positionLimit 참조.
	remainingBudget := entryBudget(set, st)
	if remainingBudget <= 0 {
		e.blockLog(st, "잔여 투입 한도가 없어 추가 진입하지 않습니다. 투입 합계 "+fmtNum(st.investedAmount())+"원")
		e.store.saveState(st)
		return "잔여 한도 없음"
	}

	universe := e.store.effectiveUniverse(today)
	if len(universe) == 0 && st.PendingDecision == nil && len(st.Rechecks) == 0 {
		e.blockLog(st, "유효한 진입 후보가 없습니다.")
		e.store.saveState(st)
		return "후보 목록 없음"
	}

	// 휴장일 가드: 시세 시각이 오늘이 아니면 진입 금지
	freshToday := false
	for _, t := range times {
		if t == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339, t); err == nil {
			if parsed.In(kst).Format("2006-01-02") == today {
				freshToday = true
				break
			}
		} else if len(t) >= 10 && t[:10] == today {
			freshToday = true
			break
		}
	}
	if !freshToday {
		e.blockLog(st, "오늘 시세가 확인되지 않아 진입하지 않습니다(휴장일 가능).")
		e.store.saveState(st)
		return "오늘 시세 없음"
	}

	// 실계좌의 별도 보유분은 매수 후보에서만 제외한다. 청산 및 가격 추적 대상은 유지한다.
	if mode == "live" {
		holdings := e.fetchHoldings(cfg, accountSeq)
		if holdings == nil {
			e.blockLog(st, "보유 확인 실패로 진입 보류")
			e.store.saveState(st)
			return "보유 확인 실패로 진입 보류"
		}
		// 이전 버전의 후보군 전체 차단 메시지가 계속 표시되지 않도록 정리한다.
		if strings.HasPrefix(st.LastBlock, "엔진이 관리하지 않는 후보군 종목을 보유 중이라") {
			st.LastBlock = ""
		}
		var excluded []string
		universe = slices.DeleteFunc(universe, func(sym string) bool {
			if holdings[sym].Qty <= 0 || st.findPosition(sym) != nil {
				return false
			}
			excluded = append(excluded, sym)
			return true
		})
		if !slices.Equal(excluded, st.ExcludedHoldings) {
			st.ExcludedHoldings = excluded
			if len(excluded) > 0 {
				e.log("계좌 기존 보유 종목만 매수 후보에서 제외: " + strings.Join(excluded, ", "))
			} else {
				e.log("계좌 기존 보유로 제외된 매수 후보 없음")
			}
		}
		if pd := st.PendingDecision; pd != nil && slices.Contains(excluded, pd.Symbol) {
			e.store.recordOrderStatus(pd.ID, "계좌 기존 보유로 매수 제외: "+e.label(pd.Symbol))
			st.PendingDecision, st.Approved = nil, nil
		}
	} else {
		st.ExcludedHoldings = nil
	}
	e.observeDenied(cfg, st, prices, times, nowUnix)
	e.processWatches(st, roles, set, universe, nowUnix, true)
	// 4-1) 주도 모델 판단 대기 중인 신호 처리
	if st.PendingDecision != nil {
		pd := st.PendingDecision
		nowUnix = e.now().Unix()
		if nowUnix >= pd.ExpiresAt {
			st.Cooldown[pd.Symbol] = nowUnix + 1200
			st.PendingDecision, st.Approved = nil, nil
			e.log("판단 만료: " + e.label(pd.Symbol))
			e.store.saveState(st)
			return "판단 만료"
		}
		if e.reentryBlocked(st, set, mode, pd.Symbol) {
			st.PendingDecision, st.Approved = nil, nil
			e.store.saveState(st)
			return "당일 재진입 제한: " + pd.Symbol
		}
		if pd.Mode != mode || !slices.Contains(universe, pd.Symbol) {
			e.log("거래 모드 또는 후보 변경으로 판단 대기 신호를 취소합니다: " + e.label(pd.Symbol))
			st.PendingDecision = nil
			st.Approved = nil
			e.store.saveState(st)
			return "모드 또는 후보 변경으로 대기 신호 취소"
		}
		if !positive(prices[pd.Symbol]) || !freshRetryQuote(times[pd.Symbol], nowUnix) {
			e.blockLog(st, "종목 시세 누락 또는 지연 · 유효기간 내 재확인: "+pd.Symbol)
			e.store.saveState(st)
			return "현재가 재확인 대기"
		}
		if pd.Round > 0 {
			_, _, ok := retryPrice(st, pd, set, roles.retryPolicy(), prices[pd.Symbol], nowUnix)
			if !ok || !freshRetryQuote(times[pd.Symbol], nowUnix) {
				st.PendingDecision, st.Approved = nil, nil
				e.finishWatch(st, pd, "승인 후 가격·시세 재검증 실패", nowUnix)
				e.store.saveState(st)
				return "재판단 진입 조건 이탈"
			}
		}
		if !pd.V2 || nowUnix-pd.CreatedAt > 60 {
			if pd.V2 {
				e.store.buys().Update(keyFor(*pd), func(r *br.Pair) error {
					if !r.Claimed {
						r.Improved = br.Decision{Action: br.Recheck, Reason: "만료 · 새 신호 필요"}
					}
					return nil
				})
			}
			e.store.recordOrderStatus(pd.ID, "당일 추세 신호 만료 · 새 신호 필요")
			st.PendingDecision, st.Approved = nil, nil
			e.store.saveState(st)
			return "당일 추세 신호 만료"
		}
		review, err := e.store.buys().Lookup(keyFor(*pd))
		if err != nil || review.Claimed {
			st.PendingDecision, st.Approved = nil, nil
			e.store.saveState(st)
			return "판정 누락 또는 중복"
		}
		if review.Panel.Action == "" {
			e.store.saveState(st)
			return "당일 추세 검토 대기"
		}
		approved := st.Approved != nil && st.Approved.ID == pd.ID
		if pd.TwoStage || e.store.gptSettings().internal() {
			approved = false
			switch action := e.store.reviewAction(pd, nowUnix); action {
			case "approve":
				approved = true
			case "reject", "cancel":
				reason := "주도 모델 검토 종료"
				if r := e.store.comparisons().find(pd.ID); r != nil {
					if roles.internal() {
						reason = roles.pick(r, nowUnix).Reason
					} else {
						reason = r.MuseReason
					}
				}
				e.finishBuyReview(st, pd, action, reason, nowUnix)
				st.PendingDecision, st.Approved = nil, nil
				st.Cooldown[pd.Symbol] = nowUnix + 1800
				if rejectIsIndexRelated(pd, "", set) {
					markIndexWatch(st, pd.Symbol, pd.Market, time.Now())
				}
				e.store.saveState(st)
				return "주도 모델 검토 종료 · 진입 보류"
			default:
				e.store.saveState(st)
				return e.store.signalProgress(pd)
			}
		} else if !approved && set.RequireMuse {
			e.store.startReview(*pd, nowUnix)
			switch e.store.backupAction(pd, nowUnix) {
			case "approve":
				approved = true
				e.log("GPT 백업 승인 반영 (" + mode + "): " + pd.Symbol)
			case "reject":
				e.finishBuyReview(st, pd, "reject", "백업 모델 거절", nowUnix)
				st.PendingDecision, st.Approved = nil, nil
				st.Cooldown[pd.Symbol] = nowUnix + 1800
				if rejectIsIndexRelated(pd, "", set) {
					markIndexWatch(st, pd.Symbol, pd.Market, time.Now())
				}
				e.store.saveState(st)
				return "GPT 백업 거절"
			}
		}
		if approved {
			defer func() { e.store.finishBuyAttempt(keyFor(*pd), resultMessage) }()
			reason := "기존 필수 승인 통과"
			if row := e.store.comparisons().find(pd.ID); row != nil {
				if roles.internal() {
					reason = roles.pick(row, nowUnix).Reason
				} else if row.MuseReason != "" {
					reason = row.MuseReason
				}
			}
			if err := e.finishBuyReview(st, pd, "approve", reason, nowUnix); err != nil {
				st.PendingDecision, st.Approved = nil, nil
				e.store.saveState(st)
				return "판정 저장 실패"
			}
			st.PendingDecision = nil
			st.Approved = nil
			if review.Panel.Action != br.Buy {
				if review.Panel.Action == br.Reject {
					st.Cooldown[pd.Symbol] = max(st.Cooldown[pd.Symbol], nowUnix+1800)
				} else if review.Panel.Action == br.Recheck {
					st.Cooldown[pd.Symbol] = max(st.Cooldown[pd.Symbol], nowUnix+180)
				}
				e.store.saveState(st)
				return "역할 검토 보류 · " + review.Panel.Reason
			}
			price, ok := prices[pd.Symbol]
			if !ok || price <= 0 || !freshRetryQuote(times[pd.Symbol], nowUnix) {
				e.log("승인된 신호의 현재가를 받지 못해 진입하지 않습니다: " + e.label(pd.Symbol))
				e.store.saveState(st)
				return "승인 신호 시세 없음"
			}
			// 재검증: 신호 가격에서 너무 벗어났거나 30분 평균 아래로 꺾였으면 진입하지 않습니다.
			sum30, cnt30 := 0.0, 0
			for _, pt := range st.Snapshots[pd.Symbol] {
				if int64(pt[0]) >= nowUnix-1800 {
					sum30 += pt[1]
					cnt30++
				}
			}
			avg30 := price
			if cnt30 > 0 {
				avg30 = sum30 / float64(cnt30)
			}
			drift := (price - pd.Price) / pd.Price
			if math.Abs(drift) > set.approvalDrift() || price < avg30*0.998 {
				e.log(fmt.Sprintf("승인 후 재검증 실패로 진입하지 않습니다: %s 신호가 %s원, 현재가 %s원 (%+.2f%%), 30분 평균 %s원",
					e.label(pd.Symbol), fmtNum(pd.Price), fmtNum(price), drift*100, fmtNum(avg30)))
				st.Cooldown[pd.Symbol] = nowUnix + 600
				e.store.saveState(st)
				return "승인 후 재검증 실패"
			}
			if _, ok := e.checkIndex(cfg, st, pd.Symbol, pd.Market, pd.ExpiresAt); !ok {
				e.store.saveState(st)
				return "승인 후 지수 재검증 보류"
			}
			// 진입 직전 거래량 확인과 변동성 연동 손절 폭 결정(protect.go). 지표가 없으면 건너뜁니다.
			q := e.store.latestIndicators(pd.Symbol, time.Now().Unix())
			if q == nil {
				q = pd.Indicators
			}
			if pd.OpeningExtension && (!set.openingExtension(nowUnix, pd.Avg30Deviation) || !openingIndicators(q, nowUnix, set) || (price-avg30)/avg30 > openingDevCap) {
				e.store.saveState(st)
				return "개장 조건부 이격 재검증 미달"
			}
			if _, low := lowVolatility(set, q); low || set.minAtrPct() > 0 && (q == nil || !positive(q.Values["atr_pct"])) {
				e.store.saveState(st)
				return "승인 후 ATR 미달 또는 누락"
			}
			if msg, ok := e.prepareEntry(st, set, pd.Symbol, q, nowUnix); !ok {
				e.store.saveState(st)
				return msg
			}
			e.log(fmt.Sprintf("승인 신호 재검증 통과: %s 현재가 %s원", e.label(pd.Symbol), fmtNum(price)))
			result := e.executeEntry(cfg, st, set, accountSeq, pd.Symbol, price, mode, pd.ExpiresAt, *pd)
			if st.Pending != nil {
				st.Pending.SignalID = pd.ID
			}
			if st.Unknown != nil {
				st.Unknown.SignalID = pd.ID
			}
			e.store.saveState(st)
			return result
		}
		e.store.saveState(st)
		remainMin := int64(math.Ceil(float64(pd.ExpiresAt-nowUnix) / 60))
		if remainMin < 0 {
			remainMin = 0
		}
		return fmt.Sprintf("Muse 판단 대기 중: %s (%d분 남음)", e.label(pd.Symbol), remainMin)
	}

	// 4-1-1) 지수 회복 재신호: 급락 구간 거절/억제 종목의 쿨다운을
	// 지수 회복 방향이 확인되면 풀어 이번 틱 신호 평가에 포함시킵니다.
	if !set.entryWindow(e.now(), 0) {
		e.store.saveState(st)
		return "신규 신호 생성 시간 종료"
	}
	e.releaseIndexWatches(cfg, st, e.now().In(kst))

	// 4-2) 신호 계산: 최근 15분 모멘텀 + 30분 평균 위
	failed := map[string]bool{}
	if !set.AllowFailedSignal {
		failed = failedSignals(e.store.loadSignals(), today)
	}
	var found []entrySignal
	for _, sym := range universe {
		quoteAt := indexTime(map[string]any{"timestamp": times[sym]}).Unix()
		if quoteAt < nowUnix-10 || quoteAt > nowUnix+2 || quoteAt/60 != nowUnix/60 {
			continue
		}
		price, ok := prices[sym]
		if !ok || price <= 0 {
			continue
		}
		if st.findPosition(sym) != nil {
			continue // 이미 보유 중인 종목은 중복 진입하지 않습니다
		}
		momentum, avg30, eligible := entryMetrics(st.Snapshots[sym], price, nowUnix, set)
		if !eligible {
			continue
		}
		if st.FirstBuy == nil {
			st.FirstBuy = map[string]br.Point{}
		}
		if st.FirstBuy[mode+sym].At == 0 {
			st.FirstBuy[mode+sym] = br.Point{At: nowUnix, Price: price}
		}
		if st.watching(sym) || st.Cooldown[sym] > nowUnix || e.reentryBlocked(st, set, mode, sym) || stopLossReentryBlocked(st, sym, set) {
			continue
		}
		deviation := (price - avg30) / avg30
		if deviation > set.avg30DeviationCap() && !set.openingExtension(nowUnix, deviation) {
			// 이격 상한 초과: 고점 추격 진입 억제. 같은 종목 반복 로그는 blockLog로 1회만.
			e.blockLog(st, fmt.Sprintf("진입 신호 억제: %s 30분 평균 이격 %+.2f%%가 상한 %.2f%%를 초과해 신호를 내지 않습니다",
				e.label(sym), deviation*100, set.avg30DeviationCap()*100))
			continue
		}
		if tr, known := trendChange(st.Snapshots[sym], price, nowUnix); !set.AllowReversalSignal && known && tr < 0 {
			// 하락 중 반등: 최근 12분은 올랐지만 30분 전보다는 낮습니다. 같은 종목 안내는 10분에 한 번만 남깁니다.
			e.noteOnce(fmt.Sprintf("reversal:%s:%d", sym, nowUnix/600), fmt.Sprintf("진입 신호 억제: %s 15분 모멘텀 %+.2f%%이지만 30분 전보다 %.2f%% 낮아 하락 중 반등으로 보고 신호를 내지 않습니다",
				e.label(sym), momentum*100, -tr*100))
			continue
		}
		if failed[sym] {
			e.noteOnce("failed:"+today+":"+sym, fmt.Sprintf("진입 신호 차단: %s 오늘 앞선 신호가 가상 손절로 끝나 당일에는 신호를 다시 내지 않습니다", e.label(sym)))
			continue
		}
		found = append(found, entrySignal{id: "dec" + now.Format("060102150405") + randomHex(3), at: nowUnix, symbol: sym, price: price, momentum: momentum, avg30: avg30, deviation: deviation})
	}
	if len(found) == 0 {
		e.store.saveState(st)
		return "진입 신호 없음"
	}
	names := e.store.candidateNames()
	best, metrics, index, pair := e.screenBuys(cfg, st, set, found, names, mode, remainingBudget, now)
	if best == nil {
		e.store.saveState(st)
		return "진입 신호 없음 (변동성·거래량·추세 조건 미달)"
	}

	qtyEst := int64(math.Floor(remainingBudget * 0.995 / best.price))
	if qtyEst < 1 {
		e.blockLog(st, "신호 종목 가격이 잔여 한도("+fmtNum(remainingBudget)+"원)보다 비싸 진입하지 않습니다: "+e.label(best.symbol))
		e.store.saveState(st)
		return "잔여 한도 초과 종목"
	}
	sigMsg := fmt.Sprintf("진입 신호: %s 현재가 %s원, 15분 모멘텀 %+.2f%%, 30분 평균 %s원 (이격 %+.2f%%, 보유 %d종목, 잔여 한도 %s원)",
		e.label(best.symbol), fmtNum(best.price), best.momentum*100, fmtNum(best.avg30), best.deviation*100,
		len(st.positions()), fmtNum(remainingBudget))

	if pair.Data.Signal.OpeningExtension {
		sigMsg += " · 개장 조건부 이격 심사(1.5% 이내)"
	}
	sigMsg += fmt.Sprintf(" · %s %+.2f%%, 저점 대비 회복 %.2f%%p", index.Symbol, index.ChangeRate, index.RecoveryPP)
	if index.Trend15mRate != nil {
		sigMsg += fmt.Sprintf(", 15분 변화 %+.2f%%", *index.Trend15mRate)
	} else {
		sigMsg += ", 15분 변화 미확인"
	}
	st.LastSignalAt = nowUnix
	st.LastSignalSym = best.symbol
	st.LastSignalMsg = sigMsg
	e.log(sigMsg)

	sigID := best.id
	final := ""
	if !set.reviewBuys() {
		final = "mechanical"
	}
	if !e.recordSignal(&SignalRecord{
		FinalDecision: final,
		Reason:        fmt.Sprintf("15분 모멘텀 %s · 30분 평균 %s원보다 %.2f%% 높음 · %s %s (저점 대비 %+.2f%%p 회복) · 후보 중 모멘텀 최상위", pctString(best.momentum), fmtNum(best.avg30), best.deviation*100, index.Symbol, pctValueString(index.ChangeRate), index.RecoveryPP),
		Indicators:    metrics, Mode: mode, EntryID: sigID,
		ID:             sigID,
		Date:           today,
		Symbol:         best.symbol,
		Name:           names[best.symbol],
		Side:           "BUY",
		SignalPrice:    best.price,
		Momentum:       best.momentum,
		Avg30:          best.avg30,
		Avg30Deviation: best.deviation,
		CreatedAt:      nowUnix,
		Outcome:        "PENDING",
		QtyEst:         qtyEst,
	}) {
		e.store.saveState(st)
		return "매수 신호 저장 실패"
	}

	if set.reviewBuys() {
		reviewCfg := e.store.gptSettings()
		st.PendingDecision = &PendingDecision{V2: true, OpeningExtension: pair.Data.Signal.OpeningExtension,
			Indicators: metrics,
			// The review revision binds a signal to the model roles in force at creation.
			TwoStage: reviewCfg.Key != "" && len(reviewCfg.reviewModels()) > 0, ReviewRevision: reviewCfg.Revision,
			Market: index.Symbol, IndexChangeRate: index.ChangeRate, IndexRecoveryPP: index.RecoveryPP,
			IndexTrend15m: index.Trend15mRate, IndexFetchedAt: index.FetchedAt,
			ID:             sigID,
			Symbol:         best.symbol,
			Name:           names[best.symbol],
			Price:          best.price,
			Momentum:       best.momentum,
			Avg30:          best.avg30,
			Avg30Deviation: best.deviation,
			QtyEst:         qtyEst,
			Mode:           mode,
			CreatedAt:      nowUnix,
			ExpiresAt:      nowUnix + decisionWaitSeconds,
		}
		e.log("주도 모델 판단 대기 시작: " + e.label(best.symbol) + " (60초 이내 승인·시세 재확인 필요)")
		if e.store.saveState(st) == nil {
			e.store.startReview(*st.PendingDecision, nowUnix)
			if reviewCfg.Key != "" && len(reviewCfg.reviewModels()) > 0 {
				go e.panelBuy(reviewCfg, *st.PendingDecision, pair.Data)
			} else {
				e.store.buys().Update(pair.Data.Signal, func(r *br.Pair) error {
					r.Panel = br.Decision{Action: br.Recheck, Reason: "역할 모델 미설정"}
					r.Improved = r.Panel
					return nil
				})
			}
		}
		return "주도 모델 판단 대기 시작: " + e.label(best.symbol)
	}

	// 모델 판단 없이 진입: 승인 후 진입과 같은 거래량 확인·변동성 연동 손절을 적용합니다.
	e.log("모델 판단 없이 신호대로 진입합니다: " + e.label(best.symbol))
	result, ok := e.prepareEntry(st, set, best.symbol, metrics, nowUnix)
	if ok {
		result = e.executeEntry(cfg, st, set, accountSeq, best.symbol, best.price, mode, 0, PendingDecision{V2: true, ID: sigID, Symbol: best.symbol, Mode: mode, Price: best.price, Avg30: best.avg30, CreatedAt: nowUnix})
		if st.Pending != nil && st.Pending.Symbol == best.symbol {
			st.Pending.SignalID = sigID
		}
		if st.Unknown != nil && st.Unknown.Symbol == best.symbol {
			st.Unknown.SignalID = sigID
		}
	}
	e.store.saveState(st)
	e.store.finishBuyAttempt(pair.Data.Signal, result)
	return result
}

// 진입 실행 (기계적 진입 또는 Muse 승인 후 재검증 통과 시). 호출자가 saveState 합니다.
// 수량은 잔여 한도(총 한도 - 보유 투입액 합계) 안에서만 계산합니다.
func (e *engine) executeEntry(cfg *Config, st *State, set TradingSettings, accountSeq string, symbol string, price float64, mode string, deadline int64, signal ...PendingDecision) string {
	if e.reentryBlocked(st, set, mode, symbol) {
		return "당일 재진입 제한: " + symbol
	}
	if st.findPosition(symbol) != nil {
		return "이미 보유 중인 종목이라 중복 진입하지 않습니다: " + e.label(symbol)
	}
	if len(st.positions()) >= maxPositions {
		return "동시 보유 상한 도달"
	}
	// 매수 직전에도 다시 확인한다. 승인 신호는 설정 종료 시각 뒤에도 기한 내에 유효할 수 있다.
	canBuy := func() bool {
		reloadKRX()
		at := e.now().In(kst)
		return at.Format(time.DateOnly) == st.Date && set.entryWindow(at, deadline)
	}
	if !canBuy() {
		return "KRX 거래 일정으로 신규 매수 차단"
	}
	refresh := func() error {
		if len(signal) != 1 || !signal[0].V2 || signal[0].Symbol != symbol || signal[0].Mode != mode {
			return fmt.Errorf("당일 검증 신호 누락")
		}
		fresh, err := e.verifyBuy(cfg, st, set, signal[0])
		if err != nil {
			return err
		}
		price = fresh
		return nil
	}
	remainingBudget := entryBudgetFor(set, st, st.StopPlan[symbol])
	// 시장가 체결가가 신호 가격보다 높아져도 한도를 넘지 않도록 0.5% 버퍼를 둡니다.
	qty := int64(math.Floor(remainingBudget * 0.995 / price))
	if qty < 1 {
		return "잔여 한도 초과 종목"
	}

	if mode == "paper" {
		if err := refresh(); err != nil {
			return err.Error()
		}
		qty = int64(math.Floor(remainingBudget * .995 / price))
		if qty < 1 || !canBuy() {
			return "모의 진입 한도 또는 시간 초과"
		}
		// 모의 체결도 실거래와 같은 비용 가정을 씁니다(costs.go): 불리한 체결가와 매수 수수료.
		fill := paperBuyPrice(price)
		e.finalizeBuy(st, symbol, "paper", "", qty, fill, fill*float64(qty)*commissionRate)
		e.log(fmt.Sprintf("모의 매수: %s %d주 @ %s원 (실제 주문 없음, 비용 가정 반영)", e.label(symbol), qty, fmtNum(fill)))
		return "모의 매수 완료"
	}

	// 실거래 진입 전 최종 확인: 미체결, 보유, 매수가능금액
	open := e.fetchOpenOrders(cfg, accountSeq)
	if open == nil {
		return "미체결 확인 실패로 진입 보류"
	}
	if len(open) > 0 {
		e.blockLog(st, "미체결 주문이 있어 진입하지 않습니다.")
		return "미체결 주문 존재"
	}
	holdings := e.fetchHoldings(cfg, accountSeq)
	if holdings == nil {
		return "보유 확인 실패로 진입 보류"
	}
	// 신호 발생 뒤 수동 매수가 있었을 수 있어 주문 대상만 다시 검사한다.
	if holdings[symbol].Qty > 0 {
		reason := "계좌 기존 보유로 매수 제외: " + e.label(symbol)
		e.blockLog(st, reason)
		return reason
	}
	buyingPower, ok := e.fetchBuyingPower(cfg, accountSeq)
	if !ok {
		return "매수가능금액 확인 실패로 진입 보류"
	}
	if err := refresh(); err != nil {
		return err.Error()
	}
	spendCap := math.Min(math.Floor(remainingBudget*0.995), math.Floor(buyingPower*0.99))
	qty = int64(math.Floor(spendCap / price))
	if qty < 1 || st.investedAmount()+float64(qty)*price > hardBudgetCap {
		e.blockLog(st, "매수가능금액이 부족해 진입하지 않습니다. 매수가능 "+fmtNum(buyingPower)+"원")
		return "매수가능금액 부족"
	}

	nowUnix := e.now().Unix()
	clientOrderID := newClientOrderID()
	// 전송 전에 주문 의도를 '상태 불명'으로 먼저 저장합니다. 전송과 저장 사이에
	// 프로세스가 죽어도 다음 실행의 resolveUnknown이 이 주문을 찾아 정리합니다.
	// 매수는 기록에 실패하면 보내지 않습니다(기록 없는 체결은 손절·청산 대상에서 빠집니다).
	st.Unknown = &UnknownOrder{
		SignalID: signal[0].ID, Symbol: symbol, Side: "BUY", Qty: qty, PlacedAt: nowUnix,
		Reason: "진입", RefPrice: price, ClientOrderID: clientOrderID,
	}
	if err := e.store.saveState(st); err != nil {
		st.Unknown = nil
		e.alert("order-record-save", "매수 주문 기록을 저장하지 못해 주문을 보내지 않습니다: "+e.label(symbol)+" - "+err.Error())
		return "주문 기록 저장 실패로 진입 보류"
	}
	if !canBuy() {
		st.Unknown = nil
		return "KRX 거래 일정 변경으로 매수 미전송"
	}
	e.log(fmt.Sprintf("매수 주문: %s %d주 시장가, 예상 금액 %s원",
		e.label(symbol), qty, fmtNum(float64(qty)*price)))
	last, err := e.store.buys().Lookup(keyFor(signal[0]))
	sent := e.now().Unix()
	if err != nil || !last.Claimed || last.Verify(last.Quote, sent, true).Action != br.Buy || !openingDispatchOK(set, signal[0], last, last.Quote.Price, sent) {
		st.Unknown = nil
		if err == nil {
			e.store.buys().Update(keyFor(signal[0]), func(r *br.Pair) error {
				r.Improved = r.Verify(r.Quote, sent, true)
				if r.Improved.Action == br.Buy {
					r.Improved = br.Decision{Action: br.Wait, Reason: "전송 직전 조건부 이격 심사 만료"}
				}
				return nil
			})
		}
		return "주문 전송 직전 판정 만료 또는 누락"
	}
	orderID, result := e.placeMarketOrder(cfg, accountSeq, symbol, "BUY", qty, clientOrderID)
	if err := e.store.buys().Update(keyFor(signal[0]), func(r *br.Pair) error { r.SentAt = sent; return nil }); err != nil {
		e.log(err.Error())
	}
	switch result {
	case "ok":
		st.Unknown = nil
		st.Pending = &PendingOrder{
			OrderID: orderID, Symbol: symbol, Side: "BUY", Qty: qty, Mode: "live",
			PlacedAt: nowUnix, Reason: "진입", RefPrice: price, ClientOrderID: clientOrderID,
		}
	case "unknown":
		// 미리 저장한 상태 불명 기록을 유지합니다.
	default:
		st.Unknown = nil
		st.Cooldown[symbol] = nowUnix + 600
		e.log("매수 주문이 거부됐습니다. 해당 종목은 10분간 재진입하지 않습니다.")
	}
	return orderStatus("매수", result) + " · " + e.label(symbol)
}

func orderStatus(side, result string) string {
	switch result {
	case "ok":
		return side + " 주문 접수 · 체결 대기"
	case "rejected":
		return side + " 주문 거절"
	default:
		return side + " 접수 여부 불명 · 중복 주문 차단"
	}
}
func (s *store) recordOrderStatus(id, status string) {
	if id == "" || status == "" {
		return
	}
	s.engineLog("주문 경로 " + id + " · " + status)
	rows := s.loadSignals()
	for _, sig := range rows {
		if sig != nil && sig.ID == id {
			sig.OrderStatus = status
			if s.saveSignals(rows) != nil {
				s.engineLog("주문 상태 기록 실패 " + id)
			}
			return
		}
	}
}
func (e *engine) recordSignal(sig *SignalRecord) bool {
	if sig == nil || sig.Symbol == "" || sig.SignalPrice <= 0 {
		return false
	}
	signals := e.store.loadSignals()
	if sig.Side == "BUY" {
		sig.Origin = e.store.origins(sig.Date)[sig.Symbol]
		sig.Strict, sig.StrictNote = strictVerdict(sig.Indicators, strictMinRS15, strictMinVsVWAP)
		label := map[string]string{"pass": "통과", "fail": "미통과", "unknown": "판정 불가"}[sig.Strict]
		msg := fmt.Sprintf("강화 조건 모의 판정(진입에는 영향 없음): %s %s", e.label(sig.Symbol), label)
		if sig.StrictNote != "" {
			msg += " - " + sig.StrictNote
		}
		e.log(msg)
	} else if sig.FinalDecision == "hold" {
		sig.Follow = &followUp{At: sig.CreatedAt, Base: sig.SignalPrice}
	}
	if sig.FinalDecision != "" {
		sig.DecisionAt = sig.CreatedAt
	}
	signals = append(signals, sig)
	return e.store.saveSignals(signals) == nil
}

// 대기 중인 시그널의 이후 가격 변동을 추적해 익절(+2%)/손절(-1.2%)/장마감(EOD) 결과를 기록합니다.
func (e *engine) updatePendingSignals(prices map[string]float64, today, hm string, nowUnix int64) {
	e.trackSignalQuotes(prices, nil, today, hm, nowUnix, false)
}
func (e *engine) trackSignalQuotes(prices map[string]float64, times map[string]string, today, hm string, nowUnix int64, force bool) {
	signals := e.store.loadSignals()
	if len(signals) == 0 {
		return
	}
	set := e.store.tradingSettings()
	forceHM := krxDay(time.Unix(nowUnix, 0)).force().Format("15:04")
	e.store.recordSignalPaths(signals, prices, today, hm, nowUnix)
	changed := false
	for _, sig := range signals {
		if sig == nil {
			continue
		}
		if b := sig.BE; b != nil && b.End == 0 {
			at := indexTime(map[string]any{"timestamp": times[sig.Symbol]}).Unix()
			var r *comparison
			if b.Verdict == "" {
				r = e.store.comparisons().find(sig.ID)
			}
			b.advance(r, sig, nowUnix, prices[sig.Symbol], at, force || hm >= forceHM)
			changed = true
		}
		if sig.Outcome != "PENDING" || sig.SignalPrice <= 0 {
			continue
		}
		if sig.Date != today {
			sig.Outcome = "EOD"
			sig.OutcomeTime = nowUnix
			changed = true
			continue
		}
		price, ok := prices[sig.Symbol]
		if !ok || price <= 0 {
			continue
		}
		rate := (price - sig.SignalPrice) / sig.SignalPrice
		if rate > sig.MaxFavRate {
			sig.MaxFavRate = rate
			changed = true
		}
		if rate < sig.MaxAdvRate {
			sig.MaxAdvRate = rate
			changed = true
		}
		switch {
		case rate >= set.takeProfitRate():
			sig.Outcome = "TP"
			sig.OutcomePrice = price
			sig.OutcomeTime = nowUnix
			sig.OutcomeRate = rate
			changed = true
		case rate <= set.stopLossRate():
			sig.Outcome = "SL"
			sig.OutcomePrice = price
			sig.OutcomeTime = nowUnix
			sig.OutcomeRate = rate
			changed = true
		case hm >= forceHM:
			sig.Outcome = "EOD"
			sig.OutcomePrice = price
			sig.OutcomeTime = nowUnix
			sig.OutcomeRate = rate
			changed = true
		}
	}
	if changed {
		e.store.saveSignals(signals)
	}
}

// 틱 패닉이 스케줄러를 죽이지 않도록 복구하고 로그에 남깁니다.
// (패닉이 프로세스 전체를 죽이면 systemd 재시작 루프가 되지만,
//
//	틱 내부에서 복구하면 다음 분 틱부터 정상 동작을 이어갈 수 있습니다.)
func (e *engine) tickSafe(source string) (res string) {
	defer func() {
		if r := recover(); r != nil {
			res = fmt.Sprintf("엔진 틱 패닉 복구: %v", r)
			e.alert("tick-panic", res+" - 다음 틱에서 다시 시도합니다")
		}
	}()
	return e.tick(source)
}

func (e *engine) runScheduler() {
	// 시작 직후 한 번, 이후 매분 정각 근처에 실행.
	// 신호가 없는 시간에도 엔진이 살아 있음을 확인할 수 있도록
	// 시작 직후와 10분 간격으로 하트비트 로그를 남깁니다.
	time.Sleep(5 * time.Second)
	res := e.tickSafe("scheduler")
	go e.store.observeReplay(time.Now().In(kst))
	e.log("엔진 스케줄러 시작: 첫 틱 결과 - " + res)
	lastBeat := time.Now()
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute + 2*time.Second)
		time.Sleep(time.Until(next))
		res = e.tickSafe("scheduler")
		go e.store.observeReplay(time.Now().In(kst))
		if time.Since(lastBeat) >= 10*time.Minute {
			e.log("엔진 하트비트: 스케줄러 정상 작동 중, 최근 틱 결과 - " + res)
			lastBeat = time.Now()
		}
	}
}
