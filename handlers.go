package main

// 공간(대시보드)과 Muse 연동이 호출하는 엔드포인트.
// 경로는 PHP 버전과 동일하게 /toss-proxy/*.php 를 유지합니다.
// - 전용 토큰(X-Proxy-Token)이 있어야만 동작합니다.
// - 프록시는 토스 API의 조회(GET /api/v1/*)만 중계합니다. 주문 등 쓰기 요청은 차단합니다.

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type server struct {
	store  *store
	toss   *tossClient
	engine *engine
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]interface{}{"error": msg})
}

// 프록시 토큰 인증. 실패 시 응답을 쓰고 nil 반환.
func (s *server) requireProxyToken(w http.ResponseWriter, r *http.Request) *Config {
	cfg := s.store.loadConfig()
	given := r.Header.Get("X-Proxy-Token")
	if cfg == nil || cfg.ProxyToken == "" ||
		subtle.ConstantTimeCompare([]byte(cfg.ProxyToken), []byte(given)) != 1 {
		writeError(w, 401, "프록시 토큰이 올바르지 않습니다.")
		return nil
	}
	return cfg
}

// 명령(후보 전송·판단·엔진 실행) 인증. 명령 전용 토큰이 설정돼 있으면 그 토큰만 받습니다.
// 조회용 프록시 토큰이 새어 나가도 주문을 움직이는 명령은 보낼 수 없게 하기 위한 것입니다.
func (s *server) requireCommandToken(w http.ResponseWriter, r *http.Request) *Config {
	cfg := s.store.loadConfig()
	if cfg == nil || cfg.CommandToken == "" {
		return s.requireProxyToken(w, r)
	}
	if subtle.ConstantTimeCompare([]byte(cfg.CommandToken), []byte(r.Header.Get("X-Proxy-Token"))) != 1 {
		writeError(w, 401, "명령 토큰이 올바르지 않습니다. 이 요청은 명령 전용 토큰이 필요합니다.")
		return nil
	}
	return cfg
}

func readJSONBody(r *http.Request) (map[string]interface{}, bool) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, false
	}
	var m map[string]interface{}
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// GET /toss-proxy/proxy.php?health=1 → {ok, configured, public_ip}
// POST /toss-proxy/proxy.php {path, query, account} → 토스 API GET 중계
func (s *server) handleProxy(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.loadConfig()
	if cfg == nil || cfg.ProxyToken == "" {
		writeError(w, 503, "프록시가 아직 설정되지 않았습니다. admin.php에서 먼저 설정하세요.")
		return
	}
	given := r.Header.Get("X-Proxy-Token")
	if subtle.ConstantTimeCompare([]byte(cfg.ProxyToken), []byte(given)) != 1 {
		writeError(w, 401, "프록시 토큰이 올바르지 않습니다.")
		return
	}

	// 상태 확인: 설정 여부와 토스에 등록할 공인 IP를 알려줍니다.
	if r.URL.Query().Get("health") == "1" {
		var ip interface{}
		if v := publicIP(); v != "" {
			ip = v
		}
		writeJSON(w, 200, map[string]interface{}{
			"ok":         true,
			"configured": cfg.ClientID != "" && cfg.ClientSecret != "",
			"public_ip":  ip,
		})
		return
	}

	input, ok := readJSONBody(r)
	if !ok {
		writeError(w, 400, "JSON 본문이 필요합니다.")
		return
	}
	path := toString(input["path"])
	if !proxyPathRe.MatchString(path) {
		writeError(w, 400, "허용되지 않은 경로입니다.")
		return
	}
	query := url.Values{}
	if rawQuery, exists := input["query"]; exists && rawQuery != nil {
		qmap, isMap := rawQuery.(map[string]interface{})
		if !isMap {
			writeError(w, 400, "query 형식이 올바르지 않습니다.")
			return
		}
		keys := make([]string, 0, len(qmap))
		for k := range qmap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch v := qmap[k].(type) {
			case string:
				query.Set(k, v)
			case float64:
				query.Set(k, strconv.FormatFloat(v, 'f', -1, 64))
			case bool:
				query.Set(k, strconv.FormatBool(v))
			case []interface{}:
				parts := []string{}
				for _, item := range v {
					parts = append(parts, toString(item))
				}
				query.Set(k, strings.Join(parts, ","))
			default:
				writeError(w, 400, "query 형식이 올바르지 않습니다.")
				return
			}
		}
	}
	account := toString(input["account"])

	rawURL := tossAPIBase + path
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, err := s.toss.accessToken(cfg, attempt > 0)
		if err != nil {
			writeError(w, 502, err.Error())
			return
		}
		headers := map[string]string{"Authorization": "Bearer " + token}
		if account != "" {
			headers["X-Tossinvest-Account"] = account
		}
		status, resp, reqErr := httpRequest("GET", rawURL, headers, nil)
		if reqErr != nil {
			writeError(w, 502, "토스 API 연결 실패: "+reqErr.Error())
			return
		}
		// 토큰이 다른 곳에서 재발급돼 무효화된 경우 한 번만 새로 발급받아 재시도
		if status == 401 && attempt == 0 {
			continue
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		w.Write(resp)
		return
	}
}

// POST /toss-proxy/candidates.php — Muse 후보 목록 수신
func (s *server) handleCandidates(w http.ResponseWriter, r *http.Request) {
	if s.requireCommandToken(w, r) == nil {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST만 허용합니다.")
		return
	}
	input, ok := readJSONBody(r)
	if !ok {
		writeError(w, 400, "JSON 본문이 필요합니다.")
		return
	}
	date := toString(input["date"])
	if !dateRe.MatchString(date) {
		writeError(w, 400, "date는 YYYY-MM-DD 형식이어야 합니다.")
		return
	}
	if _, err := time.ParseInLocation("2006-01-02", date, kst); err != nil {
		writeError(w, 400, "date는 YYYY-MM-DD 형식이어야 합니다.")
		return
	}
	list, isList := input["candidates"].([]interface{})
	if !isList {
		writeError(w, 400, "candidates 배열이 필요합니다.")
		return
	}
	if len(list) > 20 {
		writeError(w, 400, "후보 목록은 최대 20개까지입니다.")
		return
	}
	clean := []Candidate{}
	seen := map[string]bool{}
	for _, item := range list {
		m := asMap(item)
		if m == nil {
			continue
		}
		symbol := strings.ToUpper(strings.TrimSpace(toString(m["symbol"])))
		if !symbolRe.MatchString(symbol) || seen[symbol] {
			continue
		}
		seen[symbol] = true
		clean = append(clean, Candidate{
			Market: normalizeMarket(toString(m["market"])),
			Symbol: symbol,
			Name:   truncateRunes(strings.TrimSpace(toString(m["name"])), 50),
			Reason: truncateRunes(strings.TrimSpace(toString(m["reason"])), 500),
		})
	}
	data := &CandidatesData{Date: date, Candidates: clean, ReceivedAt: time.Now().Unix()}

	s.store.mu.Lock()
	err := s.store.saveCandidates(data)
	if err == nil {
		labels := []string{}
		for _, c := range clean {
			label := c.Symbol
			if c.Name != "" {
				label += "(" + c.Name + ")"
			}
			labels = append(labels, label)
		}
		msg := "Muse 후보 목록 수신: 기준일 " + date + ", " + strconv.Itoa(len(clean)) + "종목"
		if len(labels) > 0 {
			msg += " - " + strings.Join(labels, ", ")
		} else {
			msg += " (빈 목록, 진입하지 않음)"
		}
		s.store.engineLog(msg)
	}
	s.store.mu.Unlock()
	if err != nil {
		writeError(w, 500, "후보 목록을 저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인하세요.")
		return
	}
	today := time.Now().In(kst).Format("2006-01-02")
	writeJSON(w, 200, map[string]interface{}{
		"ok":     true,
		"date":   date,
		"count":  len(clean),
		"active": candidatesActive(data, today) && len(clean) > 0,
	})
}

// POST /toss-proxy/decision.php — Muse 판단 명령 수신
func (s *server) handleDecision(w http.ResponseWriter, r *http.Request) {
	if s.requireCommandToken(w, r) == nil {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST만 허용합니다.")
		return
	}
	input, ok := readJSONBody(r)
	if !ok {
		writeError(w, 400, "JSON 본문이 필요합니다.")
		return
	}
	action := toString(input["action"])
	if action != "approve" && action != "reject" && action != "hold" && action != "sell" {
		writeError(w, 400, "action은 approve/reject/hold/sell 중 하나여야 합니다.")
		return
	}
	decisionID := strings.TrimSpace(toString(input["decisionId"]))
	if (action == "approve" || action == "reject") && decisionID == "" {
		writeError(w, 400, "approve/reject에는 decisionId가 필요합니다.")
		return
	}
	// 전 포지션 청산은 decisionId 없이 보낸 sell(기존 방식) 또는 scope:"all"일 때만 합니다.
	// 틀리거나 지난 decisionId가 붙은 sell이 전량 청산으로 번지면 안 됩니다.
	idGiven := decisionID != ""
	scopeAll := action == "sell" && (!idGiven || strings.EqualFold(strings.TrimSpace(toString(input["scope"])), "all"))
	if len(decisionID) > 64 {
		writeError(w, 400, "decisionId는 64자 이하여야 합니다.")
		return
	}
	if decisionID == "" {
		decisionID = "cmd" + time.Now().In(kst).Format("060102150405") + randomHex(3)
	}
	reason := truncateRunes(strings.TrimSpace(toString(input["reason"])), 500)
	model := normalizeModelName(toString(input["model"]))
	nowUnix := time.Now().Unix()
	data := &DecisionData{
		DecisionID: decisionID,
		Action:     action,
		Reason:     reason,
		Model:      model,
		ReceivedAt: nowUnix,
	}
	if scopeAll {
		data.Scope = "all"
	}

	s.store.mu.Lock()
	cfg := s.store.loadConfig()
	primaryModel := "muse"
	if cfg != nil {
		primaryModel = cfg.settings().PrimaryModel
	}
	roles := s.store.gptSettings()
	if roles.internal() {
		primaryModel = roles.Model
	}
	applied := !roles.internal() && model == primaryModel
	if roles.internal() && model != "muse" {
		// Never allow a proxy submission to replace an internal API model's history.
		model = "external/" + model
	}

	st := s.store.loadState()
	sym := strings.ToUpper(strings.TrimSpace(toString(input["symbol"])))
	side, signalPrice, qty := "BUY", 0.0, int64(0)
	pd, ps := st.PendingDecision, st.sellByID(decisionID)
	buyMatch := pd != nil && pd.ID == decisionID
	sellMatch := ps != nil && ps.ID == decisionID
	switch {
	case buyMatch:
		sym, signalPrice, qty = pd.Symbol, pd.Price, pd.QtyEst
	case sellMatch:
		sym, side, signalPrice, qty = ps.Symbol, "SELL", ps.Price, ps.Qty
	default:
		// An observer can reply after the engine has already consumed the signal.
		for _, sig := range s.store.loadSignals() {
			if sig != nil && sig.ID == decisionID {
				sym, side, signalPrice, qty = sig.Symbol, sig.Side, sig.SignalPrice, sig.QtyEst
				break
			}
		}
	}
	judgments := s.store.loadModelJudgments()
	previous := s.store.loadDecision()
	if !buyMatch && !sellMatch {
		for _, j := range judgments {
			if j != nil && j.DecisionID == decisionID && j.Side == "SELL" {
				side = "SELL"
				break
			}
		}
	}
	// Reference Muse submissions are acknowledged even though they never drive orders.
	history, last := priorDecision(judgments, decisionID, model, side == "SELL")
	if model == "muse" && buyMatch && pd.MuseAction != "" && (last == nil || history.MuseAction == "hold" && pd.MuseActionAt >= history.MuseActionAt) {
		history = *pd
	}
	duplicate := false
	if applied || model == "muse" {
		canRecheck := buyMatch && nowUnix < pd.ExpiresAt && !buyDecisionDuplicate(&history, nowUnix)
		duplicate = history.MuseAction != "" && !canRecheck
		if model == "muse" && buyMatch {
			if r := s.store.comparisons().find(decisionID); r != nil && (r.Muse == "approve" || r.Muse == "reject") {
				duplicate = true
			}
		}
		if applied {
			approved := buyMatch && st.Approved != nil && st.Approved.ID == decisionID
			queued := previous != nil && previous.DecisionID == decisionID
			consumed := decisionID == st.LastDecisionID && !(canRecheck && history.MuseAction == "hold")
			duplicate = duplicate || approved || queued || consumed || sellMatch && ps.MuseAction != ""
		}
	}
	if duplicate {
		s.store.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "duplicate": true, "applied": false, "decisionId": decisionID, "action": action, "model": model, "primaryModel": primaryModel})
		return
	}
	if applied && action == "sell" && idGiven && !sellMatch && !scopeAll {
		s.store.mu.Unlock()
		writeError(w, 409, "일치하는 매도 검토 신호가 없습니다. 전 포지션 청산은 decisionId 없이 보내거나 scope를 all로 지정하세요.")
		return
	}
	if applied && side == "SELL" && !scopeAll && (!sellMatch || time.Now().Unix() >= ps.ExpiresAt) {
		s.store.mu.Unlock()
		writeError(w, 409, "이미 종료된 매도 신호입니다.")
		return
	}
	if (buyMatch && action == "sell") || (sellMatch && action != "sell" && action != "hold") {
		s.store.mu.Unlock()
		writeError(w, 400, "신호 종류와 판단 명령이 일치하지 않습니다.")
		return
	}
	if applied && !sellMatch && previous != nil && previous.DecisionID != decisionID {
		s.store.mu.Unlock()
		writeError(w, 409, "앞선 명령을 처리 중입니다. 다음 엔진 실행 후 다시 전송하세요.")
		return
	}
	if buyMatch && model == "muse" {
		pd.MuseHoldCount = history.MuseHoldCount
		markBuyDecision(pd, action, nowUnix)
	}
	if applied && (action == "approve" || action == "reject") && pd != nil && pd.TwoStage {
		if cfg == nil || cfg.settings().Mode != pd.Mode || !cfg.settings().RequireMuse || !validSignal(pd, time.Now(), cfg.settings()) || !s.store.receiveReview(*pd, *data) {
			s.store.mu.Unlock()
			writeError(w, 409, "만료, 설정 변경 또는 기존 판단과 충돌한 검토입니다.")
			return
		}
		// receiveReview already synchronized the judgment from the comparison.
		s.store.saveState(st)
		s.store.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "decisionId": decisionID, "action": action, "model": model, "primaryModel": primaryModel, "applied": true, "stage": "review"})
		return
	}
	judgments = append(judgments, &ModelJudgment{
		Indicators:  s.store.latestIndicators(sym, nowUnix),
		ID:          "mj" + time.Now().In(kst).Format("060102150405") + randomHex(3),
		DecisionID:  decisionID,
		Model:       model,
		Action:      action,
		Reason:      reason,
		Symbol:      sym,
		Applied:     applied,
		ReceivedAt:  nowUnix,
		Side:        side,
		SignalPrice: signalPrice,
		Qty:         qty,
	})
	if err := s.store.saveModelJudgments(judgments); err != nil {
		s.store.mu.Unlock()
		writeError(w, 500, "판단 기록 저장 실패")
		return
	}

	if !applied {
		if buyMatch && model == "muse" {
			s.store.saveState(st)
		}
		s.store.engineLog("모델 판정 기록(백테스트용): " + model + " -> " + action +
			" (id=" + decisionID + ", 주모델=" + primaryModel + ")")
		s.store.mu.Unlock()
		writeJSON(w, 200, map[string]interface{}{
			"ok":           true,
			"decisionId":   decisionID,
			"action":       action,
			"model":        model,
			"primaryModel": primaryModel,
			"applied":      false,
			"recorded":     true,
		})
		return
	}

	var err error
	if sellMatch {
		ps.MuseAction, ps.MuseReason = action, reason
		err = s.store.saveState(st)
		if err == nil {
			s.store.updateSignalResult(ps.ID, action, 0, false)
		}
	} else {
		err = s.store.saveDecision(data)
	}
	if err != nil {
		// Do not classify a retry as accepted if the command could not be queued.
		s.store.saveModelJudgments(judgments[:len(judgments)-1])
	}
	if err == nil {
		if buyMatch && model == "muse" {
			if st.LastDecisionID == decisionID && history.MuseAction == "hold" {
				st.LastDecisionID = ""
			}
			s.store.saveState(st)
		}
		msg := "주모델(" + primaryModel + ") 판단 명령 수신: " + action + " (id=" + decisionID + ")"
		if reason != "" {
			msg += " - " + reason
		}
		s.store.engineLog(msg + " - 다음 엔진 실행 때 반영")
	}
	s.store.mu.Unlock()
	if err != nil {
		writeError(w, 500, "판단 명령을 저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인하세요.")
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok":           true,
		"decisionId":   decisionID,
		"action":       action,
		"model":        model,
		"primaryModel": primaryModel,
		"applied":      true,
	})
}

// GET /toss-proxy/state.php — Muse 연동 상태 조회
func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := s.requireProxyToken(w, r)
	if cfg == nil {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, 405, "GET만 허용합니다.")
		return
	}
	set := cfg.settings()
	st := s.store.loadState()
	today := time.Now().In(kst).Format("2006-01-02")
	names := s.store.candidateNames()

	positionJSON := func(p *Position) map[string]interface{} {
		return map[string]interface{}{
			"symbol":     p.Symbol,
			"name":       names[p.Symbol],
			"qty":        p.Qty,
			"entryPrice": p.EntryPrice,
			"entryTime":  time.Unix(p.EntryTime, 0).In(kst).Format(time.RFC3339),
			"date":       p.Date,
			"mode":       p.Mode,
		}
	}
	// positions: 전체 보유 목록(최대 3종목). position: 기존 대시보드 호환용 첫 포지션.
	positions := []map[string]interface{}{}
	for _, p := range st.positions() {
		positions = append(positions, positionJSON(p))
	}
	var position interface{}
	if len(positions) > 0 {
		position = positions[0]
	}

	var pendingDecision interface{}
	if st.PendingDecision != nil {
		pd := st.PendingDecision
		pendingDecision = map[string]interface{}{
			"indicators":       s.store.latestIndicators(pd.Symbol, time.Now().Unix()),
			"signalIndicators": pd.Indicators,
			"twoStage":         pd.TwoStage,
			"market":           pd.Market, "indexChangeRate": pd.IndexChangeRate, "indexRecoveryPP": pd.IndexRecoveryPP,
			"indexTrend15m": pd.IndexTrend15m, "indexFetchedAt": indexFetchedAtJSON(pd.IndexFetchedAt),
			"id":       pd.ID,
			"symbol":   pd.Symbol,
			"name":     pd.Name,
			"price":    pd.Price,
			"momentum": pd.Momentum,
			"avg30":    pd.Avg30, "avg30Deviation": pd.Avg30Deviation,
			"qtyEst":    pd.QtyEst,
			"mode":      pd.Mode,
			"createdAt": time.Unix(pd.CreatedAt, 0).In(kst).Format(time.RFC3339),
			"expiresAt": time.Unix(pd.ExpiresAt, 0).In(kst).Format(time.RFC3339),
			"approved":  st.Approved != nil && st.Approved.ID == pd.ID,
		}
		info := pendingDecision.(map[string]interface{})
		// 최신가와 조회 시각: 판단 시점에 신호가에서 얼마나 벗어났는지 확인하는 용도입니다.
		addLatestPrice(info, st, pd.Symbol, pd.Price, time.Now().Unix(), indexFetchedAtJSON)
		for key, value := range s.store.museStatus(pd, time.Now().Unix()) {
			info[key] = value
		}
		// GPT 1차 판단 결과를 Muse 검토에 함께 제공합니다.
		if r := s.store.comparisons().find(pd.ID); r != nil {
			opinions := []map[string]any{}
			for _, v := range r.reviews() {
				opinions = append(opinions, map[string]any{"model": v.Model, "verdict": v.Verdict, "reason": v.Reason})
			}
			info["gptOpinions"] = opinions
			if r.Final != nil {
				info["finalVerdict"] = r.Final.Verdict
			}
		}
	}

	var candidates interface{}
	if cand := s.store.loadCandidates(); cand != nil {
		var receivedAt interface{}
		if cand.ReceivedAt > 0 {
			receivedAt = time.Unix(cand.ReceivedAt, 0).In(kst).Format(time.RFC3339)
		}
		list := []map[string]interface{}{}
		for _, c := range cand.Candidates {
			list = append(list, map[string]interface{}{
				"symbol": c.Symbol, "name": c.Name, "reason": c.Reason, "market": c.Market,
			})
		}
		candidates = map[string]interface{}{
			"date":       cand.Date,
			"receivedAt": receivedAt,
			"active":     candidatesActive(cand, today),
			"list":       list,
		}
	}

	todayPnl := 0.0
	indexQuotes := map[string]any{}
	for sym, q := range st.IndexQuotes {
		if q != nil {
			indexQuotes[sym] = map[string]any{"symbol": sym, "price": q.Price, "prevClose": q.PrevClose, "dayLow": q.DayLow, "changeRate": q.ChangeRate, "recoveryPP": q.RecoveryPP, "trend15m": q.Trend15mRate, "fetchedAt": indexFetchedAtJSON(q.FetchedAt), "ok": q.OK}
		}
	}
	tradesToday := 0
	if st.Date == today {
		todayPnl = st.RealizedToday
		tradesToday = st.TradesToday
	}
	var lastRunAt interface{}
	if st.LastRun > 0 {
		lastRunAt = time.Unix(st.LastRun, 0).In(kst).Format(time.RFC3339)
	}

	var pendingSell interface{}
	pendingSells := []any{}
	for _, ps := range st.sells() {
		action, reason := ps.MuseAction, ps.MuseReason
		if _, j := priorDecision(s.store.loadModelJudgments(), ps.ID, "muse", true); j != nil {
			action, reason = j.Action, j.Reason
		}
		item := map[string]interface{}{
			"indicators": s.store.latestIndicators(ps.Symbol, time.Now().Unix()),
			"id":         ps.ID, "symbol": ps.Symbol, "name": names[ps.Symbol],
			"price": ps.Price, "entryPrice": ps.EntryPrice, "highPrice": ps.HighPrice,
			"qty": ps.Qty, "reason": ps.Reason, "detail": ps.Detail, "mode": ps.Mode,
			"createdAt":    time.Unix(ps.CreatedAt, 0).In(kst).Format(time.RFC3339),
			"expiresAt":    time.Unix(ps.ExpiresAt, 0).In(kst).Format(time.RFC3339),
			"museAction":   action,
			"museReason":   reason,
			"museReviewed": action != "",
			"gptOpinions":  s.store.sellOpinions(ps.ID),
		}
		addLatestPrice(item, st, ps.Symbol, ps.Price, time.Now().Unix(), indexFetchedAtJSON)
		// 신호 시점 지표가 현재가보다 늦었는지와 트레일링 검토 기준(trailing_split.go).
		if gap, ok := barGap(ps.Indicators, ps.Price); ok {
			item["priceVsBarClosePct"] = gap * 100
		}
		if note := staleBarNote(ps.Indicators, ps.Price); note != "" {
			item["indicatorNote"] = note
		}
		if ps.Reason == trailingActivationReason {
			item["reviewGuide"] = trailingReviewInstructions
		}
		pendingSells = append(pendingSells, item)
		if pendingSell == nil || pendingSell.(map[string]interface{})["museReviewed"] == true && action == "" {
			pendingSell = item
		}
	}

	writeJSON(w, 200, map[string]interface{}{
		"pendingSells": pendingSells, "pendingSell": pendingSell,
		"ok":                  true,
		"mode":                set.Mode,
		"requireMuseApproval": set.RequireMuse, "skipBuyReview": !set.reviewBuys(),
		"indexQuotes": indexQuotes, "indexFailStreak": st.IndexFailStreak,
		"position":        position,
		"positions":       positions,
		"maxPositions":    maxPositions,
		"pendingDecision": pendingDecision,
		"todayPnl":        todayPnl,
		"tradesToday":     tradesToday,
		"candidates":      candidates,
		"universe":        s.store.effectiveUniverse(today),
		"lastRunAt":       lastRunAt,
		"recentLog":       s.store.recentLogLines(30),
	})
}

// /toss-proxy/engine.php — 토큰 인증 후 엔진 1회 수동 실행 (PHP 웹 실행 대응)
func (s *server) handleEngineRun(w http.ResponseWriter, r *http.Request) {
	if s.requireCommandToken(w, r) == nil {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, 405, "POST만 허용합니다.")
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok":     true,
		"result": s.engine.tick("web"),
	})
}
