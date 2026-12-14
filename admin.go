package main

// 토스 키를 등록하고 자동매매를 설정하는 관리 화면 (/toss-proxy/admin.php).
// 외부 접속 시에는 반드시 HTTPS(Caddy)를 거치세요.

import (
	"crypto/sha256"
	"encoding/hex"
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
	cfg := s.store.loadConfig()
	if cfg == nil {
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
		http.Redirect(w, r, "admin.php", http.StatusFound)
		return
	}

	sessionToken := ""
	if cookie, err := r.Cookie("admin_session"); err == nil {
		sessionToken = cookie.Value
	}
	loggedIn := adminSessions.valid(sessionToken)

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
			if verifyPassword(form.Get("password"), cfg.AdminPasswordHash) {
				sessionToken = adminSessions.create()
				setSessionCookie(sessionToken)
				loggedIn = true
			} else {
				message = "비밀번호가 올바르지 않습니다."
			}

		case loggedIn && !s.validCSRF(r, sessionToken):
			message = "요청이 만료됐습니다. 페이지를 새로고침한 뒤 다시 시도하세요."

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
			universe := strings.FieldsFunc(form.Get("universe"), func(c rune) bool {
				return c == ',' || c == ' ' || c == '\t' || c == '\n' || c == '\r'
			})
			cfg.Trading = normalizeTrading(TradingSettings{
				Mode:           mode,
				Budget:         budget,
				MaxTrades:      maxTrades,
				DailyLossLimit: lossLimit,
				Universe:       universe,
				// 기본은 Muse 판단 대기 ON. '기계적 진입' 체크 시에만 판단 없이 진입합니다.
				RequireMuse: !form.Has("mechanical_entry"),
			})
			cfg.TradingSet = true
			if s.store.saveConfig(cfg) == nil {
				s.store.engineLog("관리 화면에서 거래 설정 변경: 모드=" + mode +
					", 한도=" + fmtNum(float64(cfg.Trading.Budget)) + "원")
				if message == "" {
					message = "거래 설정을 저장했습니다. 현재 모드: " + mode
				}
			} else {
				message = "거래 설정을 저장하지 못했습니다. 데이터 폴더 쓰기 권한을 확인하세요."
			}

		// 킬스위치: 즉시 끄기 (신규 진입 중단, 보유분은 엔진이 계속 관리)
		case loggedIn && form.Has("kill"):
			trading := cfg.settings()
			trading.Mode = "off"
			cfg.Trading = trading
			cfg.TradingSet = true
			s.store.saveConfig(cfg)
			s.store.engineLog("킬스위치: 관리 화면에서 거래를 껐습니다.")
			message = "거래를 껐습니다. 신규 진입은 중단되고, 보유분이 있으면 익절/손절/강제 청산 규칙은 계속 적용됩니다."

		// 보유분 강제 청산 요청 (다음 엔진 실행 때 시장가 매도)
		case loggedIn && form.Has("force_close"):
			s.store.mu.Lock()
			st := s.store.loadState()
			st.ForceClose = true
			s.store.saveState(st)
			s.store.mu.Unlock()
			s.store.engineLog("관리 화면에서 보유분 강제 청산을 요청했습니다.")
			message = "강제 청산을 요청했습니다. 다음 엔진 실행(최대 1분) 때 시장가로 매도합니다."

		// 엔진 1회 수동 실행
		case loggedIn && form.Has("run_engine"):
			engineResult = s.engine.tick("admin")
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

func (s *server) renderAdmin(cfg *Config, loggedIn bool, sessionToken, message, testResult, engineResult string) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="ko">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>토스 API 프록시 관리</title>
<style>
body{font-family:system-ui,sans-serif;max-width:560px;margin:40px auto;padding:0 16px;line-height:1.6}
label{display:block;margin-top:16px;font-weight:600}
input[type=text],input[type=password]{width:100%;padding:10px;box-sizing:border-box;margin-top:4px}
button{margin-top:20px;padding:10px 18px;cursor:pointer}
.msg{background:#eef6ee;border:1px solid #b7d8b7;padding:10px 14px;border-radius:8px}
.warn{background:#fdf3e7;border:1px solid #ecd3ae;padding:10px 14px;border-radius:8px}
code{word-break:break-all;background:#f2f2f2;padding:2px 6px;border-radius:4px}
</style>
</head>
<body>
<h1>토스 API 프록시 관리</h1>
`)
	if message != "" {
		b.WriteString(`<p class="msg">` + h(message) + `</p>`)
	}

	if cfg.AdminPasswordHash == "" {
		b.WriteString(`
  <p>처음 실행입니다. 관리 화면 비밀번호를 정해주세요.</p>
  <form method="post">
    <label>관리자 비밀번호 (10자 이상)</label>
    <input type="password" name="password" required>
    <button type="submit" name="set_password">설정하기</button>
  </form>
`)
	} else if !loggedIn {
		b.WriteString(`
  <form method="post">
    <label>관리자 비밀번호</label>
    <input type="password" name="password" required>
    <button type="submit" name="login">로그인</button>
  </form>
`)
	} else {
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
		b.WriteString(`<p class="warn">토스증권 허용 IP에 등록할 이 서버 공인 IP: <code>` + h(ip) + `</code></p>
  <form method="post">` + csrf + `
    <label>client_id</label>
    <input type="text" name="client_id" placeholder="` + h(clientIDPlaceholder) + `">
    <label>client_secret</label>
    <input type="password" name="client_secret" placeholder="` + h(clientSecretPlaceholder) + `">
    <label><input type="checkbox" name="regen_token"> 프록시 토큰 새로 만들기 (기존 토큰 무효화)</label>
    <button type="submit" name="save">저장</button>
    <button type="submit" name="test">연결 테스트</button>
  </form>
`)
		if testResult != "" {
			b.WriteString(`<p class="msg">` + h(testResult) + `</p>`)
		}
		b.WriteString(`<label>프록시 토큰 (공간 연결 화면에 입력)</label>
  <p><code>` + h(cfg.ProxyToken) + `</code></p>
`)

		set := cfg.settings()
		st := s.store.loadState()
		checked := func(cond bool) string {
			if cond {
				return " checked"
			}
			return ""
		}
		b.WriteString(`<hr>
  <h2>자동매매 엔진</h2>
  <p class="warn">기본값은 꺼짐입니다. 실거래는 실제 돈으로 주문이 나갑니다.
  총 투입 한도 100만 원(전 포지션 합산), 동시 보유 최대 3종목, 하루 최대 6회, 하루 손실 한도 -3만 원은 코드에서 고정된 상한이라 더 늘릴 수 없습니다.
  고가 종목 1주를 사고 남은 한도로 다른 종목에 추가 진입할 수 있습니다.
  익절 +2%, 손절 -1.2%(포지션별), 15:15 전 포지션 강제 청산, 신규 진입 09:10~14:30, 평일만 동작합니다.</p>
  <form method="post">` + csrf + `
    <label>모드</label>
    <label style="font-weight:normal"><input type="radio" name="mode" value="off"` + checked(set.Mode == "off") + `> 꺼짐</label>
    <label style="font-weight:normal"><input type="radio" name="mode" value="paper"` + checked(set.Mode == "paper") + `> 모의 (실제 주문 없이 가상 체결)</label>
    <label style="font-weight:normal"><input type="radio" name="mode" value="live"` + checked(set.Mode == "live") + `> 실거래</label>
    <label style="font-weight:normal"><input type="checkbox" name="confirm_live" value="1">
      실거래 위험을 확인했습니다. 원금 손실이 발생할 수 있음을 이해합니다.</label>
    <label>총 투입 한도 (원, 최대 1,000,000)</label>
    <input type="text" name="budget" value="` + strconv.FormatInt(set.Budget, 10) + `">
    <label>하루 최대 진입 횟수 (최대 6)</label>
    <input type="text" name="max_trades" value="` + strconv.Itoa(set.MaxTrades) + `">
    <label>하루 누적 실현손실 한도 (원, 최대 30,000)</label>
    <input type="text" name="daily_loss_limit" value="` + strconv.FormatInt(set.DailyLossLimit, 10) + `">
    <label style="font-weight:normal"><input type="checkbox" name="mechanical_entry" value="1"` + checked(!set.RequireMuse) + `>
      Muse 판단 없이 기계적 진입 (체크하지 않으면 진입 신호 시 Muse 승인을 최대 20분 기다리고, 승인 없으면 진입하지 않습니다)</label>
    <label>참고용 종목 코드 (진입 후보는 Muse 후보 목록만 사용합니다. 후보가 없거나 만료되면 진입하지 않습니다)</label>
    <textarea name="universe" rows="3" style="width:100%;box-sizing:border-box">` + h(strings.Join(set.Universe, ", ")) + `</textarea>
    <button type="submit" name="save_trading">거래 설정 저장</button>
  </form>
  <form method="post">` + csrf + `
    <button type="submit" name="kill">킬스위치: 지금 끄기</button>
    <button type="submit" name="force_close">보유분 강제 청산 요청</button>
    <button type="submit" name="run_engine">엔진 1회 실행</button>
  </form>
`)
		if engineResult != "" {
			b.WriteString(`<p class="msg">엔진 실행 결과: ` + h(engineResult) + `</p>`)
		}

		lastRun := "없음"
		if st.LastRun > 0 {
			lastRun = time.Unix(st.LastRun, 0).In(kst).Format("2006-01-02 15:04:05")
		}
		b.WriteString(`<h3>현재 상태</h3>
  <p>모드: <strong>` + h(set.Mode) + `</strong>
  / 오늘 진입: ` + strconv.Itoa(st.TradesToday) + `회
  / 오늘 실현손익: ` + fmtNum(st.RealizedToday) + `원
  / 마지막 엔진 실행: ` + h(lastRun) + `</p>
`)
		if pos := st.positions(); len(pos) > 0 {
			b.WriteString(`<p>보유 ` + strconv.Itoa(len(pos)) + `종목 / 투입 합계 ` +
				fmtNum(st.investedAmount()) + `원 / 잔여 한도 ` +
				fmtNum(float64(set.Budget)-st.investedAmount()) + `원</p><ul>`)
			for _, p := range pos {
				b.WriteString(`<li>` + h(s.store.symbolLabel(p.Symbol)) + ` ` + strconv.FormatInt(p.Qty, 10) + `주
    @ ` + fmtNum(p.EntryPrice) + `원 (` + h(p.Mode) + `, ` +
					time.Unix(p.EntryTime, 0).In(kst).Format("15:04:05") + ` 진입)</li>`)
			}
			b.WriteString(`</ul>`)
		} else {
			b.WriteString(`<p>보유 포지션 없음</p>`)
		}

		b.WriteString(`<h3>Muse 후보 목록</h3>`)
		if cand := s.store.loadCandidates(); cand != nil {
			today := time.Now().In(kst).Format("2006-01-02")
			status := "만료됨 (후보 없음, 진입하지 않음)"
			if candidatesActive(cand, today) {
				status = "사용 중"
			}
			b.WriteString(`<p>기준일 ` + h(cand.Date) + `, 수신 ` +
				time.Unix(cand.ReceivedAt, 0).In(kst).Format("2006-01-02 15:04:05") +
				`, 상태: ` + status + `</p><ul>`)
			for _, c := range cand.Candidates {
				line := h(c.Symbol)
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
			b.WriteString(`<p>수신된 후보 목록 없음 (후보가 올 때까지 진입하지 않음)</p>`)
		}

		if st.PendingDecision != nil {
			pd := st.PendingDecision
			b.WriteString(`<p class="warn">Muse 판단 대기 중: ` + h(s.store.symbolLabel(pd.Symbol)) + `
    신호가 ` + fmtNum(pd.Price) + `원,
    ` + time.Unix(pd.ExpiresAt, 0).In(kst).Format("15:04:05") + `까지 승인 없으면 진입하지 않습니다.</p>`)
		}
		if st.Pending != nil {
			b.WriteString(`<p>진행 중 주문: ` + h(st.Pending.Side) + ` ` +
				h(s.store.symbolLabel(st.Pending.Symbol)) + ` ` +
				strconv.FormatInt(st.Pending.Qty, 10) + `주</p>`)
		}

		b.WriteString(`<h3>최근 로그</h3>
  <pre style="background:#f7f7f7;padding:12px;overflow:auto;font-size:12px;max-height:320px">`)
		for _, line := range s.store.recentLogLines(50) {
			b.WriteString(h(line) + "\n")
		}
		b.WriteString(`</pre>
  <p><a href="today.php">퀀트 대시보드 (today.php)</a> · <a href="?logout=1">로그아웃</a></p>`)
	}
	b.WriteString(`
</body>
</html>`)
	return b.String()
}
