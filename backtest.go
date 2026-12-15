package main

// 모델별 판정 백테스트 시뮬레이션 및 주모델 지정 (/toss-proxy/backtest).
// signals.json + model_judgments.json + gpt-reviews.json 데이터를 통합해
// 각 모델(muse, gpt, luna, terra 등)의 승률·정확도·누적수익률을 시뮬레이션하고
// 가장 성과가 좋은 모델을 주모델(판단 주도 모델)로 지정할 수 있습니다.

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type modelSimStat struct {
	Model            string  `json:"model"`
	IsPrimary        bool    `json:"isPrimary"`
	TotalJudgments   int     `json:"totalJudgments"`
	ApproveCount     int     `json:"approveCount"`
	RejectCount      int     `json:"rejectCount"`
	ExecutedTrades   int     `json:"executedTrades"`
	Wins             int     `json:"wins"`
	Losses           int     `json:"losses"`
	PendingCount     int     `json:"pendingCount"`
	WinRate          float64 `json:"winRate"`
	DecisionAccuracy float64 `json:"decisionAccuracy"`
	AvgReturnPct     float64 `json:"avgReturnPct"`
	CumReturnPct     float64 `json:"cumReturnPct"`
	AvoidedLosses    int     `json:"avoidedLosses"`
	MissedWins       int     `json:"missedWins"`
}

type signalModelVote struct {
	Model  string `json:"model"`
	Action string `json:"action"`
}

type signalBacktestRow struct {
	ID          string            `json:"id"`
	Date        string            `json:"date"`
	Time        string            `json:"time"`
	Symbol      string            `json:"symbol"`
	Name        string            `json:"name"`
	SignalPrice float64           `json:"signalPrice"`
	Outcome     string            `json:"outcome"`
	ReturnPct   float64           `json:"returnPct"`
	HasOutcome  bool              `json:"hasOutcome"`
	Votes       []signalModelVote `json:"votes"`
}

type backtestReport struct {
	GeneratedAt      string              `json:"generatedAt"`
	PrimaryModel     string              `json:"primaryModel"`
	RecommendedModel string              `json:"recommendedModel"`
	TPPct            float64             `json:"tpPct"`
	SLPct            float64             `json:"slPct"`
	SignalsCount     int                 `json:"signalsCount"`
	JudgmentsCount   int                 `json:"judgmentsCount"`
	Models           []modelSimStat      `json:"models"`
	RecentSignals    []signalBacktestRow `json:"recentSignals"`
}

type simSignal struct {
	ID          string
	Date        string
	CreatedAt   int64
	Symbol      string
	Name        string
	SignalPrice float64
	Outcome     string
	OutcomeRate float64
	MaxFavRate  float64
	MaxAdvRate  float64
	HasOutcome  bool
	Votes       map[string]string // model -> normalized action ("approve"|"reject"|"hold"|"sell")
}

func normalizeAction(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	switch a {
	case "approve", "buy", "ok", "yes":
		return "approve"
	case "reject", "skip", "no", "pass":
		return "reject"
	case "sell":
		return "sell"
	case "hold":
		return "hold"
	default:
		return a
	}
}

func (s *server) runBacktestSimulation(tpPct, slPct float64) backtestReport {
	cfg := s.store.loadConfig()
	primaryModel := "muse"
	if cfg != nil {
		primaryModel = cfg.settings().PrimaryModel
	}
	names := s.store.candidateNames()

	sigMap := map[string]*simSignal{}
	ensureSig := func(id, date, sym, name string, price float64, createdAt int64) *simSignal {
		if sig, ok := sigMap[id]; ok {
			if sig.Name == "" && name != "" {
				sig.Name = name
			}
			if sig.SignalPrice <= 0 && price > 0 {
				sig.SignalPrice = price
			}
			return sig
		}
		if name == "" {
			name = names[sym]
		}
		if name == "" {
			name = sym
		}
		sig := &simSignal{
			ID:          id,
			Date:        date,
			CreatedAt:   createdAt,
			Symbol:      sym,
			Name:        name,
			SignalPrice: price,
			Outcome:     "PENDING",
			Votes:       map[string]string{},
		}
		sigMap[id] = sig
		return sig
	}

	// 1) signals.json 로드
	for _, sr := range s.store.loadSignals() {
		sig := ensureSig(sr.ID, sr.Date, sr.Symbol, sr.Name, sr.SignalPrice, sr.CreatedAt)
		sig.Outcome = sr.Outcome
		sig.OutcomeRate = sr.OutcomeRate
		sig.MaxFavRate = sr.MaxFavRate
		sig.MaxAdvRate = sr.MaxAdvRate
		sig.HasOutcome = sr.Outcome != "" && sr.Outcome != "PENDING"
	}

	// 2) gpt-reviews.json (기존 다중 모델 비교 기록) 통합
	for _, c := range s.store.comparisons() {
		date := ""
		if c.Created > 0 {
			date = time.Unix(c.Created, 0).In(kst).Format("2006-01-02")
		}
		sig := ensureSig(c.ID, date, c.Symbol, c.Name, c.SignalPrice, c.Created)
		if !sig.HasOutcome && c.SignalPrice > 0 && c.LaterPrice > 0 {
			rate := (c.LaterPrice - c.SignalPrice) / c.SignalPrice
			sig.OutcomeRate = rate
			sig.MaxFavRate = rate
			sig.MaxAdvRate = rate
			sig.Outcome = "OBS"
			sig.HasOutcome = true
		}
		if c.Muse != "" {
			sig.Votes["muse"] = normalizeAction(c.Muse)
		}
		if c.Model != "" && c.Verdict != "" {
			sig.Votes[normalizeModelName(c.Model)] = normalizeAction(c.Verdict)
		}
		if c.Final != nil && c.Final.Verdict != "" {
			mName := c.Final.Model
			if mName == "" {
				mName = c.FinalModel
			}
			if mName != "" {
				sig.Votes[normalizeModelName(mName)] = normalizeAction(c.Final.Verdict)
			}
		}
		for _, obs := range c.Observers {
			if obs.Model != "" && obs.Verdict != "" {
				sig.Votes[normalizeModelName(obs.Model)] = normalizeAction(obs.Verdict)
			}
		}
	}

	// 3) model_judgments.json 통합 (최신 판정 우선)
	judgments := s.store.loadModelJudgments()
	for _, mj := range judgments {
		date := ""
		if mj.ReceivedAt > 0 {
			date = time.Unix(mj.ReceivedAt, 0).In(kst).Format("2006-01-02")
		}
		sig := ensureSig(mj.DecisionID, date, mj.Symbol, "", 0, mj.ReceivedAt)
		sig.Votes[normalizeModelName(mj.Model)] = normalizeAction(mj.Action)
	}

	// 시뮬레이션 TP/SL 적용 결과 계산
	evalRate := func(sig *simSignal) (float64, string, bool) {
		if !sig.HasOutcome {
			return 0, "대기", false
		}
		tp := tpPct / 100.0
		sl := slPct / 100.0
		if sig.MaxFavRate >= tp && sig.MaxAdvRate > sl {
			return tp, "익절", true
		}
		if sig.MaxAdvRate <= sl && sig.MaxFavRate < tp {
			return sl, "손절", true
		}
		if sig.Outcome == "TP" && sig.MaxFavRate >= tp {
			return tp, "익절", true
		}
		if sig.Outcome == "SL" && sig.MaxAdvRate <= sl {
			return sl, "손절", true
		}
		label := "장마감"
		if sig.Outcome == "OBS" {
			label = "추적"
		}
		return sig.OutcomeRate, label, true
	}

	statsMap := map[string]*modelSimStat{}
	getStat := func(model string) *modelSimStat {
		if st, ok := statsMap[model]; ok {
			return st
		}
		st := &modelSimStat{
			Model:     model,
			IsPrimary: model == primaryModel,
		}
		statsMap[model] = st
		return st
	}
	// 주모델은 판정이 아직 없어도 목록에 표시
	getStat(primaryModel)

	allSigs := make([]*simSignal, 0, len(sigMap))
	totalVotes := 0
	for _, sig := range sigMap {
		allSigs = append(allSigs, sig)
		simRate, _, hasOut := evalRate(sig)
		for model, act := range sig.Votes {
			totalVotes++
			st := getStat(model)
			st.TotalJudgments++
			switch act {
			case "approve":
				st.ApproveCount++
				if !hasOut {
					st.PendingCount++
					continue
				}
				st.ExecutedTrades++
				st.CumReturnPct += simRate * 100
				if simRate > 0 {
					st.Wins++
				} else if simRate < 0 {
					st.Losses++
				}
			case "reject":
				st.RejectCount++
				if !hasOut {
					st.PendingCount++
					continue
				}
				if simRate <= 0 {
					st.AvoidedLosses++
				} else {
					st.MissedWins++
				}
			default:
				if !hasOut {
					st.PendingCount++
				}
			}
		}
	}

	models := make([]modelSimStat, 0, len(statsMap))
	for _, st := range statsMap {
		decidedTrades := st.Wins + st.Losses
		if decidedTrades > 0 {
			st.WinRate = float64(st.Wins) / float64(decidedTrades) * 100
		}
		if st.ExecutedTrades > 0 {
			st.AvgReturnPct = st.CumReturnPct / float64(st.ExecutedTrades)
		}
		decidedAll := st.ExecutedTrades + st.AvoidedLosses + st.MissedWins
		if decidedAll > 0 {
			st.DecisionAccuracy = float64(st.Wins+st.AvoidedLosses) / float64(decidedAll) * 100
		}
		models = append(models, *st)
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].ExecutedTrades > 0 != (models[j].ExecutedTrades > 0) {
			return models[i].ExecutedTrades > 0
		}
		if models[i].WinRate != models[j].WinRate {
			return models[i].WinRate > models[j].WinRate
		}
		if models[i].CumReturnPct != models[j].CumReturnPct {
			return models[i].CumReturnPct > models[j].CumReturnPct
		}
		if models[i].DecisionAccuracy != models[j].DecisionAccuracy {
			return models[i].DecisionAccuracy > models[j].DecisionAccuracy
		}
		return models[i].Model < models[j].Model
	})

	recommended := ""
	for _, m := range models {
		if m.ExecutedTrades > 0 || m.TotalJudgments > 0 {
			recommended = m.Model
			break
		}
	}

	sort.Slice(allSigs, func(i, j int) bool {
		return allSigs[i].CreatedAt > allSigs[j].CreatedAt
	})
	if len(allSigs) > 30 {
		allSigs = allSigs[:30]
	}
	recentRows := make([]signalBacktestRow, 0, len(allSigs))
	for _, sig := range allSigs {
		simRate, outLabel, hasOut := evalRate(sig)
		votes := make([]signalModelVote, 0, len(sig.Votes))
		for m, a := range sig.Votes {
			votes = append(votes, signalModelVote{Model: m, Action: a})
		}
		sort.Slice(votes, func(i, j int) bool { return votes[i].Model < votes[j].Model })
		tStr := "-"
		if sig.CreatedAt > 0 {
			tStr = time.Unix(sig.CreatedAt, 0).In(kst).Format("01-02 15:04")
		}
		recentRows = append(recentRows, signalBacktestRow{
			ID:          sig.ID,
			Date:        sig.Date,
			Time:        tStr,
			Symbol:      sig.Symbol,
			Name:        sig.Name,
			SignalPrice: sig.SignalPrice,
			Outcome:     outLabel,
			ReturnPct:   simRate * 100,
			HasOutcome:  hasOut,
			Votes:       votes,
		})
	}

	return backtestReport{
		GeneratedAt:      time.Now().In(kst).Format("2006-01-02 15:04:05"),
		PrimaryModel:     primaryModel,
		RecommendedModel: recommended,
		TPPct:            tpPct,
		SLPct:            slPct,
		SignalsCount:     len(sigMap),
		JudgmentsCount:   totalVotes,
		Models:           models,
		RecentSignals:    recentRows,
	}
}

func (s *server) handleBacktest(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.loadConfig()
	if cfg == nil {
		cfg = &Config{Trading: defaultTrading()}
	}

	sessionToken := ""
	if cookie, err := r.Cookie("admin_session"); err == nil {
		sessionToken = cookie.Value
	}
	loggedIn := adminSessions.valid(sessionToken)

	proxyAuth := false
	if given := r.Header.Get("X-Proxy-Token"); given != "" && cfg.ProxyToken != "" {
		proxyAuth = subtle.ConstantTimeCompare([]byte(cfg.ProxyToken), []byte(given)) == 1
	}

	tpPct := takeProfitRate * 100
	slPct := stopLossRate * 100
	if v, err := strconv.ParseFloat(r.URL.Query().Get("tp"), 64); err == nil && v > 0 && v <= 20 {
		tpPct = v
	}
	if v, err := strconv.ParseFloat(r.URL.Query().Get("sl"), 64); err == nil && v < 0 && v >= -20 {
		slPct = v
	}

	message := ""
	if r.Method == http.MethodPost {
		if !loggedIn && !proxyAuth {
			writeError(w, 401, "인증이 필요합니다.")
			return
		}
		r.ParseForm()
		if loggedIn && !proxyAuth && !s.validCSRF(r, sessionToken) {
			message = "요청이 만료됐습니다. 페이지를 새로고침한 뒤 다시 시도하세요."
		} else if r.PostForm.Has("set_primary") {
			model := normalizeModelName(r.PostForm.Get("primary_model"))
			set := cfg.settings()
			set.PrimaryModel = model
			cfg.Trading = normalizeTrading(set)
			cfg.TradingSet = true
			if s.store.saveConfig(cfg) == nil {
				s.store.engineLog("주모델 변경: " + cfg.Trading.PrimaryModel)
				message = "주모델을 '" + cfg.Trading.PrimaryModel + "'(으)로 지정했습니다. 이제 이 모델의 판정이 실거래/모의거래를 주도합니다."
			} else {
				message = "설정을 저장하지 못했습니다."
			}
		}
		if v, err := strconv.ParseFloat(r.PostForm.Get("tp"), 64); err == nil && v > 0 && v <= 20 {
			tpPct = v
		}
		if v, err := strconv.ParseFloat(r.PostForm.Get("sl"), 64); err == nil && v < 0 && v >= -20 {
			slPct = v
		}
	}

	if r.URL.Query().Get("format") == "json" {
		if !loggedIn && !proxyAuth {
			writeError(w, 401, "인증이 필요합니다.")
			return
		}
		writeJSON(w, 200, s.runBacktestSimulation(tpPct, slPct))
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !loggedIn {
		w.Write([]byte(renderTodayLogin(cfg.AdminPasswordHash == "", "")))
		return
	}
	report := s.runBacktestSimulation(tpPct, slPct)
	reportJSON, _ := json.Marshal(report)
	w.Write([]byte(renderBacktestHTML(string(reportJSON), csrfToken(sessionToken), message)))
}

func renderBacktestHTML(reportJSON, csrf, message string) string {
	safeJSON := strings.ReplaceAll(reportJSON, "</", `<\/`)
	msgHTML := ""
	if message != "" {
		msgHTML = `<div class="msg">` + h(message) + `</div>`
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="ko">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>모델 백테스트 · 주모델 지정</title>
<style>
:root{
  --bg:#f3f5f9;--card:#ffffff;--line:#e5e7eb;--line-soft:#f1f5f9;--text:#0f172a;--muted:#64748b;
  --primary:#2563eb;--primary-soft:#eff6ff;--pos:#059669;--pos-soft:#ecfdf5;--neg:#e11d48;--neg-soft:#fff1f2;
  --warn:#d97706;--warn-soft:#fffbeb;--slate-soft:#f1f5f9;--shadow:0 1px 3px rgba(15,23,42,.05),0 6px 18px rgba(15,23,42,.04);
}
*{box-sizing:border-box}
html,body{margin:0;padding:0;background:var(--bg);color:var(--text);font-family:-apple-system,BlinkMacSystemFont,"Pretendard","Apple SD Gothic Neo","Malgun Gothic",sans-serif;-webkit-font-smoothing:antialiased}
.num{font-variant-numeric:tabular-nums}
.wrap{max-width:1120px;margin:0 auto;padding:16px 14px 48px}
@media(min-width:768px){.wrap{padding:24px 24px 64px}}
.topbar{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;margin-bottom:18px}
.brand h1{margin:0;font-size:20px;font-weight:800;letter-spacing:-.02em}
.brand-sub{font-size:12px;color:var(--muted);margin-top:2px}
.actions{display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.pill{display:inline-flex;align-items:center;gap:5px;padding:6px 12px;border-radius:999px;font-size:12px;font-weight:700;border:1px solid var(--line);background:var(--card);color:var(--text);text-decoration:none;cursor:pointer}
.pill.active-model{background:var(--primary-soft);color:var(--primary);border-color:#bfdbfe}
.card{background:var(--card);border:1px solid var(--line);border-radius:18px;padding:18px;box-shadow:var(--shadow);margin-bottom:16px}
.card-head{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;margin-bottom:14px}
.card-title{font-size:16px;font-weight:800;margin:0}
.card-sub{font-size:12px;color:var(--muted)}
.msg{background:var(--pos-soft);color:#065f46;border:1px solid #a7f3d0;padding:12px 14px;border-radius:12px;font-size:13px;font-weight:600;margin-bottom:14px}
.sim-bar{display:flex;flex-wrap:wrap;gap:10px;align-items:flex-end}
.field-sm{display:flex;flex-direction:column;gap:4px;font-size:12px;font-weight:700;color:var(--muted)}
.field-sm input{padding:9px 12px;border:1px solid #d1d5db;border-radius:10px;font-size:14px;width:120px}
.field-md input{width:180px}
button{padding:9px 15px;border:1px solid var(--line);border-radius:10px;background:var(--card);color:var(--text);font-size:13px;font-weight:700;cursor:pointer}
button.primary{background:var(--text);color:#fff;border-color:var(--text)}
button.btn-sm{padding:6px 11px;font-size:12px;border-radius:8px}
.badge{display:inline-flex;align-items:center;padding:4px 9px;border-radius:999px;font-size:11px;font-weight:700;white-space:nowrap}
.badge.buy{background:var(--primary-soft);color:var(--primary)}
.badge.pos{background:var(--pos-soft);color:var(--pos)}
.badge.sell{background:var(--neg-soft);color:var(--neg)}
.badge.idle{background:var(--slate-soft);color:var(--muted)}
.pos{color:var(--pos)}.neg{color:var(--neg)}
.model-cards{display:flex;flex-direction:column;gap:10px}
.model-card{border:1px solid var(--line);border-radius:14px;padding:14px;background:#fafbfd}
.model-top{display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:10px}
.model-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;font-size:12px;color:var(--muted)}
.model-grid strong{display:block;color:var(--text);font-size:13px;margin-top:2px}
.table-wrap{display:none;overflow-x:auto}
table{width:100%%;border-collapse:collapse;font-size:13px}
th{text-align:left;font-size:12px;font-weight:700;color:var(--muted);padding:10px 8px;border-bottom:1px solid var(--line);white-space:nowrap}
td{padding:11px 8px;border-bottom:1px solid var(--line-soft);vertical-align:middle}
.td-right{text-align:right}
@media(min-width:768px){.model-cards{display:none}.table-wrap{display:block}}
.empty{padding:24px 12px;text-align:center;color:var(--muted);font-size:13px;background:#fafbfd;border:1px dashed var(--line);border-radius:14px}
.vote-list{display:flex;flex-wrap:wrap;gap:6px}
</style>
</head>
<body>
<div class="wrap">
  <header class="topbar">
    <div class="brand">
      <h1>모델 백테스트 · 주모델 지정</h1>
      <div class="brand-sub" id="subtitle">시그널 및 판정 기록 분석</div>
    </div>
    <div class="actions">
      <span class="pill active-model" id="primaryPill">주모델: -</span>
      <a class="pill" href="today">퀀트 대시보드</a>
      <a class="pill" href="admin">관리 설정</a>
      <a class="pill" href="?logout=1">로그아웃</a>
    </div>
  </header>
  %s
  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">주모델 지정 및 백테스트 시뮬레이션</h2>
        <div class="card-sub">주모델로 지정된 모델의 승인/거절만 실제 매매에 반영되며, 나머지 모델은 백테스트용으로 기록됩니다.</div>
      </div>
    </div>
    <div style="display:flex;flex-wrap:wrap;gap:16px;justify-content:space-between;align-items:flex-end">
      <form method="get" class="sim-bar">
        <label class="field-sm">익절 시뮬레이션 (%%)
          <input type="number" step="0.1" min="0.1" max="20" name="tp" id="tpInput">
        </label>
        <label class="field-sm">손절 시뮬레이션 (%%)
          <input type="number" step="0.1" min="-20" max="-0.1" name="sl" id="slInput">
        </label>
        <button class="primary" type="submit">시뮬레이션 실행</button>
      </form>
      <form method="post" class="sim-bar">
        <input type="hidden" name="csrf" value="%s">
        <label class="field-sm field-md">주모델 직접 지정
          <input type="text" name="primary_model" id="primaryInput" placeholder="예: muse, gpt, luna, terra">
        </label>
        <button class="primary" type="submit" name="set_primary" value="1">주모델 저장</button>
      </form>
    </div>
  </section>

  <section class="card">
    <div class="card-head">
      <h2 class="card-title">모델별 승률 시뮬레이션 결과</h2>
      <span class="card-sub num" id="simMeta"></span>
    </div>
    <div id="modelsContainer"></div>
  </section>

  <section class="card">
    <div class="card-head">
      <h2 class="card-title">최근 시그널별 모델 판정 비교</h2>
      <span class="card-sub">최대 30건</span>
    </div>
    <div id="signalsContainer"></div>
  </section>
</div>

<script>
const REPORT = %s;
const CSRF = %q;
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, m => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m]));
const pnlClass = (n) => Number(n || 0) > 0 ? 'pos' : (Number(n || 0) < 0 ? 'neg' : '');
const fmtPct = (n) => (Number(n || 0) > 0 ? '+' : '') + Number(n || 0).toFixed(2) + '%%';

document.getElementById('primaryPill').textContent = '주모델: ' + REPORT.primaryModel.toUpperCase();
document.getElementById('primaryInput').value = REPORT.primaryModel;
document.getElementById('tpInput').value = REPORT.tpPct;
document.getElementById('slInput').value = REPORT.slPct;
document.getElementById('subtitle').textContent = '업데이트 ' + REPORT.generatedAt + ' · 익절 ' + fmtPct(REPORT.tpPct) + ' / 손절 ' + fmtPct(REPORT.slPct);
document.getElementById('simMeta').textContent = '시그널 ' + REPORT.signalsCount + '건 · 판정 ' + REPORT.judgmentsCount + '건';

function selectForm(model) {
  return '<form method="post" style="display:inline">' +
    '<input type="hidden" name="csrf" value="' + esc(CSRF) + '">' +
    '<input type="hidden" name="primary_model" value="' + esc(model) + '">' +
    '<button class="btn-sm" type="submit" name="set_primary" value="1">주모델 지정</button></form>';
}

if (!REPORT.models || !REPORT.models.length) {
  document.getElementById('modelsContainer').innerHTML = '<div class="empty">아직 기록된 모델 판정이 없습니다.</div>';
} else {
  const cards = '<div class="model-cards">' + REPORT.models.map((m, idx) => {
    const badges = (m.isPrimary ? '<span class="badge buy">주모델</span> ' : '') +
      (idx === 0 && m.model === REPORT.recommendedModel ? '<span class="badge pos">승률 1위</span>' : '');
    return '<div class="model-card">' +
      '<div class="model-top"><div><strong>#' + (idx+1) + ' ' + esc(m.model) + '</strong> ' + badges + '</div>' +
      (m.isPrimary ? '' : selectForm(m.model)) + '</div>' +
      '<div class="model-grid">' +
      '<div>진입 승률<strong class="num">' + m.winRate.toFixed(1) + '%% (' + m.wins + '승 ' + m.losses + '패)</strong></div>' +
      '<div>판정 정확도<strong class="num">' + m.decisionAccuracy.toFixed(1) + '%%</strong></div>' +
      '<div>누적 수익률<strong class="num ' + pnlClass(m.cumReturnPct) + '">' + fmtPct(m.cumReturnPct) + '</strong></div>' +
      '<div>평균 수익률<strong class="num ' + pnlClass(m.avgReturnPct) + '">' + fmtPct(m.avgReturnPct) + '</strong></div>' +
      '<div>승인 / 거절<strong class="num">' + m.approveCount + ' / ' + m.rejectCount + '</strong></div>' +
      '<div>손실방어 / 기회손실<strong class="num">' + m.avoidedLosses + ' / ' + m.missedWins + '</strong></div>' +
      '</div></div>';
  }).join('') + '</div>';

  const rows = REPORT.models.map((m, idx) => {
    const badges = (m.isPrimary ? '<span class="badge buy">주모델</span> ' : '') +
      (idx === 0 && m.model === REPORT.recommendedModel ? '<span class="badge pos">추천</span>' : '');
    return '<tr>' +
      '<td class="num"><strong>#' + (idx+1) + '</strong></td>' +
      '<td><strong>' + esc(m.model) + '</strong> ' + badges + '</td>' +
      '<td class="td-right num"><strong>' + m.winRate.toFixed(1) + '%%</strong> (' + m.wins + '/' + (m.wins+m.losses) + ')</td>' +
      '<td class="td-right num">' + m.decisionAccuracy.toFixed(1) + '%%</td>' +
      '<td class="td-right num ' + pnlClass(m.cumReturnPct) + '" style="font-weight:700">' + fmtPct(m.cumReturnPct) + '</td>' +
      '<td class="td-right num ' + pnlClass(m.avgReturnPct) + '">' + fmtPct(m.avgReturnPct) + '</td>' +
      '<td class="td-right num">' + m.approveCount + ' / ' + m.rejectCount + '</td>' +
      '<td class="td-right num">' + m.avoidedLosses + ' / ' + m.missedWins + '</td>' +
      '<td class="td-right">' + (m.isPrimary ? '<span class="card-sub">적용 중</span>' : selectForm(m.model)) + '</td>' +
      '</tr>';
  }).join('');

  const tbl = '<div class="table-wrap"><table><thead><tr>' +
    '<th>순위</th><th>모델</th><th class="td-right">진입 승률</th><th class="td-right">판정 정확도</th>' +
    '<th class="td-right">누적 수익률</th><th class="td-right">평균 수익률</th>' +
    '<th class="td-right">승인/거절</th><th class="td-right">방어/놓침</th><th class="td-right">주모델</th>' +
    '</tr></thead><tbody>' + rows + '</tbody></table></div>';

  document.getElementById('modelsContainer').innerHTML = cards + tbl;
}

if (!REPORT.recentSignals || !REPORT.recentSignals.length) {
  document.getElementById('signalsContainer').innerHTML = '<div class="empty">아직 기록된 시그널이 없습니다.</div>';
} else {
  const sigRows = REPORT.recentSignals.map(s => {
    const outBadge = !s.hasOutcome ? '<span class="badge idle">대기</span>' :
      '<span class="badge ' + (s.returnPct >= 0 ? 'pos' : 'sell') + '">' + esc(s.outcome) + ' ' + fmtPct(s.returnPct) + '</span>';
    const votes = (s.votes || []).map(v => {
      const cls = v.action === 'approve' ? 'buy' : (v.action === 'reject' ? 'sell' : 'idle');
      return '<span class="badge ' + cls + '">' + esc(v.model) + ': ' + esc(v.action) + '</span>';
    }).join('');
    return '<tr>' +
      '<td class="num">' + esc(s.time) + '</td>' +
      '<td><strong>' + esc(s.name) + '</strong> <span class="card-sub">' + esc(s.symbol) + '</span></td>' +
      '<td class="td-right num">' + Math.round(s.signalPrice || 0).toLocaleString('ko-KR') + '원</td>' +
      '<td>' + outBadge + '</td>' +
      '<td><div class="vote-list">' + (votes || '<span class="card-sub">-</span>') + '</div></td>' +
      '</tr>';
  }).join('');
  document.getElementById('signalsContainer').innerHTML = '<div class="table-wrap" style="display:block"><table><thead><tr>' +
    '<th>시각</th><th>종목</th><th class="td-right">신호가</th><th>결과</th><th>모델별 판정</th>' +
    '</tr></thead><tbody>' + sigRows + '</tbody></table></div>';
}
</script>
</body>
</html>`, msgHTML, h(csrf), safeJSON, csrf)
}
