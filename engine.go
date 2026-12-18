package main

// 자동매매 엔진. 서버 프로세스 안에서 1분마다 틱이 돕니다.
// 안전 원칙: 기본 꺼짐, 총 투입 2,000만 원 하드캡(전 포지션 합산), 동시 보유 최대 3종목,
// 하루 거래/손실 제한, 익절 +2% / 손절 -1.2%(포지션별, 매도 방식은 sell_mode.go) / 15:15 전 포지션 강제 청산(오버나잇 금지),
// 미체결·상태 불명 시 신규 주문 금지. 고가 종목 1주를 사고 남은 한도로 다른 종목에 추가 진입할 수 있습니다.
// 진입 신호 시 Muse 판단을 최대 20분 기다리며, 손절/익절/강제 청산은 판단과 무관하게 기계적으로 실행됩니다.

import (
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type engine struct {
	clock       func() time.Time
	sampleLocks sync.Map
	retryBusy   map[string]bool // guarded by store.mu
	quantMu     sync.Mutex
	volumes     sync.Map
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
			if validSignal(pending, time.Now()) {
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
			st.Cooldown[pending.Symbol] = time.Now().Unix() + 1800
			if rejectIsIndexRelated(pending, d.Reason) && markIndexWatch(st, pending.Symbol, pending.Market, time.Now()) {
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
		if ps := st.sellByID(d.DecisionID); ps != nil {
			if ps.Reason == periodicReason && time.Now().Unix() >= ps.ExpiresAt {
				break
			}
			ps.MuseAction, ps.MuseReason = "sell", d.Reason
			e.store.upsertModelJudgment(ps.ID, "muse", "sell", d.Reason, ps.Symbol, "SELL", ps.Price, ps.Qty, true)
			e.store.updateSignalResult(ps.ID, "sell", 0, false)
			e.log("Muse 매도 검토 수신: 매도 " + e.label(ps.Symbol) + " - " + d.Reason)
		} else if strings.HasPrefix(d.DecisionID, "sell") {
			e.log("종료된 매도 검토 응답 무시: " + d.DecisionID)
		} else if pos := st.positions(); len(pos) > 0 {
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
		} else {
			e.log("Muse 조기 청산 명령을 무시합니다(보유 포지션 없음).")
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

func (e *engine) finalizeBuy(st *State, symbol, mode, orderID string, filledQty int64, avgPrice float64) {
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
	} else {
		pos := &Position{
			Symbol:     symbol,
			Qty:        filledQty,
			EntryPrice: avgPrice,
			EntryTime:  nowUnix,
			Date:       today,
			Mode:       mode,
			BuyOrderID: orderID,
		}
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
				Origin: tr.Origin, Follow: &followUp{At: nowUnix, Base: avgPrice}, EntryID: tr.EntryID, MFE: tr.MFE, MAE: tr.MAE, Tracked: tr.Tracked,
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
		e.log(fmt.Sprintf("주문 상태 조회 실패 HTTP %d %v - 신규 주문 보류", status, err))
		return true
	}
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
			e.finalizeBuy(st, pending.Symbol, pending.Mode, pending.OrderID, filledQty, avgPrice)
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
	if u.Side == "BUY" && heldQty >= float64(engineQty+u.Qty) {
		e.log("상태 불명 매수가 체결된 것으로 추정합니다(보유 확인): " + e.label(u.Symbol))
		e.finalizeBuy(st, u.Symbol, "live", "", u.Qty, u.RefPrice)
		e.store.recordOrderStatus(u.SignalID, "매수 체결 추정 · 보유 확인")
		st.Unknown = nil
		return false
	}
	if u.Side == "SELL" && engineQty > 0 && heldQty <= float64(engineQty-u.Qty) {
		e.log("상태 불명 매도가 체결된 것으로 추정합니다(보유 감소 확인): " + e.label(u.Symbol))
		e.finalizeSell(st, u.Symbol, u.Reason, u.Qty, u.RefPrice, 0, u.RefPrice*float64(u.Qty)*0.0015)
		st.Unknown = nil
		return false
	}
	if time.Now().Unix()-u.PlacedAt > 600 {
		e.log("경고: 주문 상태가 10분 넘게 불명입니다. 오늘 신규 진입을 중단합니다. 수동 확인 필요: " +
			u.Side + " " + e.label(u.Symbol) + " clientOrderId=" + u.ClientOrderID)
		st.Unknown = nil
		st.HaltedDate = time.Now().In(kst).Format("2006-01-02")
		e.store.recordOrderStatus(u.SignalID, "접수 불명 · 당일 신규 진입 중단")
		return false
	}
	return true
}

func (e *engine) blockLog(st *State, reason string) {
	if st.LastBlock != reason {
		e.log(reason)
		st.LastBlock = reason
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
	cfg := e.store.loadConfig()
	if cfg != nil && source == "scheduler" {
		e.store.scheduleMorning(cfg.settings(), time.Now().In(kst))
	}
	if cfg == nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return "키가 등록되지 않았습니다."
	}
	set := cfg.settings()
	st := e.store.loadState()
	now := e.now().In(kst)
	today := now.Format("2006-01-02")
	hm := now.Format("15:04")
	weekday := now.Weekday() // Sunday=0 ... Saturday=6
	nowUnix := now.Unix()

	if st.Date != today {
		st.IndexQuotes = nil
		st.IndexFailStreak = 0
		st.IndexWatch = nil
		st.Date = today
		st.Snapshots = map[string][][2]float64{}
		st.TradesToday = 0
		st.StopLossCount = nil
		st.RealizedToday = 0
		st.LastBlock = ""
		for _, p := range st.positions() {
			e.log("경고: 전일 포지션이 남아 있습니다: " + e.label(p.Symbol) +
				" - 장 시작 후 즉시 청산을 시도합니다.")
		}
	}
	st.LastRun = nowUnix
	mode := set.Mode
	roles := e.store.gptSettings()
	e.pruneWatches(st, roles, set, now)
	if pd := st.PendingDecision; pd != nil && (!validSignal(pd, now) || pd.Mode != mode || pd.TwoStage && !set.RequireMuse) {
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
	if mode == "off" && !hasPosition && st.Pending == nil && st.Unknown == nil && !st.ForceClose {
		e.store.saveState(st)
		return "거래 꺼짐 상태입니다."
	}
	if weekday == time.Saturday || weekday == time.Sunday {
		if hasPosition {
			e.log("주말이라 청산 주문을 낼 수 없습니다. 월요일 장 시작 후 청산합니다.")
		}
		e.store.saveState(st)
		return "주말입니다."
	}

	accountSeq := ""
	needAccount := mode == "live" || st.Pending != nil || st.Unknown != nil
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
	if e.resolveUnknown(cfg, st, accountSeq) {
		e.store.saveState(st)
		return "상태 불명 주문 확인 중"
	}
	if e.reconcilePending(cfg, st, accountSeq) {
		e.store.saveState(st)
		return "미체결 주문 대기 중"
	}

	// 2) 시세 수집과 스냅샷 축적
	symbols := e.store.effectiveUniverse(today)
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
	if st.PendingDecision != nil {
		addSymbol(st.PendingDecision.Symbol)
	}
	for _, p := range st.Rechecks {
		addSymbol(p.Symbol)
	}
	e.store.trackAfter(now, addSymbol, nil, nil)
	if hm >= "09:10" && hm <= "09:11" || hm >= "15:15" && hm <= "15:16" {
		for sym := range e.store.origins(today) {
			addSymbol(sym)
		}
		if hm >= forceCloseTime {
			var days []basket
			if readJSON(e.store.path("baskets.json"), &days) && len(days) > 0 && days[len(days)-1].Day == today {
				for sym := range days[len(days)-1].Rows {
					addSymbol(sym)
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
	e.store.sampleDay(now, prices, times)
	e.store.trackAfter(now, nil, prices, times)
	e.store.screenQuotes.record(prices, times, nowUnix)
	if len(st.positions()) > 0 {
		e.store.observeTrades(prices)
	}
	e.store.markReviews(prices, nowUnix, times)
	e.updatePendingSignals(prices, today, hm, nowUnix)
	if len(symbols) > 0 && len(prices) == 0 {
		e.store.saveState(st)
		return "시세 조회 실패"
	}
	for sym, price := range prices {
		if price <= 0 {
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
	}

	// 3) 보유 포지션 청산 판단 (모드 꺼짐이어도 보유분은 관리).
	// 익절/손절은 포지션별, 강제 청산·전일 청산은 전 포지션 대상입니다.
	// 한 틱에 한 포지션만 청산하고, 청산할 게 없으면 잔여 한도로 추가 진입을 평가합니다.
	if len(st.positions()) > 0 {
		if hm >= marketCloseTime {
			if st.AlertedDate != today {
				for _, pos := range st.positions() {
					e.log("경고: 장이 마감됐는데 포지션이 남아 있습니다: " + e.label(pos.Symbol) +
						" 다음 거래일 장 시작 후 청산합니다.")
				}
				st.AlertedDate = today
			}
			e.store.saveState(st)
			return "장 마감 후 포지션 보유 중"
		}
		var closePos *Position
		var closePrice, closeRate float64
		var closeQty int64
		closeReason, closeDetail := "", ""
		for _, ps := range st.sells() {
			if st.findPosition(ps.Symbol) == nil || ps.Reason != periodicReason && nowUnix >= ps.ExpiresAt && e.store.gptSettings().internal() {
				st.focusSell(ps.Symbol)
				e.store.updateSignalResult(ps.ID, "expired", 0, false)
				st.PendingSell = nil
				st.restoreSell()
			}
		}
		for _, pos := range st.positions() {
			price, ok := prices[pos.Symbol]
			if !ok || price <= 0 {
				e.blockLog(st, "보유 종목 현재가를 받지 못해 청산 판단을 보류합니다: "+e.label(pos.Symbol))
				continue
			}
			rate := (price - pos.EntryPrice) / pos.EntryPrice
			reason, detail := "", ""
			qty := pos.Qty
			switch {
			case st.ForceClose:
				reason = "수동 강제 청산"
			case pos.Date != today && hm >= "09:00":
				reason = "전일 포지션 청산"
			case hm >= forceCloseTime && hm < marketCloseTime:
				reason = "장 마감 전 강제 청산"
			default:
				// 익절/손절은 관리 화면에서 고른 매도 방식대로 판정합니다(sell_mode.go).
				dec, note := evaluateExit(pos, price, set)
				if note != "" {
					e.log(note)
				}
				reason, qty, detail = dec.Reason, dec.Qty, dec.Detail
			}
			if reason != "" && qty > 0 && e.gateSell(st, pos, price, qty, reason, detail, set, nowUnix) {
				closePos, closePrice, closeRate, closeReason = pos, price, rate, reason
				closeQty, closeDetail = qty, detail
				break
			}
		}
		if closePos == nil {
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
				tax := price * float64(closeQty) * 0.0015
				commission := price * float64(closeQty) * 0.00015
				e.finalizeSell(st, pos.Symbol, reason+" (모의)", closeQty, price, commission, tax)
				e.store.saveState(st)
				return "모의 청산 완료: " + e.label(pos.Symbol)
			}
			open := e.fetchOpenOrders(cfg, accountSeq)
			if open == nil {
				e.store.saveState(st)
				return "미체결 확인 실패로 청산 보류"
			}
			if len(open) > 0 {
				e.blockLog(st, "미체결 주문이 있어 청산 주문을 보류합니다.")
				e.store.saveState(st)
				return "미체결 주문 존재"
			}
			holdings := e.fetchHoldings(cfg, accountSeq)
			if holdings == nil {
				e.store.saveState(st)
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
			e.log(fmt.Sprintf("매도 주문(%s, 수익률 %+.2f%%): %s %d주 시장가",
				reason, rate*100, e.label(pos.Symbol), sellQty))
			orderID, result := e.placeMarketOrder(cfg, accountSeq, pos.Symbol, "SELL", sellQty, clientOrderID)
			switch result {
			case "ok":
				st.Pending = &PendingOrder{
					SignalID: sellSignalID, OrderID: orderID, Symbol: pos.Symbol, Side: "SELL", Qty: sellQty,
					Mode: "live", PlacedAt: nowUnix, Reason: reason, RefPrice: price,
					ClientOrderID: clientOrderID,
				}
			case "unknown":
				st.Unknown = &UnknownOrder{
					SignalID: sellSignalID, Symbol: pos.Symbol, Side: "SELL", Qty: sellQty, PlacedAt: nowUnix,
					Reason: reason, RefPrice: price, ClientOrderID: clientOrderID,
				}
			default:
				e.log("매도 주문이 거부됐습니다. 다음 실행에서 다시 시도합니다.")
			}
			e.store.saveState(st)
			return orderStatus("매도", result) + " · " + e.label(pos.Symbol)
		}
		// 청산 조건 없음: 아래 진입 평가로 진행합니다(잔여 한도 추가 진입).
	}

	// 4) 신규 진입 판단
	if mode == "off" {
		e.store.saveState(st)
		return "거래 꺼짐 (신규 진입 없음)"
	}
	if st.PendingDecision == nil && len(st.Rechecks) == 0 && !entryWindow(time.Now(), 0) {
		e.store.saveState(st)
		return "신규 신호 생성 시간(09:10~14:30)이 아닙니다."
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
	if st.RealizedToday <= -float64(set.DailyLossLimit) {
		e.blockLog(st, "하루 누적 실현손실 한도(-"+fmtNum(float64(set.DailyLossLimit))+
			"원)에 도달해 오늘 진입을 중단합니다.")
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
	// 잔여 한도 = 총 한도 - 현재 보유 투입액 합계. 이 금액 안에서만 추가 진입합니다.
	remainingBudget := float64(set.Budget) - st.investedAmount()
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
		approved := st.Approved != nil && st.Approved.ID == pd.ID
		if pd.TwoStage || e.store.gptSettings().internal() {
			approved = false
			switch e.store.reviewAction(pd, nowUnix) {
			case "approve":
				approved = true
			case "reject", "cancel":
				st.PendingDecision, st.Approved = nil, nil
				st.Cooldown[pd.Symbol] = nowUnix + 1800
				if rejectIsIndexRelated(pd, "") {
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
				st.PendingDecision, st.Approved = nil, nil
				st.Cooldown[pd.Symbol] = nowUnix + 1800
				if rejectIsIndexRelated(pd, "") {
					markIndexWatch(st, pd.Symbol, pd.Market, time.Now())
				}
				e.store.saveState(st)
				return "GPT 백업 거절"
			}
		}
		if approved {
			defer func() { e.store.recordOrderStatus(pd.ID, resultMessage) }()
			st.PendingDecision = nil
			st.Approved = nil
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
			if math.Abs(drift) > 0.015 || price < avg30*0.998 {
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
			e.log(fmt.Sprintf("승인 신호 재검증 통과: %s 현재가 %s원", e.label(pd.Symbol), fmtNum(price)))
			result := e.executeEntry(cfg, st, set, accountSeq, universe, pd.Symbol, price, mode, nowUnix)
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
	if !entryWindow(time.Now(), 0) {
		e.store.saveState(st)
		return "신규 신호 생성 시간 종료"
	}
	e.releaseIndexWatches(cfg, st, time.Now().In(kst))

	// 4-2) 신호 계산: 최근 15분 모멘텀 + 30분 평균 위
	type signal struct {
		symbol    string
		price     float64
		momentum  float64
		avg30     float64
		deviation float64
	}
	var best *signal
	for _, sym := range universe {
		if st.watching(sym) || !freshRetryQuote(times[sym], time.Now().Unix()) {
			continue
		}
		price, ok := prices[sym]
		if !ok || price <= 0 {
			continue
		}
		if st.findPosition(sym) != nil {
			continue // 이미 보유 중인 종목은 중복 진입하지 않습니다
		}
		if until, exists := st.Cooldown[sym]; exists && until > nowUnix {
			continue
		}
		if stopLossReentryBlocked(st, sym, set) {
			continue // 손절 후 당일 재진입 한도 초과
		}
		momentum, avg30, eligible := entryMetrics(st.Snapshots[sym], price, nowUnix)
		if !eligible {
			continue
		}
		deviation := (price - avg30) / avg30
		if deviation > set.avg30DeviationCap() {
			// 이격 상한 초과: 고점 추격 진입 억제. 같은 종목 반복 로그는 blockLog로 1회만.
			e.blockLog(st, fmt.Sprintf("진입 신호 억제: %s 30분 평균 이격 %+.2f%%가 상한 %.2f%%를 초과해 신호를 내지 않습니다",
				e.label(sym), deviation*100, set.avg30DeviationCap()*100))
			continue
		}
		if best == nil || momentum > best.momentum {
			best = &signal{symbol: sym, price: price, momentum: momentum, avg30: avg30, deviation: deviation}
		}
	}
	if best == nil {
		e.store.saveState(st)
		return "진입 신호 없음"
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
	index, ok := e.checkIndex(cfg, st, best.symbol, "", 0)
	if !ok {
		e.store.saveState(st)
		return "지수 필터로 진입 보류: " + best.symbol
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

	names := e.store.candidateNames()
	sigID := "dec" + now.Format("060102150405") + randomHex(3)
	metrics := e.store.latestIndicators(best.symbol, time.Now().Unix())
	if set.RequireMuse && e.quantMu.TryLock() {
		func() {
			defer e.quantMu.Unlock()
			if q := e.sample(cfg, best.symbol); q != nil {
				metrics = q
			}
		}()
	}
	e.recordSignal(&SignalRecord{
		Reason:     fmt.Sprintf("15분 모멘텀 %s · 30분 평균 %s원보다 %.2f%% 높음 · %s %s (저점 대비 %+.2f%%p 회복) · 후보 중 모멘텀 최상위", pctString(best.momentum), fmtNum(best.avg30), best.deviation*100, index.Symbol, pctValueString(index.ChangeRate), index.RecoveryPP),
		Indicators: metrics, Mode: mode, EntryID: sigID,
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
	})

	if set.RequireMuse {
		reviewCfg := e.store.gptSettings()
		st.PendingDecision = &PendingDecision{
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
		e.log("주도 모델 판단 대기 시작: " + e.label(best.symbol) + " (최대 20분, 승인 없으면 진입하지 않음)")
		if e.store.saveState(st) == nil {
			e.store.startReview(*st.PendingDecision, nowUnix)
		}
		return "주도 모델 판단 대기 시작: " + e.label(best.symbol)
	}

	result := e.executeEntry(cfg, st, set, accountSeq, universe, best.symbol, best.price, mode, nowUnix)
	e.store.saveState(st)
	return result
}

// 진입 실행 (기계적 진입 또는 Muse 승인 후 재검증 통과 시). 호출자가 saveState 합니다.
// 수량은 잔여 한도(총 한도 - 보유 투입액 합계) 안에서만 계산합니다.
func (e *engine) executeEntry(cfg *Config, st *State, set TradingSettings, accountSeq string, universe []string, symbol string, price float64, mode string, nowUnix int64) string {
	if st.findPosition(symbol) != nil {
		return "이미 보유 중인 종목이라 중복 진입하지 않습니다: " + e.label(symbol)
	}
	if len(st.positions()) >= maxPositions {
		return "동시 보유 상한 도달"
	}
	remainingBudget := float64(set.Budget) - st.investedAmount()
	// 시장가 체결가가 신호 가격보다 높아져도 한도를 넘지 않도록 0.5% 버퍼를 둡니다.
	qty := int64(math.Floor(remainingBudget * 0.995 / price))
	if qty < 1 {
		return "잔여 한도 초과 종목"
	}

	if mode == "paper" {
		e.finalizeBuy(st, symbol, "paper", "", qty, price)
		e.log(fmt.Sprintf("모의 매수: %s %d주 (실제 주문 없음)", e.label(symbol), qty))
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
	// 엔진이 관리하지 않는 후보 종목 보유(수동 매수 등)가 있으면 섞이지 않도록 진입을 막습니다.
	// 엔진 보유 종목은 계좌에도 있는 것이 정상이라 제외합니다.
	for _, sym := range universe {
		if holdings[sym].Qty > 0 && st.findPosition(sym) == nil {
			e.blockLog(st, "엔진이 관리하지 않는 후보군 종목을 보유 중이라 진입하지 않습니다: "+e.label(sym))
			return "기존 보유 종목 존재"
		}
	}
	buyingPower, ok := e.fetchBuyingPower(cfg, accountSeq)
	if !ok {
		return "매수가능금액 확인 실패로 진입 보류"
	}
	spendCap := math.Min(math.Floor(remainingBudget*0.995), math.Floor(buyingPower*0.99))
	qty = int64(math.Floor(spendCap / price))
	if qty < 1 || st.investedAmount()+float64(qty)*price > hardBudgetCap {
		e.blockLog(st, "매수가능금액이 부족해 진입하지 않습니다. 매수가능 "+fmtNum(buyingPower)+"원")
		return "매수가능금액 부족"
	}

	clientOrderID := newClientOrderID()
	e.log(fmt.Sprintf("매수 주문: %s %d주 시장가, 예상 금액 %s원",
		e.label(symbol), qty, fmtNum(float64(qty)*price)))
	orderID, result := e.placeMarketOrder(cfg, accountSeq, symbol, "BUY", qty, clientOrderID)
	switch result {
	case "ok":
		st.Pending = &PendingOrder{
			OrderID: orderID, Symbol: symbol, Side: "BUY", Qty: qty, Mode: "live",
			PlacedAt: nowUnix, Reason: "진입", RefPrice: price, ClientOrderID: clientOrderID,
		}
	case "unknown":
		st.Unknown = &UnknownOrder{
			Symbol: symbol, Side: "BUY", Qty: qty, PlacedAt: nowUnix,
			Reason: "진입", RefPrice: price, ClientOrderID: clientOrderID,
		}
	default:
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
func (e *engine) recordSignal(sig *SignalRecord) {
	if sig == nil || sig.Symbol == "" || sig.SignalPrice <= 0 {
		return
	}
	signals := e.store.loadSignals()
	if sig.Side == "BUY" {
		sig.Origin = e.store.origins(sig.Date)[sig.Symbol]
	} else if sig.FinalDecision == "hold" {
		sig.Follow = &followUp{At: sig.CreatedAt, Base: sig.SignalPrice}
	}
	signals = append(signals, sig)
	e.store.saveSignals(signals)
}

// 대기 중인 시그널의 이후 가격 변동을 추적해 익절(+2%)/손절(-1.2%)/장마감(EOD) 결과를 기록합니다.
func (e *engine) updatePendingSignals(prices map[string]float64, today, hm string, nowUnix int64) {
	signals := e.store.loadSignals()
	if len(signals) == 0 {
		return
	}
	changed := false
	for _, sig := range signals {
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
		case rate >= takeProfitRate:
			sig.Outcome = "TP"
			sig.OutcomePrice = price
			sig.OutcomeTime = nowUnix
			sig.OutcomeRate = rate
			changed = true
		case rate <= stopLossRate:
			sig.Outcome = "SL"
			sig.OutcomePrice = price
			sig.OutcomeTime = nowUnix
			sig.OutcomeRate = rate
			changed = true
		case hm >= forceCloseTime:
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
			e.log(res + " - 다음 틱에서 다시 시도합니다")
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
	e.log("엔진 스케줄러 시작: 첫 틱 결과 - " + res)
	lastBeat := time.Now()
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute + 2*time.Second)
		time.Sleep(time.Until(next))
		res = e.tickSafe("scheduler")
		if time.Since(lastBeat) >= 10*time.Minute {
			e.log("엔진 하트비트: 스케줄러 정상 작동 중, 최근 틱 결과 - " + res)
			lastBeat = time.Now()
		}
	}
}
