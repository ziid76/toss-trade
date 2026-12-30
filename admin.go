package main

// 토스 키를 등록하고 자동매매를 설정하는 관리 화면 (/toss-proxy/admin.php).
// 외부 접속 시에는 반드시 HTTPS(Caddy)를 거치세요.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 관리자 세션 (메모리 보관, 서버 재시작 시 로그아웃됨)
type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{sessions: map[string]time.Time{}}
}

func (ss *sessionStore) create() string {
	token := randomHex(32)
	ss.mu.Lock()
	ss.sessions[token] = time.Now().Add(12 * time.Hour)
	ss.mu.Unlock()
	return token
}

func (ss *sessionStore) valid(token string) bool {
	if token == "" {
		return false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	exp, ok := ss.sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(ss.sessions, token)
		return false
	}
	return true
}

func (ss *sessionStore) destroy(token string) {
	ss.mu.Lock()
	delete(ss.sessions, token)
	ss.mu.Unlock()
}

var adminSessions = newSessionStore()

func h(s string) string { return html.EscapeString(s) }

func (s *server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := s.store.loadConfig()
	if cfg == nil {
		// 설정 파일이 없을 때만 최초 설정으로 봅니다. 읽기 실패를 최초 실행으로 처리하면
		// 비밀번호 설정 화면이 다시 열리고 저장된 키가 빈 설정으로 덮어써집니다.
		if s.store.readFailure("config.json") != "" {
			http.Error(w, "설정 파일을 읽지 못했습니다. 서버 로그를 확인하세요.", http.StatusServiceUnavailable)
			return
		}
		cfg = &Config{Trading: defaultTrading()}
	}
	message := ""
	testResult := ""
	engineResult := ""

	// 로그아웃
	if r.URL.Query().Get("logout") != "" {
		if cookie, err := r.Cookie("admin_session"); err == nil {
			adminSessions.destroy(cookie.Value)
		}
		http.SetCookie(w, &http.Cookie{Name: "admin_session", Value: "", Path: "/toss-proxy/", MaxAge: -1})
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
		return
	}

	sessionToken := ""
	if cookie, err := r.Cookie("admin_session"); err == nil {
		sessionToken = cookie.Value
	}
	loggedIn := adminSessions.valid(sessionToken)
	if r.Method == http.MethodGet && r.URL.Query().Get("format") == "entry_shadow" {
		if !loggedIn {
			writeError(w, http.StatusUnauthorized, "관리자 로그인이 필요합니다.")
			return
		}
		args := map[string]any{"limit": "1"}
		for _, k := range []string{"from", "to", "filter", "wait", "horizon", "mode"} {
			if value := r.URL.Query().Get(k); value != "" {
				args[k] = value
			}
		}
		result, err := s.llmQuery("entry_shadow", args)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		data := result.(map[string]any)
		pairs, err := s.store.buyComparisons(data["from"].(string), data["to"].(string), argString(args, "mode"))
		if err != nil {
			writeError(w, 500, "매수 비교 기록 읽기 실패")
			return
		}
		data["buyReviews"] = pairs
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, data)
		return
	}
	if r.Method == "GET" && r.URL.Query().Get("format") == "morning" {
		if !loggedIn {
			writeError(w, 401, "관리자 로그인이 필요합니다.")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(s.store.morningSummary(time.Now(), "")))
		return
	}
	if r.URL.Query().Get("format") == "billing" {
		if !loggedIn {
			writeError(w, 401, "관리자 로그인이 필요합니다.")
			return
		}
		s.handleBilling(w, r, sessionToken)
		return
	}

	setSessionCookie := func(token string) {
		secure := r.Header.Get("X-Forwarded-Proto") == "https" || r.TLS != nil
		http.SetCookie(w, &http.Cookie{
			Name:     "admin_session",
			Value:    token,
			Path:     "/toss-proxy/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   secure,
			MaxAge:   12 * 3600,
		})
	}

	if r.Method == http.MethodPost {
		r.ParseForm()
		form := r.PostForm

		switch {
		// 최초 실행: 관리자 비밀번호 설정
		case cfg.AdminPasswordHash == "" && form.Has("set_password"):
			pw := form.Get("password")
			if len([]rune(pw)) < 10 {
				message = "비밀번호는 10자 이상으로 정해주세요."
			} else {
				cfg.AdminPasswordHash = hashPassword(pw)
				cfg.ProxyToken = randomHex(24)
				if s.store.saveConfig(cfg) == nil && s.store.loadConfig() != nil {
					sessionToken = adminSessions.create()
					setSessionCookie(sessionToken)
					loggedIn = true
					message = "관리자 비밀번호와 프록시 토큰이 생성됐습니다."
				} else {
					cfg = &Config{Trading: defaultTrading()}
					message = "설정 파일을 저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인한 뒤 다시 시도하세요."
				}
			}

		// 로그인
		case cfg.AdminPasswordHash != "" && form.Has("login"):
			if s.checkLogin(r, form.Get("password"), cfg.AdminPasswordHash) {
				sessionToken = adminSessions.create()
				setSessionCookie(sessionToken)
				loggedIn = true
			} else {
				message = "비밀번호가 올바르지 않습니다. 5회 연속 틀리면 일정 시간 로그인이 잠깁니다."
			}

		case loggedIn && !s.validCSRF(r, sessionToken):
			message = "요청이 만료됐습니다. 페이지를 새로고침한 뒤 다시 시도하세요."

		case loggedIn && form.Has("gpt_action"):
			message = s.store.gptAdmin(form)

		// 키 저장 / 토큰 재생성
		case loggedIn && form.Has("save"):
			if v := strings.TrimSpace(form.Get("client_id")); v != "" {
				cfg.ClientID = v
			}
			if v := strings.TrimSpace(form.Get("client_secret")); v != "" {
				cfg.ClientSecret = v
			}
			if form.Has("regen_token") {
				cfg.ProxyToken = randomHex(24)
			}
			if s.store.saveConfig(cfg) == nil {
				s.store.clearToken()
				message = "저장했습니다."
			} else {
				message = "저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인하세요."
			}

		// 연결 테스트
		case loggedIn && form.Has("test"):
			token, err := s.toss.accessToken(cfg, true)
			if err != nil {
				testResult = "실패: " + err.Error()
			} else {
				status, resp, _ := httpRequest("GET", tossAPIBase+"/api/v1/accounts",
					map[string]string{"Authorization": "Bearer " + token}, nil)
				if status == 200 {
					testResult = "성공: 토큰 발급과 계좌 조회가 됩니다."
				} else {
					testResult = "토큰은 발급됐지만 계좌 조회 실패 (HTTP " + strconv.Itoa(status) + "): " + string(resp)
				}
			}

		// 자동매매 설정 저장. 기본값은 꺼짐이며, 실거래는 확인 체크박스가 있어야 켜집니다.
		case loggedIn && form.Has("save_trading"):
			mode := form.Get("mode")
			if mode != "off" && mode != "paper" && mode != "live" {
				mode = "off"
			}
			if mode == "live" && !form.Has("confirm_live") {
				message = "실거래를 켜려면 위험 확인 체크박스에 체크해야 합니다. 모드는 변경되지 않았습니다."
				mode = cfg.settings().Mode
			}
			budget, _ := strconv.ParseInt(strings.TrimSpace(form.Get("budget")), 10, 64)
			maxTrades, _ := strconv.Atoi(strings.TrimSpace(form.Get("max_trades")))
			lossLimit, _ := strconv.ParseInt(strings.TrimSpace(form.Get("daily_loss_limit")), 10, 64)
			perPosition, _ := strconv.ParseInt(strings.TrimSpace(form.Get("per_position_limit")), 10, 64)
			universe := strings.FieldsFunc(form.Get("universe"), func(c rune) bool {
				return c == ',' || c == ' ' || c == '\t' || c == '\n' || c == '\r'
			})
			partialPct, _ := strconv.ParseFloat(strings.TrimSpace(form.Get("partial_take_profit_pct")), 64)
			trailActPct, _ := strconv.ParseFloat(strings.TrimSpace(form.Get("trailing_activation_pct")), 64)
			trailDropPct, _ := strconv.ParseFloat(strings.TrimSpace(form.Get("trailing_drop_pct")), 64)
			period, err := strconv.Atoi(form.Get("periodic_minutes"))
			if err != nil || period != 0 && (period < 5 || period > 120) {
				message = "정기 검토는 0 또는 5~120분을 입력하세요."
				break
			}
			stopCoolMin, _ := strconv.Atoi(strings.TrimSpace(form.Get("stop_loss_cooldown_min")))
			stopReentry, _ := strconv.Atoi(strings.TrimSpace(form.Get("stop_loss_reentry_limit")))
			devCapPct, _ := strconv.ParseFloat(strings.TrimSpace(form.Get("avg30_deviation_cap_pct")), 64)
			pct := func(name string) float64 {
				v, _ := strconv.ParseFloat(strings.TrimSpace(form.Get(name)), 64)
				return v
			}
			stopAmount, _ := strconv.ParseInt(strings.TrimSpace(form.Get("stop_loss_amount")), 10, 64)
			// 배포 전에 열어 둔 화면에는 새 입력란이 없습니다. 그 화면에서 저장해도 진입 필터가 꺼지지 않도록 기존 값을 유지합니다.
			prev := cfg.settings()
			minAtr, allowFailed, skipBuy := prev.MinAtrPct, prev.AllowFailedSignal, prev.SkipBuyReview
			if form.Has("entry_filter_fields") {
				minAtr, allowFailed, skipBuy = floatPtr(pct("min_atr_pct")), !form.Has("block_failed_signal"), form.Has("skip_buy_review")
			}
			disableOpening := prev.DisableOpeningExtension
			if form.Has("opening_extension_field") {
				disableOpening = !form.Has("opening_extension")
			}
			autoSplit := prev.TrailingAutoSplit
			if form.Has("auto_split_field") {
				autoSplit = form.Has("trailing_auto_split")
			}
			allowReversal := prev.AllowReversalSignal
			if form.Has("reversal_field") {
				allowReversal = !form.Has("block_reversal_signal")
			}
			cfg.Trading = normalizeTrading(TradingSettings{
				Mode:             mode,
				Budget:           budget,
				MaxTrades:        maxTrades,
				DailyLossLimit:   lossLimit,
				PerPositionLimit: perPosition,
				Universe:         universe,
				// 기본은 Muse 판단 대기 ON. '기계적 진입' 체크 시에만 판단 없이 진입합니다.
				RequireMuse:  !form.Has("mechanical_entry"),
				PrimaryModel: cfg.settings().PrimaryModel,
				// 매도 방식(전량거래/부분거래/트레일링)과 파라미터. sell_mode.go 참조.
				SellMode:            form.Get("sell_mode"),
				AllowSameDayReentry: form.Has("allow_same_day_reentry"),
				DisableShadowReview: form.Has("disable_shadow_review"),
				BEApply:             form.Has("be_apply") && (mode == "paper" || mode == "live" && form.Has("confirm_live")),
				BEPolicy:            form.Get("be_policy"),
				PeriodicMinutes:     &period, PeriodicLive: form.Has("periodic_live"),
				PartialTakeProfitPct:    partialPct,
				TrailingActivationPct:   trailActPct,
				TrailingDropPct:         trailDropPct,
				StopLossCooldownMin:     &stopCoolMin,
				StopLossReentryLimit:    &stopReentry,
				Avg30DeviationCapPct:    devCapPct,
				DisableOpeningExtension: disableOpening,
				StopLossPct:             pct("stop_loss_pct"),
				TakeProfitPct:           pct("take_profit_pct"),
				StopLossAmount:          stopAmount,
				MomentumMinPct:          pct("momentum_min_pct"),
				MomentumMaxPct:          pct("momentum_max_pct"),
				ApprovalDriftPct:        pct("approval_drift_pct"),
				IndexCrashPct:           pct("index_crash_pct"),
				IndexRecoveryPP:         pct("index_recovery_pp"),
				EntryStart:              strings.TrimSpace(form.Get("entry_start")),
				EntryEnd:                strings.TrimSpace(form.Get("entry_end")),
				ProfitProtectPct:        floatPtr(pct("profit_protect_pct")),
				StopAtrMult:             pct("stop_atr_mult"),
				StopLossMinPct:          pct("stop_loss_min_pct"),
				MinRelVolume:            floatPtr(pct("min_rel_volume")),
				MinAtrPct:               minAtr,
				AllowFailedSignal:       allowFailed,
				SkipBuyReview:           skipBuy,
				AllowReversalSignal:     allowReversal,
				TrailingRecheckPct:      floatPtr(pct("trailing_recheck_pct")),
				TrailingPartialPct:      floatPtr(pct("trailing_partial_pct")),
				TrailingRestDropPct:     pct("trailing_rest_drop_pct"),
				TrailingAutoSplit:       autoSplit,
			})
			cfg.TradingSet = true
			if s.store.saveConfig(cfg) == nil {
				s.store.engineLog("관리 화면에서 거래 설정 변경: 모드=" + mode +
					", 한도=" + fmtNum(float64(cfg.Trading.Budget)) + "원" +
					", 매도 방식=" + sellModeLabel(cfg.Trading.SellMode) + ", " + cfg.Trading.rulesSummary())
				if message == "" {
					message = "거래 설정을 저장했습니다. 현재 모드: " + mode
				}
			} else {
				message = "거래 설정을 저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인하세요."
			}

		// 명령 전용 토큰 만들기/해제. 설정하면 후보 전송·판단 명령·엔진 실행은 이 토큰만 받습니다.
		case loggedIn && form.Has("command_token"):
			if form.Get("command_token") == "clear" {
				cfg.CommandToken = ""
			} else {
				cfg.CommandToken = randomHex(24)
			}
			if s.store.saveConfig(cfg) != nil {
				message = "명령 토큰 설정을 저장하지 못했습니다."
			} else if cfg.CommandToken == "" {
				s.store.engineLog("관리 화면에서 명령 전용 토큰을 해제했습니다.")
				message = "명령 전용 토큰을 해제했습니다. 후보 전송과 판단 명령은 다시 프록시 토큰으로 받습니다."
			} else {
				s.store.engineLog("관리 화면에서 명령 전용 토큰을 새로 만들었습니다.")
				message = "명령 전용 토큰을 만들었습니다. 후보 전송·판단 명령을 보내는 쪽의 X-Proxy-Token 값을 이 토큰으로 바꿔야 합니다."
			}

		// 분석 토큰(외부 LLM 조회용, 읽기 전용) 만들기/해제.
		case loggedIn && form.Has("analysis_token"):
			if form.Get("analysis_token") == "clear" {
				cfg.AnalysisToken = ""
			} else {
				cfg.AnalysisToken = randomHex(24)
			}
			if s.store.saveConfig(cfg) != nil {
				message = "분석 토큰 설정을 저장하지 못했습니다."
			} else if cfg.AnalysisToken == "" {
				s.store.engineLog("관리 화면에서 분석 토큰을 해제했습니다.")
				message = "분석 토큰을 해제했습니다. 이 토큰을 쓰던 도구는 더 이상 조회할 수 없습니다."
			} else {
				s.store.engineLog("관리 화면에서 분석 토큰을 새로 만들었습니다.")
				message = "분석 토큰을 만들었습니다. 외부 LLM·분석 도구에는 이 토큰만 알려 주세요(조회 전용)."
			}

		// 킬스위치: 즉시 끄기 (신규 진입 중단, 보유분은 엔진이 계속 관리)
		case loggedIn && form.Has("kill"):
			trading := cfg.settings()
			trading.Mode = "off"
			cfg.Trading = trading
			cfg.TradingSet = true
			// 저장이 실패했는데 "껐습니다"라고 알리면 엔진은 계속 거래합니다. 다시 읽어 확인합니다.
			err := s.store.saveConfig(cfg)
			if saved := s.store.loadConfig(); err != nil || saved == nil || saved.settings().Mode != "off" {
				s.store.alert("kill-switch-failed", "킬스위치 저장 실패: 거래가 꺼지지 않았습니다. 데이터 폴더 상태를 확인하세요.")
				message = "거래를 끄지 못했습니다(설정 저장 실패). 엔진은 이전 모드로 계속 동작합니다. 서버의 데이터 폴더 권한과 용량을 확인하세요."
				break
			}
			s.store.engineLog("킬스위치: 관리 화면에서 거래를 껐습니다.")
			message = "거래를 껐습니다. 신규 진입은 중단되고, 보유분이 있으면 익절/손절/강제 청산 규칙은 계속 적용됩니다."

		// 보유분 강제 청산 요청 (다음 엔진 실행 때 시장가 매도)
		case loggedIn && form.Has("force_close"):
			s.store.mu.Lock()
			st := s.store.loadState()
			st.ForceClose = true
			err := s.store.saveState(st)
			s.store.mu.Unlock()
			if err != nil {
				s.store.alert("force-close-failed", "강제 청산 요청 저장 실패: "+err.Error())
				message = "강제 청산 요청을 저장하지 못했습니다. 청산이 예약되지 않았습니다: " + err.Error()
				break
			}
			s.store.engineLog("관리 화면에서 보유분 강제 청산을 요청했습니다.")
			message = "강제 청산을 요청했습니다. 다음 엔진 실행(최대 1분) 때 시장가로 매도합니다."

		// 엔진 1회 수동 실행
		case loggedIn && form.Has("run_engine"):
			engineResult = s.engine.tick("admin")

		// 기존 engine.log에서 과거 거래 이력 복구 (중복 방지)
		case loggedIn && form.Has("import_logs"):
			added, updated, skipped, impErr := importTradesFromLog(s.store)
			if impErr != nil {
				message = "로그 복구 실패: " + impErr.Error()
			} else {
				message = "로그 거래 이력 복구 완료: 신규 " + strconv.Itoa(added) +
					"건 추가, " + strconv.Itoa(updated) + "건 갱신, " +
					strconv.Itoa(skipped) + "건 중복 건너뜀"
			}
		}
		// POST 후 최신 설정 다시 읽기
		if fresh := s.store.loadConfig(); fresh != nil {
			cfg = fresh
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(s.renderAdmin(cfg, loggedIn, sessionToken, message, testResult, engineResult)))
}

// CSRF 토큰: 세션 토큰에서 파생 (PHP 버전에는 없던 보호를 추가)
func csrfToken(sessionToken string) string {
	if sessionToken == "" {
		return ""
	}
	return hashPasswordPrefix(sessionToken)
}

func hashPasswordPrefix(s string) string {
	// 세션 토큰 자체를 폼에 노출하지 않도록 해시만 사용
	sum := sha256.Sum256([]byte("csrf:" + s))
	return hex.EncodeToString(sum[:16])
}

func (s *server) validCSRF(r *http.Request, sessionToken string) bool {
	return sessionToken != "" && r.PostForm.Get("csrf") == csrfToken(sessionToken)
}

// 로그인 폼(POST, login 필드) 처리 공용 헬퍼. today/backtest 화면이 같은
// 로그인 폼(renderTodayLogin)을 쓰므로, 폼이 제출되는 모든 화면 핸들러가
// 이 처리를 거쳐야 합니다. ParseForm 이후에 호출하세요.
// 반환: 새 세션 토큰(성공 시), 로그인 시도 여부, 성공 여부.
func (s *server) tryLogin(w http.ResponseWriter, r *http.Request, cfg *Config) (string, bool, bool) {
	if r.Method != http.MethodPost || cfg.AdminPasswordHash == "" || !r.PostForm.Has("login") {
		return "", false, false
	}
	if !s.checkLogin(r, r.PostForm.Get("password"), cfg.AdminPasswordHash) {
		return "", true, false
	}
	token := adminSessions.create()
	secure := r.Header.Get("X-Forwarded-Proto") == "https" || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     "admin_session",
		Value:    token,
		Path:     "/toss-proxy/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   12 * 3600,
	})
	return token, true, true
}

func (s *server) renderAdmin(cfg *Config, loggedIn bool, sessionToken, message, testResult, engineResult string) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="ko">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>토스 프록시 · 엔진 관리</title>
<style>
:root{
  --bg:#f3f5f9;
  --card:#ffffff;
  --line:#e5e7eb;
  --line-soft:#f1f5f9;
  --text:#0f172a;
  --muted:#64748b;
  --primary:#2563eb;
  --primary-soft:#eff6ff;
  --pos:#059669;
  --pos-soft:#ecfdf5;
  --neg:#e11d48;
  --neg-soft:#fff1f2;
  --warn:#d97706;
  --warn-soft:#fffbeb;
  --slate-soft:#f1f5f9;
  --shadow:0 1px 3px rgba(15,23,42,.05),0 6px 18px rgba(15,23,42,.04);
}
*{box-sizing:border-box}
html,body{margin:0;padding:0;background:var(--bg);color:var(--text);font-family:-apple-system,BlinkMacSystemFont,"Pretendard","Apple SD Gothic Neo","Malgun Gothic",sans-serif;-webkit-font-smoothing:antialiased;line-height:1.5}
.num{font-variant-numeric:tabular-nums}
.wrap{max-width:1120px;margin:0 auto;padding:16px 14px 48px}
@media(min-width:768px){.wrap{padding:24px 24px 64px}}

/* Auth card */
.auth-wrap{min-height:100vh;display:flex;align-items:center;justify-content:center;padding:20px}
.auth-card{width:100%;max-width:420px;background:var(--card);border:1px solid var(--line);border-radius:20px;padding:28px 24px;box-shadow:0 12px 32px rgba(15,23,42,.06)}
.eyebrow{font-size:12px;font-weight:700;letter-spacing:.04em;color:var(--primary);text-transform:uppercase;margin-bottom:6px}
.auth-card h1{margin:0 0 8px;font-size:22px;font-weight:800;letter-spacing:-.02em}
.auth-card p{margin:0 0 18px;color:var(--muted);font-size:14px}

/* Topbar */
.topbar{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;margin-bottom:18px}
.brand{display:flex;align-items:center;gap:10px}
.brand-dot{width:10px;height:10px;border-radius:999px;background:#94a3b8;flex-shrink:0}
.brand-dot.live{background:var(--pos);box-shadow:0 0 0 4px rgba(5,150,105,.15)}
.brand-dot.paper{background:var(--primary);box-shadow:0 0 0 4px rgba(37,99,235,.15)}
.brand h1{margin:0;font-size:20px;font-weight:800;letter-spacing:-.02em}
.brand-sub{font-size:12px;color:var(--muted);margin-top:2px}
.actions{display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.pill{display:inline-flex;align-items:center;gap:5px;padding:6px 12px;border-radius:999px;font-size:12px;font-weight:700;border:1px solid var(--line);background:var(--card);color:var(--text);text-decoration:none;cursor:pointer}
.pill.mode-live{background:var(--pos-soft);color:var(--pos);border-color:#a7f3d0}
.pill.mode-paper{background:var(--primary-soft);color:var(--primary);border-color:#bfdbfe}
.pill.mode-off{background:var(--slate-soft);color:var(--muted)}
.pill:hover{filter:brightness(.98)}

/* Layout & Cards */
.grid-2{display:grid;grid-template-columns:1fr;gap:16px;margin-bottom:16px}
@media(min-width:920px){.grid-2{grid-template-columns:1fr 1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:18px;padding:18px;box-shadow:var(--shadow);margin-bottom:16px}
.grid-2 .card{margin-bottom:0}
.card-head{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;margin-bottom:14px}
.card-title{font-size:16px;font-weight:800;letter-spacing:-.01em;margin:0}
.card-sub{font-size:12px;color:var(--muted)}

/* Alerts */
.msg{background:var(--pos-soft);color:#065f46;border:1px solid #a7f3d0;padding:12px 14px;border-radius:12px;font-size:13px;font-weight:600;margin-bottom:14px}
.warn{background:var(--warn-soft);color:#92400e;border:1px solid #fde68a;padding:12px 14px;border-radius:12px;font-size:13px;margin-bottom:14px;line-height:1.5}
code{word-break:break-all;background:var(--slate-soft);padding:3px 7px;border-radius:6px;font-size:12px;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace}

/* Forms */
label.field{display:block;margin-top:14px;font-size:13px;font-weight:700;color:#334155}
label.check{display:flex;align-items:flex-start;gap:8px;margin-top:10px;font-size:13px;color:var(--text);cursor:pointer}
label.check input{margin-top:3px;flex-shrink:0}
input[type=text],input[type=password],textarea{width:100%;padding:11px 13px;margin-top:6px;border:1px solid #d1d5db;border-radius:12px;font-size:14px;background:#fff;color:var(--text);font-family:inherit;outline:none;transition:border-color .15s,box-shadow .15s}
input[type=text]:focus,input[type=password]:focus,textarea:focus{border-color:var(--primary);box-shadow:0 0 0 3px rgba(37,99,235,.12)}
.form-grid{display:grid;grid-template-columns:1fr;gap:0 14px}
@media(min-width:640px){.form-grid{grid-template-columns:repeat(3,minmax(0,1fr))}}
.radio-row{display:flex;flex-wrap:wrap;gap:8px;margin-top:8px}
.radio-pill{display:inline-flex;align-items:center;gap:6px;padding:8px 12px;border:1px solid var(--line);border-radius:12px;font-size:13px;font-weight:600;background:#fafbfd;cursor:pointer}

.btn-row{display:flex;flex-wrap:wrap;gap:8px;margin-top:16px}
button{padding:10px 16px;border:1px solid var(--line);border-radius:12px;background:var(--card);color:var(--text);font-size:13px;font-weight:700;cursor:pointer;font-family:inherit;transition:filter .15s}
button:hover{filter:brightness(.97)}
button.primary{background:var(--text);color:#fff;border-color:var(--text)}
button.danger{background:var(--neg-soft);color:var(--neg);border-color:#fecdd3}
button.warn-btn{background:var(--warn-soft);color:var(--warn);border-color:#fde68a}
.btn-full{width:100%;padding:12px 16px;font-size:15px}

/* GPT settings and side-by-side evaluations */
.ai{overflow-wrap:anywhere}
.ai-grid{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:14px;align-items:end}
.ai label.field{margin:0;min-width:0}
.ai select,.ai input[type=number],.ai input[type=password]{display:block;width:100%;min-width:0;height:44px;padding:0 12px;margin-top:6px;border:1px solid #d1d5db;border-radius:12px;background:white;color:var(--text);font-family:inherit;font-size:14px;font-weight:400}
.ai select:focus,.ai input:focus{outline:2px solid var(--primary);outline-offset:1px}
.ai-block{border-top:1px solid var(--line);margin-top:18px;padding-top:16px}
.ai-note{border-radius:12px;background:var(--slate-soft);color:#475569;font-size:13px;padding:12px 14px}
.ai-note{background:var(--primary-soft);margin:14px 0 0}
.ai fieldset{border:0;padding:0;margin:18px 0 0;min-width:0}
.ai legend,.ai summary{font-size:13px;font-weight:700;padding:0}
.ai-picks,.ai-tools,.ai-actions{display:flex;gap:10px;flex-wrap:wrap;align-items:center}
.ai-picks{margin-top:8px}
.ai-picks label,.ai-badge{display:inline-flex;gap:7px;align-items:center;font-size:13px;border-radius:10px;padding:9px 12px;background:#fafbfd;border:1px solid var(--line);cursor:pointer}
.ai-picks input{margin:0;accent-color:var(--primary)}
.ai-picks label:has(:checked){background:var(--primary-soft);border-color:#93c5fd;color:#1d4ed8}
.ai-picks label:has(:disabled),.ai button:disabled{opacity:.5;cursor:default}
.ai-tools{align-items:end}
.ai-tools label{flex:0 1 330px}
.ai-tools button{height:44px}
.ai-tools .danger{margin-left:auto}
.billing{display:flex;flex-wrap:wrap;gap:10px 20px;align-items:center;padding:10px 14px;border:1px solid var(--line);border-radius:12px;font-size:12px}
.billing strong{display:block;font-size:16px;font-variant-numeric:tabular-nums}
.billing-meta{flex-basis:100%;font-size:12px;overflow-wrap:anywhere}
.ai-badge{padding:4px 10px;font-size:12px;font-weight:700;cursor:default;border:0;background:var(--primary-soft);color:var(--primary);width:fit-content}
.ai-badge[data-v=approve]{color:#047857;background:var(--pos-soft)}
.ai-badge[data-v=reject],.ai-badge[data-v=error]{color:#be123c;background:var(--neg-soft)}
.ai summary{cursor:pointer}
.ai summary span{margin-left:8px;font-weight:400}
@media(max-width:760px){.ai-grid{grid-template-columns:1fr}.ai-tools label{flex-basis:100%}.ai-tools .danger{margin-left:0}.ai summary span{display:block;margin:4px 0}.ai-actions{align-items:flex-start;flex-direction:column}}

/* Status items */
.stat-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:10px;margin-bottom:14px}
.stat-box{background:#fafbfd;border:1px solid var(--line-soft);border-radius:12px;padding:10px 12px}
.stat-box span{display:block;font-size:11px;color:var(--muted);font-weight:600}
.stat-box strong{display:block;font-size:14px;margin-top:2px}
.list-clean{margin:8px 0 0;padding-left:18px;font-size:13px;color:var(--text)}
.list-clean li{margin-bottom:4px}
.sub-title{font-size:13px;font-weight:800;margin:14px 0 6px;color:#334155}
pre.logbox{margin:0;background:#0f172a;color:#e2e8f0;padding:14px;border-radius:12px;font-size:11.5px;line-height:1.5;overflow:auto;max-height:320px}
.empty{padding:24px 12px;text-align:center;color:var(--muted);font-size:13px;background:#fafbfd;border:1px dashed var(--line);border-radius:14px}
.log-scroll{overflow:auto;max-height:440px;border:1px solid var(--line);border-radius:12px;-webkit-overflow-scrolling:touch}
.log-table{width:100%;border-collapse:collapse;font-size:12.5px;min-width:560px}
.log-table th{position:sticky;top:0;background:var(--slate-soft);text-align:left;font-size:12px;font-weight:700;color:var(--muted);padding:9px 10px;border-bottom:1px solid var(--line);white-space:nowrap;z-index:1}
.log-table td{padding:8px 10px;border-bottom:1px solid var(--line-soft);vertical-align:top}
.log-table tr:last-child td{border-bottom:none}
.log-time{white-space:nowrap;color:var(--muted)}
.log-msg{word-break:break-word;line-height:1.45}
.log-badge{display:inline-flex;align-items:center;padding:3px 8px;border-radius:999px;font-size:11px;font-weight:700;white-space:nowrap;background:var(--slate-soft);color:var(--muted)}
.log-badge.log-buy{background:var(--primary-soft);color:var(--primary)}
.log-badge.log-sell{background:var(--neg-soft);color:var(--neg)}
.log-badge.log-pos{background:var(--pos-soft);color:var(--pos)}
.log-badge.log-warn{background:var(--warn-soft);color:var(--warn)}
` + morningCSS + `
</style>
</head>
<body>
`)

	if cfg.AdminPasswordHash == "" {
		b.WriteString(`<div class="auth-wrap"><div class="auth-card">
  <div class="eyebrow">Initial Setup</div>
  <h1>관리자 비밀번호 설정</h1>
  <p>처음 실행입니다. 10자 이상의 관리자 비밀번호를 정해주세요.</p>`)
		if message != "" {
			b.WriteString(`<div class="msg">` + h(message) + `</div>`)
		}
		b.WriteString(`
  <form method="post">
    <label class="field">관리자 비밀번호 (10자 이상)</label>
    <input type="password" name="password" placeholder="10자 이상 입력" required autofocus>
    <div class="btn-row"><button class="primary btn-full" type="submit" name="set_password" value="1">설정하기</button></div>
  </form>
</div></div>`)
	} else if !loggedIn {
		b.WriteString(`<div class="auth-wrap"><div class="auth-card">
  <div class="eyebrow">Quant Admin</div>
  <h1>토스 프록시 · 엔진 관리</h1>
  <p>API 키, 자동매매 설정 및 긴급 제어를 위해 로그인하세요.</p>`)
		if message != "" {
			b.WriteString(`<div class="warn">` + h(message) + `</div>`)
		}
		b.WriteString(`
  <form method="post">
    <label class="field">관리자 비밀번호</label>
    <input type="password" name="password" placeholder="비밀번호 입력" required autofocus>
    <div class="btn-row"><button class="primary btn-full" type="submit" name="login" value="1">로그인</button></div>
  </form>
  <p style="margin:14px 0 0;text-align:center;font-size:13px"><a href="today" style="color:var(--muted);text-decoration:none">퀀트 대시보드 (today)</a></p>
</div></div>`)
	} else {
		set := cfg.settings()
		st := s.store.loadState()
		modeText := "꺼짐"
		if roles := s.store.gptSettings(); roles.internal() {
			set.PrimaryModel = roles.Model
			if roles.Mode == "paused" {
				set.PrimaryModel = "중지"
			}
		}
		if set.Mode == "paper" {
			modeText = "모의투자"
		} else if set.Mode == "live" {
			modeText = "실거래"
		}
		csrf := `<input type="hidden" name="csrf" value="` + h(csrfToken(sessionToken)) + `">`
		ip := publicIP()
		if ip == "" {
			ip = "확인 실패"
		}
		clientIDPlaceholder := "토스증권 WTS에서 발급받은 값"
		if cfg.ClientID != "" {
			clientIDPlaceholder = "저장됨 (바꿀 때만 입력)"
		}
		clientSecretPlaceholder := "토스증권 WTS에서 발급받은 값"
		if cfg.ClientSecret != "" {
			clientSecretPlaceholder = "저장됨 (바꿀 때만 입력)"
		}
		checked := func(cond bool) string {
			if cond {
				return " checked"
			}
			return ""
		}

		b.WriteString(`<div class="wrap console">
  <header class="topbar">
    <div class="brand">
      <span class="brand-dot ` + h(set.Mode) + `"></span>
      <div>
<h1>자동매매 관리</h1>
<div class="brand-sub">토스증권 · 거래 엔진</div>
      </div>
    </div>
    <div class="actions">
      <span class="pill mode-` + h(set.Mode) + `">` + h(modeText) + ` · 주도 모델 ` + h(set.PrimaryModel) + `</span>
      <a class="pill" href="today">퀀트 대시보드</a>
      <a class="pill" href="backtest">모델 백테스트</a>
      <a class="pill" href="?logout=1">로그아웃</a>
    </div>
  </header>
`)
		if message != "" {
			b.WriteString(`<div class="msg">` + h(message) + `</div>`)
		}
		if testResult != "" {
			b.WriteString(`<div class="msg">` + h(testResult) + `</div>`)
		}
		if engineResult != "" {
			b.WriteString(`<div class="msg">엔진 실행 결과: ` + h(engineResult) + `</div>`)
		}

		b.WriteString(adminNavigation + `<div data-report="morning" data-title="오전 종목 추천"><div id="morningAdmin">` + s.store.morningSummary(time.Now(), "") + `</div>
<script>
let lastMorningHTML='';
setInterval(async function(){
 const box=document.getElementById('morningAdmin');
 if(document.hidden || box.querySelector('details[open]'))return;
 try{
 const res=await fetch('?format=morning',{cache:'no-store'});
 if(res.ok && !res.redirected){
 const html=await res.text();
 if(!box.querySelector('details[open]') && html!==lastMorningHTML){box.innerHTML=html;lastMorningHTML=html;}
 }
 }catch(e){console.error(e)}
},30000);
</script>`)
		lastRun := "없음"
		if st.LastRun > 0 {
			lastRun = time.Unix(st.LastRun, 0).In(kst).Format("2006-01-02 15:04:05")
		}

		b.WriteString(`  ` + s.store.morningPanel(csrf) + `</div><div data-view="access"><h2 class="page-name">API 키·토큰</h2><p class="page-intro">토스증권 연결과 외부 서비스의 조회·명령 권한을 관리합니다.</p>
    <section class="card">
      <div class="card-head">
        <h2 class="card-title">토스증권 연결</h2>
        <span class="card-sub">서버 공인 IP: <code>` + h(ip) + `</code></span>
      </div>
      <p class="warn" style="margin-top:0">토스증권 WTS → Open API 허용 IP에 위 공인 IP를 등록하세요.</p>
      <form method="post">` + csrf + `
        <label class="field">클라이언트 ID (client_id)</label>
        <input type="text" name="client_id" placeholder="` + h(clientIDPlaceholder) + `">
        <label class="field">클라이언트 비밀번호 (client_secret)</label>
        <input type="password" name="client_secret" placeholder="` + h(clientSecretPlaceholder) + `">
        <label class="check"><input type="checkbox" name="regen_token"> 프록시 토큰 새로 만들기 (기존 토큰 무효화)</label>
        <div class="btn-row">
          <button class="primary" type="submit" name="save" value="1">연결 설정 저장</button>
          <button type="submit" name="test" value="1">연결 테스트</button>
        </div>
      </form>
</section><section class="card"><h2 class="card-title">서비스별 접근 토큰</h2><div class="guide">조회만 필요한 서비스에는 분석 토큰을 사용하세요. 토큰을 다시 만들면 기존 연결 정보도 변경해야 합니다.</div>
      <div class="sub-title">프록시 토큰 (공간 연결 화면에 입력)</div>
      <div><code>` + h(cfg.ProxyToken) + `</code></div>
      <div class="sub-title">명령 전용 토큰 (선택)</div>
      <p class="card-sub">만들면 후보 전송(candidates)·판단 명령(decision)·엔진 실행(engine)은 이 토큰만 받고, 위 프록시 토큰은 시세 중계와 상태·대시보드 조회에만 쓰입니다. 조회용 토큰이 노출돼도 주문을 움직이는 명령은 보낼 수 없게 됩니다. 만든 뒤에는 명령을 보내는 쪽의 X-Proxy-Token 값을 이 토큰으로 바꿔야 합니다.</p>
      <div><code>` + h(commandTokenLabel(cfg)) + `</code></div>
      <form method="post">` + csrf + `
        <div class="btn-row">
          <button type="submit" name="command_token" value="new">명령 토큰 만들기 (기존 값 무효화)</button>
          <button type="submit" name="command_token" value="clear">사용 안 함</button>
        </div>
      </form>
      <div class="sub-title">분석 토큰 · 외부 LLM 조회용 (읽기 전용)</div>
      <p class="card-sub">Claude·ChatGPT·Gemini 같은 다른 LLM이나 분석 도구가 현재 상황, 일간 거래 결과, 신호·판단 기록, 성과, 로그를 읽을 때 쓰는 토큰입니다. 이 토큰으로는 주문·판단 명령·토스 API 중계를 할 수 없습니다.
      조회 API <code>GET https://(이 서버 주소)/toss-proxy/api</code> · MCP <code>https://(이 서버 주소)/toss-proxy/mcp</code> · 헤더 <code>Authorization: Bearer 토큰</code>. 사용법은 README의 "외부 LLM 연동"을 보세요.</p>
      <div><code>` + h(analysisTokenLabel(cfg)) + `</code></div>
      <form method="post">` + csrf + `
        <div class="btn-row">
          <button type="submit" name="analysis_token" value="new">분석 토큰 만들기 (기존 값 무효화)</button>
          <button type="submit" name="analysis_token" value="clear">사용 안 함</button>
        </div>
      </form>
      <div class="sub-title">운영 경보</div>
      <p class="card-sub">` + h(alertStatusLabel()) + `</p>
    </section>
</div><div data-view="overview">

    <section class="card">
      <div class="card-head">
        <h2 class="card-title">거래 현황</h2>
        <span class="card-sub num">마지막 실행: ` + h(lastRun) + `</span>
      </div>
      <div class="stat-grid">
        <div class="stat-box"><span>현재 모드</span><strong>` + h(modeText) + `</strong></div>
        <div class="stat-box"><span>오늘 진입</span><strong class="num">` + strconv.Itoa(st.TradesToday) + ` / ` + strconv.Itoa(set.MaxTrades) + `회</strong></div>
        <div class="stat-box"><span>오늘 실현손익</span><strong class="num">` + fmtNum(st.RealizedToday) + `원</strong></div>
        <div class="stat-box"><span>보유 / 잔여 한도</span><strong class="num">` + strconv.Itoa(len(st.positions())) + `종목 · ` + fmtNum(float64(set.Budget)-st.investedAmount()) + `원</strong></div>
        <div class="stat-box"><span>매도 방식</span><strong>` + h(sellModeLabel(set.SellMode)) + `</strong></div>
      </div>
<div class="link-row"><button type="button" class="quick" data-open="candidates">매수 후보와 지수 보기</button><button type="button" class="quick" data-open="morning">오전 추천 보기</button><button type="button" class="quick" data-open="logs">엔진 로그 보기</button></div>







`)
		if pos := st.positions(); len(pos) > 0 {
			b.WriteString(`<div class="sub-title">보유 종목 (투입 합계 ` + fmtNum(st.investedAmount()) + `원)</div><ul class="list-clean">`)
			for _, p := range pos {
				extra := ""
				if b := p.BEHold; b != nil {
					extra += fmt.Sprintf(", 본전 손절 관찰 · 하한 %.2f원 · %s까지", b.Floor, unixText(b.Until))
				}
				if p.PartialSold {
					extra += ", 부분 익절 완료(본전 손절 " + fmtNum(p.StopPrice) + "원)"
				}
				if p.TrailingActive {
					extra += ", 트레일링 활성(최고가 " + fmtNum(p.HighPrice) + "원)"
				}
				b.WriteString(`<li class="num">` + h(s.store.symbolLabel(p.Symbol)) + ` ` + strconv.FormatInt(p.Qty, 10) + `주 @ ` +
					fmtNum(p.EntryPrice) + `원 (` + h(p.Mode) + `, ` +
					time.Unix(p.EntryTime, 0).In(kst).Format("15:04:05") + ` 진입` + h(extra) + `)</li>`)
			}
			b.WriteString(`</ul>`)
		} else {
			b.WriteString(`<div class="sub-title">보유 종목</div><p class="card-sub" style="margin:0">보유 종목 없음</p>`)
		}

		b.WriteString(`<div data-report="candidates" data-title="매수 후보와 시장 지수"><section class="card"><div class="sub-title">Muse 후보 목록</div>`)
		if cand := s.store.loadCandidates(); cand != nil {
			today := time.Now().In(kst).Format("2006-01-02")
			status := "만료됨 (진입 안 함)"
			if candidatesActive(cand, today) {
				status = "사용 중"
			}
			b.WriteString(`<p class="card-sub" style="margin:0">기준일 ` + h(cand.Date) + ` · 수신 ` +
				time.Unix(cand.ReceivedAt, 0).In(kst).Format("2006-01-02 15:04:05") +
				` · ` + status + `</p><ul class="list-clean">`)
			for _, c := range cand.Candidates {
				line := h(c.Symbol)
				market, estimated := marketForSymbol(c.Symbol, map[string]string{c.Symbol: c.Market})
				line += " · " + market
				if estimated {
					line += " (기본값)"
				}
				if c.Name != "" {
					line += " (" + h(c.Name) + ")"
				}
				if c.Reason != "" {
					line += " - " + h(c.Reason)
				}
				b.WriteString(`<li>` + line + `</li>`)
			}
			b.WriteString(`</ul>`)
		} else {
			b.WriteString(`<p class="card-sub" style="margin:0">수신된 Muse 후보 없음</p>`)
		}

		day := time.Now().In(kst).Format("2006-01-02")
		origins := s.store.origins(day)
		active := s.store.effectiveUniverse(day)
		fmt.Fprintf(&b, `<div class="sub-title">현재 진입 후보 %d종목 · 선정 주체</div><ul class="list-clean">`, len(active))
		if len(active) == 0 {
			b.WriteString("<li>진입 후보 없음</li>")
		}
		for _, sym := range active {
			fmt.Fprintf(&b, "<li>%s · %s</li>", h(origins[sym]), h(s.store.symbolLabel(sym)))
		}
		b.WriteString("</ul>")
		b.WriteString(`<div class="sub-title">진입 지수 필터</div><p class="card-sub">` + fmt.Sprintf("전일 대비 %.2g%% 이하이고 저점 대비 회복이 %.2g%%p 미만이면", set.indexCrashRate(), set.indexRecoveryMin()) + ` 해당 종목의 신규 진입을 10분간 보류합니다(기준은 아래 설정에서 조정). 아래는 신호 확인 시점의 기록입니다.</p>`)
		for _, market := range []string{"KOSPI", "KOSDAQ"} {
			q := st.IndexQuotes[market]
			if q == nil {
				continue
			}
			summary := "지수 확인 실패 · 진입 보류"
			if q.OK {
				summary = fmt.Sprintf("전일 대비 %+.2f%% · 저점 대비 +%.2f%%p", q.ChangeRate, q.RecoveryPP)
				if q.Trend15mRate != nil {
					summary += fmt.Sprintf(" · 15분 %+.2f%%", *q.Trend15mRate)
				}
			}
			fmt.Fprintf(&b, `<p class="card-sub">%s · %s · %s</p>`, market, time.Unix(q.FetchedAt, 0).In(kst).Format("01/02 15:04:05"), summary)
		}
		b.WriteString(`</section></div>`)
		if st.PendingDecision != nil {
			pd := st.PendingDecision
			b.WriteString(`<div class="warn" style="margin-top:12px;margin-bottom:0">` + h(s.store.signalProgress(pd)) + " · " + h(s.store.symbolLabel(pd.Symbol)) + `
    신호가 ` + fmtNum(pd.Price) + `원,
    ` + time.Unix(pd.ExpiresAt, 0).In(kst).Format("15:04:05") + ` 만료</div>`)
		}
		for _, ps := range st.sells() {
			if ps.Reason != periodicReason {
				continue
			}
			fmt.Fprintf(&b, `<div class="ai-note">정기 보유 검토 · %s<br>%s<br>%s 만료 · 무응답 시 보유 유지</div>`, h(s.store.symbolLabel(ps.Symbol)), h(ps.Detail), time.Unix(ps.ExpiresAt, 0).In(kst).Format("15:04:05"))
		}
		if st.Pending != nil {
			b.WriteString(`<div class="msg" style="margin-top:12px;margin-bottom:0">진행 중 주문: ` + h(st.Pending.Side) + ` ` +
				h(s.store.symbolLabel(st.Pending.Symbol)) + ` ` +
				strconv.FormatInt(st.Pending.Qty, 10) + `주</div>`)
		}
		b.WriteString(`<div class="emergency" id="emergency"><h2 class="card-title">긴급 제어</h2><p class="card-sub">신규 매수를 중지해도 보유 종목의 매도 규칙은 유지됩니다. 실거래에서 전량 청산을 누르면 실제 매도 주문이 전송됩니다.</p>      <form method="post">` + csrf + `
        <div class="btn-row" style="margin-top:0">
          <button class="danger" type="submit" name="kill" value="1">신규 매수 중지</button>
          <button class="warn-btn" type="submit" onclick="return confirm('보유 종목을 모두 강제 청산하시겠습니까?')" name="force_close"  value="1">보유 종목 전량 청산</button>
          <button type="submit" name="run_engine" value="1">엔진 1회 실행</button>
          <button type="submit" name="import_logs" value="1">로그에서 거래이력 복구</button>
        </div>
      </form></div></section>
  </div>

<div data-view="models"><h2 class="page-name">AI 모델</h2><p class="page-intro">매수·매도 판단을 맡길 모델과 재검토 방식을 설정합니다.</p><div class="link-row"><button type="button" class="quick" data-open="cost">AI 사용 비용 보기</button><button type="button" class="quick" data-open="retry">재검토 기록 보기</button><button type="button" class="quick" data-open="morning">오전 추천 보기</button></div>` + s.store.gptPanel(csrf, st.PendingDecision) + `</div>
<div data-report="retry" data-title="매수 재검토">` + s.store.retryPanel() + `</div><div data-report="quant" data-title="매수 지표와 체결 성과">` + s.store.quantPanel() + `</div><div data-report="shadow" data-title="수익 보호 모의 평가">` + s.store.shadowPanel() + `</div><div data-report="performance" data-title="거래 성과">` + s.store.performancePanel() + `</div>
<div data-view="limits entry exit">
<form method="post" id="trade-form">` + csrf + `<div data-view="limits"><h2 class="page-name">거래 모드·한도</h2><p class="page-intro">주문 방식과 하루에 사용할 수 있는 금액을 설정합니다.</p><section class="card">
    <div class="card-head">
<h2 class="card-title">거래 모드</h2>
<button type="button" class="quick" data-open="performance">거래 성과 보기</button>
    </div>
    <p class="warn">기본값은 꺼짐입니다. 실거래는 실제 돈으로 주문이 나갑니다.
    총 투입 한도 2,000만 원(전 포지션 합산), 동시 보유 최대 3종목, 하루 최대 20회, 하루 손실 한도 최대 100만 원은 코드에서 고정된 상한이라 더 늘릴 수 없습니다.
    KRX 거래일에 신규 진입하며 정규장 마감 15분 전부터 청산합니다. 휴장일에도 보유·미체결을 확인합니다.</p><details class="guide"><summary>현재 적용 중인 규칙</summary>` + h(set.rulesSummary()) + `</details>


      <div class="radio-row">
        <label class="radio-pill"><input type="radio" name="mode" value="off"` + checked(set.Mode == "off") + `> 꺼짐</label>
        <label class="radio-pill"><input type="radio" name="mode" value="paper"` + checked(set.Mode == "paper") + `> 모의 (가상 체결)</label>
        <label class="radio-pill"><input type="radio" name="mode" value="live"` + checked(set.Mode == "live") + `> 실거래</label>
      </div>



</section><section class="card"><h2 class="card-title">투입 한도와 손실 한도</h2>
      <div class="form-grid">
        <div>
          <label class="field">총 투입 한도 (원, 최대 20,000,000)</label>
          <input type="text" class="num" name="budget" value="` + strconv.FormatInt(set.Budget, 10) + `">
        </div>
        <div>
          <label class="field">하루 최대 진입 횟수 (최대 20)</label>
          <input type="text" class="num" name="max_trades" value="` + strconv.Itoa(set.MaxTrades) + `">
        </div>
        <div>
          <label class="field">하루 손실 한도 (원, 기본 30,000 · 최대 1,000,000)</label>
          <input type="text" class="num" name="daily_loss_limit" value="` + strconv.FormatInt(set.DailyLossLimit, 10) + `">
        </div>
        <div>
          <label class="field">종목당 투입 상한 (원, 0=자동)</label>
          <input type="text" class="num" name="per_position_limit" value="` + strconv.FormatInt(set.PerPositionLimit, 10) + `">
        </div>
      </div>
      <p class="card-sub">현재 종목당 투입 상한 ` + fmtNum(positionLimit(set)) + `원 · 이 금액으로 손절 1회 시 예상 손실 약 ` + fmtNum(stopLossEstimate(set, positionLimit(set))) + `원(비용 포함). 0(자동)이면 총 한도÷` + strconv.Itoa(maxPositions) + `과 "하루 손실 한도÷(손절폭+왕복 비용)" 중 작은 금액을 씁니다. 직접 입력한 상한이 커서 손절 1회 손실이 하루 손실 한도를 넘으면 한 번의 손절로 그날 진입이 끝납니다. 하루 손실 한도는 실현손익에 보유분 평가손익을 더해 판정하며, 한도에 닿으면 신규 진입을 멈추고 보유 종목도 모두 청산합니다. 새 진입 금액은 보유 종목이 모두 손절돼도 한도를 넘지 않는 범위로 자동 축소됩니다.</p>
</section></div><div data-view="exit"><h2 class="page-name">매도·손실 관리</h2><p class="page-intro">손실을 제한하는 기준과 수익이 났을 때 매도할 방식을 정합니다.</p><div class="link-row"><button type="button" class="quick" data-open="performance">매도 성과 보기</button><button type="button" class="quick" data-open="shadow">모의 평가 보기</button></div><section class="card">

      <h3 class="report-head">손절·익절 기준</h3>
      <div class="form-grid">
        <div>
          <label class="field">손절선 (%, 기본 1.2 · 0.3~10)</label>
          <input type="text" class="num" name="stop_loss_pct" value="` + fnum(set.StopLossPct) + `">
        </div>
        <div>
          <label class="field">종목당 손절 금액 (원, 0=사용 안 함)</label>
          <input type="text" class="num" name="stop_loss_amount" value="` + strconv.FormatInt(set.StopLossAmount, 10) + `">
        </div>
        <div>
          <label class="field">익절선 (%, 기본 2 · 0.3~20)</label>
          <input type="text" class="num" name="take_profit_pct" value="` + fnum(set.TakeProfitPct) + `">
        </div>
      </div>
      <p class="card-sub">손절선은 진입가 대비 하락률입니다. 손절 금액을 입력하면 한 종목의 평가손실이 그 금액에 닿을 때도 손절하며, 둘 중 먼저 닿는 쪽이 적용됩니다(금액 기준 손절선은 최소 0.2%). 손절선을 넓히면 자동 계산되는 종목당 투입 상한이 줄어듭니다. 이미 보유 중인 포지션에도 저장 즉시 새 기준이 적용됩니다. 트레일링 활성화선과 부분 익절선은 아래 매도 방식에서 따로 정합니다.</p>

      <h3 class="report-head">수익 보호와 변동성 연동 손절</h3>
      <div class="form-grid">
        <div>
          <label class="field">수익 보호 시작 (%, 기본 1 · 0=끄기)</label>
          <input type="text" class="num" name="profit_protect_pct" value="` + fnum(set.profitProtectRate()*100) + `">
        </div>
        <div>
          <label class="field">변동성 연동 손절 ATR 배수 (0=끄기 · 1~10, 권장 3)</label>
          <input type="text" class="num" name="stop_atr_mult" value="` + fnum(set.StopAtrMult) + `">
        </div>
        <div>
          <label class="field">변동성 연동 손절 최소 폭 (%, 기본 0.8)</label>
          <input type="text" class="num" name="stop_loss_min_pct" value="` + fnum(set.stopLossMinPct()) + `">
        </div>




      </div>
      <p class="card-sub"><b>수익 보호</b>: 진입 후 이 수익률까지 오른 포지션은 손절선을 본전(진입가 + 왕복 비용 약 0.33%)으로 올립니다. 본전선으로 되돌아오면 기본적으로 즉시 매도합니다. 아래에서 GPT 관찰을 따로 설정할 수 있습니다. <b>변동성 연동 손절</b>: 배수를 넣으면 손절 폭을 승인 시점의 1분봉 ATR(14) × 배수로 종목마다 정합니다. 최소 폭과 위의 손절선(%) 사이로 제한되며(손절선이 최대 폭), 폭이 넓은 종목은 그만큼 수량을 줄여 손절 한 번의 손실 금액을 비슷하게 맞춥니다. 진입 때 정한 폭은 그 포지션에 유지됩니다.  ATR 지표를 받지 못하면 변동성 연동 손절이 적용되지 않고 고정 손절선을 씁니다.</p>





</section><section class="card"><h2 class="card-title">보유 종목 재검토</h2>
      <h3 class="report-head">본전 손절 관찰</h3>
<div class="guide"><strong>본전 손절이 발생하면 두 매도 방식의 결과를 비교합니다.</strong>내부 주도 GPT가 본전 손절 신호에 5초 안에 보유로 답한 경우에만 한 번 더 관찰합니다. 일반 손절과 강제 청산은 그대로 적용됩니다. 매수가 대비 하한에 도달한 시세를 확인하거나 관찰 기한이 끝나면 매도를 시도합니다. 기한 종료 시에는 반등했거나 시세가 없어도 실거래 청산을 시도합니다. 급변이나 시세 지연으로 체결가는 하한보다 낮을 수 있습니다.</div>
<label class="field">가격 하한과 최대 관찰 시간<select name="be_policy">
<option value="entry">매수가 · 3분</option>
<option value="30"` + selectedBE(set.BEPolicy, "30") + `>매수가 대비 −0.3% · 5분</option>
<option value="50"` + selectedBE(set.BEPolicy, "50") + `>매수가 대비 −0.5% · 5분</option>
</select></label>
<label class="check"><input type="checkbox" name="be_apply"` + checked(set.BEApply) + `>현재 거래 모드의 매도 주문에도 GPT 보유 연장 적용</label>
<p class="card-sub">선택하면 실거래에서도 응답을 최대 5초 기다립니다. 매도·유보·무응답이면 연장하지 않습니다. 설정 해제 시에도 비교는 계속합니다.</p>
<button type="button" class="quick" data-open="shadow">본전 손절 비교 결과 보기</button>
<h3 class="report-head">별도 수익 보호 평가</h3>
<label class="check"><input type="checkbox" name="disable_shadow_review"` + checked(set.DisableShadowReview) + `>조기 매도 모의 평가 끄기 (본전 손절 비교와 별도)</label>
      <p class="card-sub">모의 평가는 실제 주문 없이 매도 결과를 비교합니다. GPT 활성 시 조건 충족 건에 추가 호출 비용이 발생합니다. 보유 종목 재검토와 별도로 동작합니다.</p>
      <label class="field">보유 종목 재검토 간격 (분)<input type="text" inputmode="numeric" name="periodic_minutes" value="` + strconv.Itoa(set.reviewMinutes()) + `"></label>
      <label class="check"><input type="checkbox" name="periodic_live"` + checked(set.PeriodicLive) + `>실거래에도 정기 검토 적용 · 주도 모델이 매도를 결정하면 자동 전량 매도</label>
      <p class="card-sub">0은 끄기, 5~120분 설정 가능. 기본 모의투자 15분. 기계적 진입을 끄면 가격과 무관하게 보유를 검토합니다. GPT 사용 시 모델별 비용이 발생합니다. 10분 무응답 시 보유를 유지합니다.</p>
</section><section class="card">
      <label class="field">매도 방식 (현재 적용 중: ` + h(sellModeLabel(set.SellMode)) + `)</label>
      <div class="radio-row">
        <label class="radio-pill"><input type="radio" name="sell_mode" value="full"` + checked(set.SellMode == sellModeFull) + `> 전량거래</label>
        <label class="radio-pill"><input type="radio" name="sell_mode" value="partial"` + checked(set.SellMode == sellModePartial) + `> 부분거래</label>
        <label class="radio-pill"><input type="radio" name="sell_mode" value="trailing"` + checked(set.SellMode == sellModeTrailing) + `> 트레일링</label>
      </div>
      <ul class="list-clean">
        <li><strong>전량거래</strong> (기본): 위에서 정한 익절선 / 손절선에 전량 매도합니다.</li>
        <li><strong>부분거래</strong>: 부분 익절선 도달 시 절반(내림, 최소 1주)을 팔고, 나머지는 본전 손절로 보호한 뒤 익절선 도달 또는 본전 손절로 매도합니다. 보유 1주면 전량거래와 동일하게 동작합니다.</li>
        <li><strong>트레일링</strong>: 손절선은 계속 유지하고, 활성화 수익률 도달 후에는 진입 후 최고가 대비 추적 폭만큼 하락하면 전량 매도합니다. 기준선은 진입가 아래로 내려가지 않습니다.</li>
        <li>장 마감 15분 전 강제 청산·전일 포지션 청산·수동 강제 청산은 방식과 무관하게 전량 매도합니다.</li>
      </ul>
      <div class="form-grid">
        <div>
          <label class="field">부분 익절선 (%, 기본 1)</label>
          <input type="text" class="num" name="partial_take_profit_pct" value="` + strconv.FormatFloat(set.PartialTakeProfitPct, 'f', -1, 64) + `">
        </div>
        <div>
          <label class="field">트레일링 활성화 (%, 기본 2)</label>
          <input type="text" class="num" name="trailing_activation_pct" value="` + strconv.FormatFloat(set.TrailingActivationPct, 'f', -1, 64) + `">
        </div>
        <div>
          <label class="field">트레일링 추적 폭 (%, 기본 1)</label>
          <input type="text" class="num" name="trailing_drop_pct" value="` + strconv.FormatFloat(set.TrailingDropPct, 'f', -1, 64) + `">
        </div>
        <div>
          <label class="field">트레일링 추가 상승 재검토 간격 (%p, 기본 2 · 0=끄기)</label>
          <input type="text" class="num" name="trailing_recheck_pct" value="` + fnum(set.trailingRecheckRate()*100) + `">
        </div>
        <div>
          <label class="field">트레일링 검토 매도 비율 (%, 기본 50 · 0=전량)</label>
          <input type="text" class="num" name="trailing_partial_pct" value="` + fnum(set.trailingPartialPct()) + `">
        </div>
        <div>
          <label class="field">분할 후 잔여분 추적 폭 (%, 기본 1.5)</label>
          <input type="text" class="num" name="trailing_rest_drop_pct" value="` + fnum(set.trailingRestDropPct()) + `">
        </div>
      </div>
      <input type="hidden" name="auto_split_field" value="1">
      <label class="check"><input type="checkbox" name="trailing_auto_split" value="1"` + checked(set.TrailingAutoSplit) + `>
        트레일링 활성화 시 자동 분할 익절 (모델 판단 없이 위 매도 비율만큼 바로 매도)</label>
      <p class="card-sub">켜면 수익률이 활성화선에 닿는 즉시 익절 검토를 열지 않고 매도 비율만큼 시장가로 팔고, 나머지는 잔여분 추적 폭으로 자동 매도합니다. 분할 뒤 잔여분에는 정기 보유 검토와 추가 상승 재검토가 열리지 않습니다. 1주 보유이거나 매도 비율이 0이면 기존 익절 검토로 동작합니다.</p>
      <p class="card-sub">트레일링 익절 검토는 활성화 때 한 번 열리고, 그 뒤에는 직전 검토 때 수익률보다 위 간격만큼 더 오를 때마다 다시 열립니다(예: +2.2% 검토 후 +4.2%, +6.2%…). 재검토에서 보유를 택하면 트레일링을 이어가고, 매도를 택하면 그 시점에 익절합니다. 재검토 중에도 기준선(최고가 대비 하락 폭)과 손절선은 그대로 동작합니다. 내부 GPT 사용 시 재검토마다 호출 비용이 발생합니다.</p>
      <p class="card-sub">트레일링 익절 검토에서 매도 판단이 나오면 위 비율만큼만 팔고(1주 보유는 전량), 나머지는 모델 검토 없이 잔여분 추적 폭(최고가 대비 하락, 본전 아래로는 내려가지 않음)에 닿을 때 자동 매도합니다. 검토 모델은 보유를 기본으로 하고 구체적 반전 근거가 있을 때만 매도하며, 급등·급락 직후 지표가 현재가보다 늦으면 다음 분봉이 완성될 때까지(최대 2분 30초) 검토를 미룹니다.</p>

</section></div><div data-view="entry"><h2 class="page-name">매수 조건</h2><p class="page-intro">매수할 종목과 신호 발생 시점, 재진입 제한을 설정합니다.</p><div class="link-row"><button type="button" class="quick" data-open="candidates">매수 후보와 지수 보기</button><button type="button" class="quick" data-open="simulation">매수 전략 모의 비교</button><button type="button" class="quick" data-open="quant">지표별 성과 보기</button><button type="button" class="quick" data-open="retry">재검토 기록 보기</button></div><section class="card"><h2 class="card-title">매수 판단 방식</h2>      <label class="check"><input type="checkbox" name="mechanical_entry" value="1"` + checked(!set.RequireMuse) + `>
        AI 판단 없이 조건 충족 시 매수 (기계적 진입 · 매도 검토와 정기 보유 검토도 함께 꺼집니다)</label>
      <input type="hidden" name="entry_filter_fields" value="1">
      <label class="check"><input type="checkbox" name="skip_buy_review" value="1"` + checked(set.SkipBuyReview) + `>매수 신호는 모델 판단을 기다리지 않고 바로 주문 (매도 검토와 정기 보유 검토는 유지)</label>
      <label class="check"><input type="checkbox" name="block_failed_signal" value="1"` + checked(!set.AllowFailedSignal) + `>당일 실패 신호 종목 차단 (오늘 앞선 신호가 가상 손절로 끝난 종목은 그날 신호를 다시 내지 않음)</label>
      <input type="hidden" name="reversal_field" value="1">
      <label class="check"><input type="checkbox" name="block_reversal_signal" value="1"` + checked(!set.AllowReversalSignal) + `>하락 중 반등 신호 차단 (30분 전보다 낮거나 분봉 15·30분 변화율이 음수이면 신호를 내지 않음)</label>

      <label class="check"><input type="checkbox" name="allow_same_day_reentry"` + checked(set.AllowSameDayReentry) + `>동일 종목 당일 재진입 허용 (기본 차단 · 허용 시에도 손절 제한 유지)</label>
      <h3 class="report-head">재진입과 가격 제한</h3>
      <ul class="list-clean">
        <li><strong>손절 후 재진입 제한</strong>: 손절(본전 손절 포함) 청산 종목은 설정한 대기 시간이 지난 뒤에만, 당일 정해진 횟수까지만 재진입합니다. 두 번째 손절 후에는 그날 재진입하지 않습니다(기본 대기 시간 60분, 재진입 1회).</li>
        <li><strong>30분 평균 이격 상한</strong>: 기본 상한은 1%입니다. 개장 예외는 상한이 1%이고 매수 AI 검토를 사용할 때만 적용됩니다.</li>
      </ul>
      <div class="form-grid">
        <div>
          <label class="field">손절 후 대기 시간 (분, 기본 60)</label>
          <input type="text" class="num" name="stop_loss_cooldown_min" value="` + strconv.Itoa(set.stopLossCooldownMin()) + `">
        </div>
        <div>
          <label class="field">손절 후 당일 재진입 허용 (회, 기본 1)</label>
          <input type="text" class="num" name="stop_loss_reentry_limit" value="` + strconv.Itoa(set.stopLossReentryLimit()) + `">
        </div>
        <div>
          <label class="field">30분 평균 이격 상한 (%, 기본 1.0)</label>
          <input type="text" class="num" name="avg30_deviation_cap_pct" value="` + strconv.FormatFloat(set.Avg30DeviationCapPct, 'f', -1, 64) + `">
          <input type="hidden" name="opening_extension_field" value="1">
          <label class="check"><input type="checkbox" name="opening_extension" value="1"` + checked(!set.DisableOpeningExtension) + `>개장 16분 후부터 60분 미만까지 1.5% 이내 조건부 심사</label>
          <small>상대 거래량 1배 이상, 5분·15분 상승, 추세·위험·진입 모두 승인 필요</small>
        </div>
        <div>
          <label class="field">변동성 하한: 1분봉 ATR (%, 기본 0.5 · 0=끄기 · 0.1~3)</label>
          <input type="text" class="num" name="min_atr_pct" value="` + fnum(set.minAtrPct()) + `">
        </div>
      </div>

</section><section class="card">
      <h3 class="report-head">매수 신호 조건</h3><div class="guide"><strong>지표 읽는 법</strong>모멘텀은 15분 전과 비교한 가격 변화율입니다. 이격은 현재가가 30분 평균가보다 얼마나 높은지를 나타냅니다. 지수 회복폭은 오늘 최저 등락률에서 올라온 차이입니다.</div>
      <p class="card-sub">매 분 후보 종목 중 아래 조건을 모두 만족하고 15분 모멘텀이 가장 큰 1종목에 신호를 냅니다: 신규 신호 시간 안 · 15분 모멘텀이 하한~상한 사이 · 현재가가 30분 평균보다 높음 · 30분 평균 이격이 기본 상한 이내 또는 개장 예외 충족 · 지수 필터 통과. 모멘텀·평균 계산 기간(15분·30분)은 고정입니다.</p>
      <div class="form-grid">
        <div>
          <label class="field">15분 모멘텀 하한 (%, 기본 0.3)</label>
          <input type="text" class="num" name="momentum_min_pct" value="` + fnum(set.MomentumMinPct) + `">
        </div>
        <div>
          <label class="field">15분 모멘텀 상한 (%, 기본 3)</label>
          <input type="text" class="num" name="momentum_max_pct" value="` + fnum(set.MomentumMaxPct) + `">
        </div>
        <div>
          <label class="field">신규 신호 시작 (HH:MM, 기본 09:15 · ATR 계산에 1분봉 14개 필요)</label>
          <input type="text" class="num" name="entry_start" value="` + h(set.entryStartHM()) + `">
        </div>
        <div>
          <label class="field">신규 신호 종료 (HH:MM, 기본 14:30)</label>
          <input type="text" class="num" name="entry_end" value="` + h(set.entryEndHM()) + `">
        </div>
        <div>
          <label class="field">승인 후 허용 가격 이탈 (%, 기본 1.5)</label>
          <input type="text" class="num" name="approval_drift_pct" value="` + fnum(set.ApprovalDriftPct) + `">
        </div>
        <div>
          <label class="field">지수 급락 기준 (전일 대비 하락 %, 기본 2)</label>
          <input type="text" class="num" name="index_crash_pct" value="` + fnum(set.IndexCrashPct) + `">
        </div>
        <div>
          <label class="field">급락 시 진입 허용 회복폭 (%p, 기본 0.3)</label>
          <input type="text" class="num" name="index_recovery_pp" value="` + fnum(set.IndexRecoveryPP) + `">
        </div>
        <div>
          <label class="field">진입 직전 거래량 하한 (배, 기본 1 · 0=끄기)</label>
          <input type="text" class="num" name="min_rel_volume" value="` + fnum(set.minRelVolume()) + `">
        </div>
      </div>
<p class="card-sub"><b>거래량 하한</b>: 승인된 신호라도 최근 5분 거래량이 직전 5거래일 같은 시각 평균의 이 배수보다 적으면 진입하지 않습니다.  거래량 지표가 없거나 기계적 진입을 사용하면 이 조건이 적용되지 않습니다.</p>
      <p class="card-sub">하한을 낮추거나 상한·이격 상한을 높이면 신호가 늘고, 반대로 하면 줄어듭니다. 신호 시간은 09:00~15:00 안에서 정할 수 있습니다. 지연 개장일에는 시작만 개장 지연만큼 늦춥니다. 범위를 벗어난 값은 가장 가까운 허용값으로 저장됩니다.</p>

      <label class="field">관리자 관심종목 코드 (GPT 독립 선정과 별도)</label>
      <textarea name="universe" rows="2">` + h(strings.Join(set.Universe, ", ")) + `</textarea>

</section></div><div class="save-bar">      <label class="check"><input type="checkbox" name="confirm_live" value="1">
        실거래 위험을 확인했습니다. 원금 손실이 발생할 수 있음을 이해합니다.</label>
      <div class="btn-row">
<span id="save-scope" aria-live="polite">거래 설정 3개 메뉴가 함께 저장됩니다.</span>
        <button class="primary" type="submit" name="save_trading" value="1">거래 설정 저장</button>
      </div>
</div>
    </form>
</div><div data-report="logs" data-title="엔진 로그">

  <section class="card">
    <div class="card-head">
      <h2 class="card-title">최근 로그</h2>
      <span class="card-sub">최근 50줄 · 최신순</span>
    </div>
    ` + renderLogTable(s.store.recentLogLines(50), true) + `
    <p class="card-sub" style="margin-top:10px">날짜별 로그는 <a href="today">퀀트 대시보드</a>에서 날짜를 골라 표로 볼 수 있습니다.</p>
  </section>
</div>` + adminController + `</div>`)
	}
	b.WriteString(`
</body>
</html>`)
	return b.String()
}

func analysisTokenLabel(cfg *Config) string {
	if cfg.AnalysisToken == "" {
		return "사용 안 함 (만들기 전에는 프록시 토큰·명령 토큰으로만 조회 가능)"
	}
	return cfg.AnalysisToken
}

func commandTokenLabel(cfg *Config) string {
	if cfg.CommandToken == "" {
		return "사용 안 함 (명령도 프록시 토큰으로 받는 중)"
	}
	return cfg.CommandToken
}

func alertStatusLabel() string {
	if alertConfigured() {
		return "외부 알림이 설정돼 있습니다. 청산 실패·주문 상태 불명·장 마감 후 잔여 포지션·상태 파일 읽기 실패 등이 발생하면 알림을 보냅니다."
	}
	return "외부 알림이 설정되지 않았습니다. 경보는 서버 로그에만 남습니다. 서버 환경 변수 ALERT_WEBHOOK_URL 또는 TELEGRAM_BOT_TOKEN과 TELEGRAM_CHAT_ID를 설정하세요(README 참조)."
}
