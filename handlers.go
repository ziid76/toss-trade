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
	if s.requireProxyToken(w, r) == nil {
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
	if s.requireProxyToken(w, r) == nil {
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
	if st.PendingDecision != nil && st.PendingDecision.ID == decisionID {
		if sym == "" {
			sym = st.PendingDecision.Symbol
		}
		signalPrice, qty = st.PendingDecision.Price, st.PendingDecision.QtyEst
	}
	if st.PendingSell != nil && st.PendingSell.ID == decisionID {
		side = "SELL"
		if sym == "" {
			sym = st.PendingSell.Symbol
		}
		signalPrice, qty = st.PendingSell.Price, st.PendingSell.Qty
	}
	if roles.internal() {
		// An observer can reply after the engine has already consumed the signal.
		for _, sig := range s.store.loadSignals() {
			if sig.ID == decisionID {
				sym, side, signalPrice, qty = sig.Symbol, sig.Side, sig.SignalPrice, sig.QtyEst
				break
			}
		}
	}
	judgments := s.store.loadModelJudgments()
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
	s.store.saveModelJudgments(judgments)

	if !applied {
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
		})
		return
	}

	if action == "approve" || action == "reject" {
		if p := st.PendingDecision; p != nil && p.TwoStage {
			if cfg == nil || cfg.settings().Mode != p.Mode || !cfg.settings().RequireMuse || !validSignal(p, time.Now()) || !s.store.receiveReview(*p, *data) {
				s.store.mu.Unlock()
				writeError(w, 409, "만료, 설정 변경 또는 기존 판단과 충돌한 검토입니다.")
				return
			}
			s.store.mu.Unlock()
			writeJSON(w, 200, map[string]any{
				"ok": true, "decisionId": decisionID, "action": action,
				"model": model, "primaryModel": primaryModel, "applied": true, "stage": "review",
			})
			return
		}
	}
	if prev := s.store.loadDecision(); prev != nil {
		s.store.engineLog("주모델(" + primaryModel + ") 판단 명령이 이전 미반영 명령을 덮어씁니다: " + prev.Action + " -> " + action)
	}
	err := s.store.saveDecision(data)
	if err == nil {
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
		// GPT 1차 판단 결과를 Muse 검토에 함께 제공합니다.
		if r := s.store.comparisons().find(pd.ID); r != nil {
			info := pendingDecision.(map[string]interface{})
			info["museReviewed"] = r.Muse != ""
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
	if ps := st.PendingSell; ps != nil {
		pendingSell = map[string]interface{}{
			"indicators": s.store.latestIndicators(ps.Symbol, time.Now().Unix()),
			"id":         ps.ID, "symbol": ps.Symbol, "name": names[ps.Symbol],
			"price": ps.Price, "entryPrice": ps.EntryPrice, "highPrice": ps.HighPrice,
			"qty": ps.Qty, "reason": ps.Reason, "detail": ps.Detail, "mode": ps.Mode,
			"createdAt":   time.Unix(ps.CreatedAt, 0).In(kst).Format(time.RFC3339),
			"expiresAt":   time.Unix(ps.ExpiresAt, 0).In(kst).Format(time.RFC3339),
			"museAction":  ps.MuseAction,
			"gptOpinions": s.store.sellOpinions(ps.ID),
		}
	}

	writeJSON(w, 200, map[string]interface{}{
		"pendingSell":         pendingSell,
		"ok":                  true,
		"mode":                set.Mode,
		"requireMuseApproval": set.RequireMuse,
		"indexQuotes":         indexQuotes, "indexFailStreak": st.IndexFailStreak,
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
	if s.requireProxyToken(w, r) == nil {
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok":     true,
		"result": s.engine.tick("web"),
	})
}
