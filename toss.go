package main

// 토스증권 Open API 클라이언트. 액세스 토큰 발급/캐시와 API 호출을 담당합니다.
// 토스는 클라이언트당 토큰 1개만 유효하므로 캐시를 재사용합니다.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var httpClient = &http.Client{Timeout: 20 * time.Second}

func httpRequest(method, rawURL string, headers map[string]string, body []byte) (int, []byte, error) {
	return httpRequestContext(context.Background(), method, rawURL, headers, body)
}
func httpRequestContext(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

type tossClient struct {
	store *store
	mu    sync.Mutex // 토큰 발급 직렬화
}

func (t *tossClient) accessToken(cfg *Config, force bool) (string, error) {
	return t.accessTokenContext(context.Background(), cfg, force)
}
func (t *tossClient) accessTokenContext(ctx context.Context, cfg *Config, force bool) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !force {
		if tok := t.store.loadToken(); tok != nil && tok.ExpiresAt > time.Now().Unix()+60 {
			return tok.AccessToken, nil
		}
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", cfg.ClientID)
	form.Set("client_secret", cfg.ClientSecret)
	status, resp, err := httpRequestContext(ctx, "POST", tossAPIBase+"/oauth2/token",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		[]byte(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("토스 토큰 서버 연결 실패: %v", err)
	}
	var data map[string]interface{}
	json.Unmarshal(resp, &data)
	token, _ := data["access_token"].(string)
	if status != 200 || token == "" {
		return "", fmt.Errorf("토큰 발급 실패 (HTTP %d): %s", status, string(resp))
	}
	expiresIn := int64(3600)
	if v, ok := toFloat(data["expires_in"]); ok && v > 0 {
		expiresIn = int64(v)
	}
	t.store.saveToken(&tokenCache{AccessToken: token, ExpiresAt: time.Now().Unix() + expiresIn})
	return token, nil
}

// apiCall은 토스 API를 호출합니다. 401이면 토큰을 새로 발급받아 1회 재시도합니다.
// 반환: HTTP 상태, 디코딩된 JSON, 원본 본문, 연결 오류
func (t *tossClient) apiCall(cfg *Config, method, path string, query url.Values, body interface{}, accountSeq string) (int, interface{}, []byte, error) {
	return t.apiCallContext(context.Background(), cfg, method, path, query, body, accountSeq)
}
func (t *tossClient) apiCallContext(ctx context.Context, cfg *Config, method, path string, query url.Values, body interface{}, accountSeq string) (int, interface{}, []byte, error) {
	rawURL := tossAPIBase + path
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, err := t.accessTokenContext(ctx, cfg, attempt > 0)
		if err != nil {
			// 토큰을 못 받아 본 요청은 아예 보내지 않았습니다.
			return 0, nil, nil, &notSentError{err}
		}
		headers := map[string]string{"Authorization": "Bearer " + token}
		if accountSeq != "" {
			headers["X-Tossinvest-Account"] = accountSeq
		}
		if payload != nil {
			headers["Content-Type"] = "application/json"
		}
		status, resp, reqErr := httpRequestContext(ctx, method, rawURL, headers, payload)
		if status == 401 && attempt == 0 && reqErr == nil {
			continue // 토큰 무효화 시 1회 재발급
		}
		var data interface{}
		dec := json.NewDecoder(bytes.NewReader(resp))
		dec.UseNumber()
		if dec.Decode(&data) != nil {
			data = nil
		}
		return status, data, resp, reqErr
	}
	return 0, nil, nil, fmt.Errorf("알 수 없는 오류")
}

// notSentError는 요청이 서버로 나가기 전에 실패했음을 뜻합니다(토큰 발급 실패).
// 주문에서는 '접수 여부 불명'이 아니라 '보내지 않음'으로 처리할 수 있습니다.
type notSentError struct{ err error }

func (e *notSentError) Error() string { return e.err.Error() }
func (e *notSentError) Unwrap() error { return e.err }

// 응답 래퍼(result)가 있으면 풀어서 반환합니다.
func apiResult(data interface{}) interface{} {
	if m, ok := data.(map[string]interface{}); ok {
		if r, exists := m["result"]; exists {
			return r
		}
	}
	return data
}

func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

func toString(v interface{}) string {
	switch n := v.(type) {
	case string:
		return n
	case json.Number:
		return n.String()
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case bool:
		if n {
			return "true"
		}
		return "false"
	}
	return ""
}

func asList(v interface{}) []interface{} {
	if l, ok := v.([]interface{}); ok {
		return l
	}
	return nil
}

func asMap(v interface{}) map[string]interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---- 계좌/시세/보유/미체결/매수가능금액 조회 ----

func (e *engine) accountSeq(cfg *Config, st *State) string {
	if st.AccountSeq != "" {
		return st.AccountSeq
	}
	status, data, raw, err := e.toss.apiCall(cfg, "GET", "/api/v1/accounts", nil, nil, "")
	if status != 200 {
		e.store.engineLog(fmt.Sprintf("계좌 조회 실패 HTTP %d %v %s", status, err, truncate(string(raw), 300)))
		return ""
	}
	list := asList(apiResult(data))
	seq := ""
	for _, item := range list {
		m := asMap(item)
		if m == nil {
			continue
		}
		s := toString(m["accountSeq"])
		if s == "" {
			continue
		}
		if seq == "" {
			seq = s
		}
		if toString(m["accountType"]) == "BROKERAGE" {
			seq = s
			break
		}
	}
	st.AccountSeq = seq
	return seq
}

// 현재가 조회. 반환: 종목→가격, 종목→시각문자열
func (e *engine) fetchPrices(cfg *Config, symbols []string) (map[string]float64, map[string]string) {
	prices := map[string]float64{}
	times := map[string]string{}
	if len(symbols) == 0 {
		return prices, times
	}
	q := url.Values{"symbols": {strings.Join(symbols, ",")}}
	status, data, raw, err := e.toss.apiCall(cfg, "GET", "/api/v1/prices", q, nil, "")
	if status != 200 {
		e.store.engineLog(fmt.Sprintf("현재가 조회 실패 HTTP %d %v %s", status, err, truncate(string(raw), 300)))
		return prices, times
	}
	for _, item := range asList(apiResult(data)) {
		m := asMap(item)
		if m == nil {
			continue
		}
		sym := toString(m["symbol"])
		price, ok := toFloat(m["lastPrice"])
		if sym == "" || !ok {
			continue
		}
		prices[sym] = price
		times[sym] = toString(m["timestamp"])
	}
	return prices, times
}

type holding struct {
	Qty float64
	Avg float64
}

// 보유 조회. 실패 시 nil.
func (e *engine) fetchHoldings(cfg *Config, accountSeq string) map[string]holding {
	status, data, raw, err := e.toss.apiCall(cfg, "GET", "/api/v1/holdings", nil, nil, accountSeq)
	if status != 200 {
		e.store.engineLog(fmt.Sprintf("보유 조회 실패 HTTP %d %v %s", status, err, truncate(string(raw), 300)))
		return nil
	}
	result := apiResult(data)
	var items []interface{}
	if m := asMap(result); m != nil {
		items = asList(m["items"])
	}
	if items == nil {
		items = asList(result)
	}
	if items == nil {
		e.log("보유 조회 응답 형식 오류 · 주문 보류")
		return nil
	}
	out := map[string]holding{}
	for _, item := range items {
		m := asMap(item)
		if m == nil {
			continue
		}
		sym := toString(m["symbol"])
		if sym == "" {
			continue
		}
		qty, valid := toFloat(m["quantity"])
		if !valid || qty < 0 {
			e.log("보유 수량 응답 오류 · 주문 보류")
			return nil
		}
		avg, _ := toFloat(m["averagePurchasePrice"])
		out[sym] = holding{Qty: qty, Avg: avg}
	}
	return out
}

// 미체결 주문 목록. 실패 시 nil.
func (e *engine) fetchOpenOrders(cfg *Config, accountSeq string) []map[string]interface{} {
	q := url.Values{"status": {"OPEN"}}
	status, data, raw, err := e.toss.apiCall(cfg, "GET", "/api/v1/orders", q, nil, accountSeq)
	if status != 200 {
		e.store.engineLog(fmt.Sprintf("미체결 조회 실패 HTTP %d %v %s", status, err, truncate(string(raw), 300)))
		return nil
	}
	result := apiResult(data)
	var items []interface{}
	if m := asMap(result); m != nil {
		items = asList(m["orders"])
	}
	if items == nil {
		items = asList(result)
	}
	if items == nil {
		e.log("미체결 조회 응답 형식 오류 · 주문 보류")
		return nil
	}
	out := []map[string]interface{}{}
	for _, item := range items {
		if m := asMap(item); m != nil {
			out = append(out, m)
		} else {
			e.log("미체결 항목 응답 오류 · 주문 보류")
			return nil
		}
	}
	return out
}

// 매수가능금액. 실패 시 ok=false.
func (e *engine) fetchBuyingPower(cfg *Config, accountSeq string) (float64, bool) {
	q := url.Values{"currency": {"KRW"}}
	status, data, raw, err := e.toss.apiCall(cfg, "GET", "/api/v1/buying-power", q, nil, accountSeq)
	if status != 200 {
		e.store.engineLog(fmt.Sprintf("매수가능금액 조회 실패 HTTP %d %v %s", status, err, truncate(string(raw), 300)))
		return 0, false
	}
	if m := asMap(apiResult(data)); m != nil {
		if v, ok := toFloat(m["cashBuyingPower"]); ok {
			return v, true
		}
	}
	return 0, false
}

func newClientOrderID() string {
	return "eng" + time.Now().In(kst).Format("060102150405") + randomHex(3)
}

// 시장가 주문. 반환: orderId, 결과(ok|rejected|unknown)
func (e *engine) placeMarketOrder(cfg *Config, accountSeq, symbol, side string, qty int64, clientOrderID string) (string, string) {
	body := map[string]interface{}{
		"clientOrderId": clientOrderID,
		"symbol":        symbol,
		"side":          side,
		"orderType":     "MARKET",
		"timeInForce":   "DAY",
		"quantity":      strconv.FormatInt(qty, 10),
	}
	status, data, raw, err := e.toss.apiCall(cfg, "POST", "/api/v1/orders", nil, body, accountSeq)
	var notSent *notSentError
	if errors.As(err, &notSent) {
		// 토큰 발급 단계에서 실패해 주문 요청이 나가지 않았습니다. 상태 불명으로 묶어 두지 않습니다.
		e.store.engineLog(fmt.Sprintf("주문 미전송(%s %s %d주): %v", side, symbol, qty, err))
		return "", "rejected"
	}
	if err != nil {
		e.store.engineLog(fmt.Sprintf("주문 요청 연결 오류(%s %s %d주): %v", side, symbol, qty, err))
		return "", "unknown"
	}
	if m := asMap(apiResult(data)); status >= 200 && status < 300 && m != nil {
		if client := toString(m["clientOrderId"]); client != "" && client != clientOrderID {
			e.log("주문 응답 식별자 불일치 · 상태 확인 대기")
			return "", "unknown"
		}
		if oid := toString(m["orderId"]); oid != "" {
			e.log("주문 접수 " + side + " " + symbol + " · " + clientOrderID + " · 체결 대기")
			return oid, "ok"
		}
	}
	e.store.engineLog(fmt.Sprintf("주문 거부/실패 HTTP %d (%s %s %d주): %s",
		status, side, symbol, qty, truncate(string(raw), 400)))
	// 4xx는 명시적 거부, 그 외(5xx 등)는 접수 여부 불명
	if status >= 400 && status < 500 {
		return "", "rejected"
	}
	return "", "unknown"
}

func (e *engine) cancelOrder(cfg *Config, accountSeq, orderID string) bool {
	status, _, _, err := e.toss.apiCall(cfg, "POST",
		"/api/v1/orders/"+url.PathEscape(orderID)+"/cancel", nil,
		map[string]interface{}{}, accountSeq)
	e.store.engineLog(fmt.Sprintf("주문 취소 요청 %s -> HTTP %d %v", orderID, status, err))
	return status >= 200 && status < 300
}

// 공인 IP 조회 (10분 캐시). 토스 허용 IP 등록 안내용.
var (
	publicIPMu    sync.Mutex
	publicIPValue string
	publicIPAt    time.Time
)

func publicIP() string {
	publicIPMu.Lock()
	defer publicIPMu.Unlock()
	if publicIPValue != "" && time.Since(publicIPAt) < 10*time.Minute {
		return publicIPValue
	}
	status, resp, err := httpRequest("GET", "https://api.ipify.org", nil, nil)
	if err == nil && status == 200 {
		publicIPValue = strings.TrimSpace(string(resp))
		publicIPAt = time.Now()
		return publicIPValue
	}
	return publicIPValue
}
