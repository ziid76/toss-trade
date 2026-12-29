package main

// 퀀트 자동매매 대시보드 (/toss-proxy/today.php).
// 보유 상황, 누적 수익률, 후보 목록, 매수/매도 신호 생성 여부, 매수·매도 체결 및 보유 이력을
// 모바일과 데스크톱 모두에서 직관적으로 확인할 수 있습니다.
// ?date=YYYY-MM-DD로 날짜를 골라 그날의 거래 현황·거래 목록·시스템 로그(표)를 볼 수 있고,
// 기본값은 오늘입니다. 전체 누적과 현재 보유는 날짜 선택과 무관하며 거래·추천·신호는 조회일 기준입니다.

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type todayPositionView struct {
	EntryUnix      int64   `json:"-"`
	Symbol         string  `json:"symbol"`
	Name           string  `json:"name"`
	Qty            int64   `json:"qty"`
	EntryPrice     float64 `json:"entryPrice"`
	EntryTime      string  `json:"entryTime"`
	EntryDate      string  `json:"entryDate"`
	Mode           string  `json:"mode"`
	Invested       float64 `json:"invested"`
	CurrentPrice   float64 `json:"currentPrice"`
	HasLivePrice   bool    `json:"hasLivePrice"`
	UnrealizedPnL  float64 `json:"unrealizedPnL"`
	UnrealizedRate float64 `json:"unrealizedRate"`
}

type todayCandidateView struct {
	Active       bool    `json:"active,omitempty"`
	Source       string  `json:"source,omitempty"`
	Verification string  `json:"verification,omitempty"`
	Symbol       string  `json:"symbol"`
	Name         string  `json:"name"`
	Reason       string  `json:"reason"`
	Price        float64 `json:"price"`
	Avg30        float64 `json:"avg30"`
	MomentumPct  float64 `json:"momentumPct"`
	HasMetrics   bool    `json:"hasMetrics"`
	SignalState  string  `json:"signalState"` // "HOLDING" | "PENDING" | "COOLDOWN" | "BUY_SIGNAL" | "WATCHING" | "COLLECTING"
	SignalLabel  string  `json:"signalLabel"`
}

type todayTradeView struct {
	EntryID      string  `json:"-"`
	SellUnix     int64   `json:"-"`
	ID           string  `json:"id"`
	Date         string  `json:"date"`
	Symbol       string  `json:"symbol"`
	Name         string  `json:"name"`
	Mode         string  `json:"mode"`
	Qty          int64   `json:"qty"`
	BuyPrice     float64 `json:"buyPrice"`
	BuyTime      string  `json:"buyTime"`
	BuyTimeUnix  int64   `json:"buyTimeUnix"`
	Status       string  `json:"status"` // "OPEN" | "CLOSED"
	SellPrice    float64 `json:"sellPrice"`
	SellTime     string  `json:"sellTime"`
	SellReason   string  `json:"sellReason"`
	CurrentPrice float64 `json:"currentPrice"`
	HasLivePrice bool    `json:"hasLivePrice"`
	PnL          float64 `json:"pnl"`
	ReturnRate   float64 `json:"returnRate"`
	IsToday      bool    `json:"isToday"`
}

// 선택한 날짜의 거래 현황 요약.
type todayDaySummary struct {
	soldCost    float64 // 당일 매도 물량의 매수 원금
	Date        string  `json:"date"`
	BuyCount    int     `json:"buyCount"`
	BuyAmount   float64 `json:"buyAmount"`
	SellCount   int     `json:"sellCount"`
	SellAmount  float64 `json:"sellAmount"`
	RealizedPnL float64 `json:"realizedPnL"`
	ReturnRate  float64 `json:"returnRate"` // 실현손익 / 매도 원금(%)
	WinCount    int     `json:"winCount"`
	LossCount   int     `json:"lossCount"`
	OpenCount   int     `json:"openCount"` // 그날 매수해 해당일 종료 시점까지 보유
	BuySignals  int     `json:"buySignals"`
	SellSignals int     `json:"sellSignals"`
	TradeCount  int     `json:"tradeCount"` // 표에 표시되는 거래 건수
}

// 시스템 로그 한 줄을 표(시각 | 구분 | 내용)로 보여주기 위한 뷰.
type logRowView struct {
	Date     string `json:"date"`
	Time     string `json:"time"`
	Category string `json:"category"`
	Tone     string `json:"tone"` // buy | sell | pos | warn | idle
	Message  string `json:"message"`
}

// "[2026-12-16 13:06:02] 메시지" 형식에서 시각과 내용을 분리하고
// 키워드로 구분을 붙입니다. 형식이 다르면 전체를 내용으로 취급합니다.
func parseLogLine(line string) logRowView {
	row := logRowView{Time: "-", Message: strings.TrimSpace(line)}
	if len(line) > 21 && line[0] == '[' && line[20] == ']' {
		stamp := line[1:20]
		if _, err := time.ParseInLocation("2006-01-02 15:04:05", stamp, kst); err == nil {
			row.Date = stamp[:10]
			row.Time = stamp[11:]
			row.Message = strings.TrimSpace(line[21:])
		}
	}
	row.Category, row.Tone = logCategory(row.Message)
	return row
}

func logCategory(msg string) (string, string) {
	contains := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(msg, w) {
				return true
			}
		}
		return false
	}
	switch {
	case contains("오류", "실패", "경고", "불명", "수동 확인", "error", "Error"):
		return "오류·경고", "warn"
	case contains("거절", "보류", "쿨다운", "억제", "진입하지 않", "차단"):
		return "거절·보류", "sell"
	case contains("승인"):
		return "승인", "pos"
	case contains("설정", "킬스위치", "주모델", "토큰", "비밀번호"):
		return "설정", "idle"
	case contains("매도", "청산", "익절", "손절", "트레일링", "부분 익절"):
		return "매도", "sell"
	case contains("매수", "진입 체결"):
		return "매수", "buy"
	case contains("지수"):
		return "지수", "idle"
	case contains("신호", "시그널", "판단 대기", "후보", "만료", "재신호"):
		return "신호", "buy"
	default:
		return "기타", "idle"
	}
}

// 로그 줄들을 시각 | 구분 | 내용 표 HTML로 렌더링합니다(관리 화면용).
// newestFirst가 true면 최신 줄이 맨 위에 옵니다.
func renderLogTable(lines []string, newestFirst bool) string {
	if len(lines) == 0 {
		return `<div class="empty">표시할 로그가 없습니다.</div>`
	}
	var b strings.Builder
	b.WriteString(`<div class="log-scroll" tabindex="0"><table class="log-table"><thead><tr><th>시각</th><th>구분</th><th>내용</th></tr></thead><tbody>`)
	writeRow := func(line string) {
		row := parseLogLine(line)
		when := row.Time
		if row.Date != "" {
			when = row.Date[5:] + " " + row.Time
		}
		b.WriteString(`<tr><td class="num log-time">` + h(when) + `</td><td><span class="log-badge log-` +
			h(row.Tone) + `">` + h(row.Category) + `</span></td><td class="log-msg">` + h(row.Message) + `</td></tr>`)
	}
	if newestFirst {
		for i := len(lines) - 1; i >= 0; i-- {
			writeRow(lines[i])
		}
	} else {
		for _, line := range lines {
			writeRow(line)
		}
	}
	b.WriteString(`</tbody></table></div>`)
	return b.String()
}

type todayDashboardData struct {
	Timeline         map[string]*stockTimeline `json:"timeline"`
	Recommendations  []todayCandidateView      `json:"recommendations"`
	MarketStatus     string                    `json:"marketStatus"`
	MorningHTML      string                    `json:"morningHTML"`
	Signals          []dashboardSignal         `json:"signals"`
	MuseBuys         []string                  `json:"museBuys"`
	InternalGPT      bool                      `json:"internalGPT"`
	GeneratedAt      string                    `json:"generatedAt"`
	Today            string                    `json:"today"`
	SelectedDate     string                    `json:"selectedDate"`
	PrevDate         string                    `json:"prevDate"`
	NextDate         string                    `json:"nextDate"`
	IsTodaySelected  bool                      `json:"isTodaySelected"`
	History          dashboardHistory          `json:"history"`
	DaySummary       todayDaySummary           `json:"daySummary"`
	DayTrades        []todayTradeView          `json:"dayTrades"`
	Mode             string                    `json:"mode"`
	RequireMuse      bool                      `json:"requireMuse"`
	Budget           int64                     `json:"budget"`
	MaxTrades        int                       `json:"maxTrades"`
	MaxPositions     int                       `json:"maxPositions"`
	DailyLossLimit   int64                     `json:"dailyLossLimit"`
	StopLossPct      float64                   `json:"stopLossPct"`
	TakeProfitPct    float64                   `json:"takeProfitPct"`
	StopLossAmount   int64                     `json:"stopLossAmount"`
	Rules            string                    `json:"rules"`
	TradesToday      int                       `json:"tradesToday"`
	InvestedAmount   float64                   `json:"investedAmount"`
	RemainingBudget  float64                   `json:"remainingBudget"`
	TodayRealizedPnL float64                   `json:"todayRealizedPnL"`
	TodayReturnRate  float64                   `json:"todayReturnRate"`
	CumRealizedPnL   float64                   `json:"cumRealizedPnL"`
	UnrealizedPnL    float64                   `json:"unrealizedPnL"`
	TotalPnL         float64                   `json:"totalPnL"`
	CumReturnRate    float64                   `json:"cumReturnRate"`
	RealizedRate     float64                   `json:"realizedRate"`
	ClosedCount      int                       `json:"closedCount"`
	WinCount         int                       `json:"winCount"`
	WinRate          float64                   `json:"winRate"`
	LastRunAt        string                    `json:"lastRunAt"`
	LastTickResult   string                    `json:"lastTickResult"`
	SignalActive     bool                      `json:"signalActive"`
	SignalBadge      string                    `json:"signalBadge"`
	SignalTone       string                    `json:"signalTone"` // "buy" | "sell" | "warn" | "idle" | "off"
	SignalTitle      string                    `json:"signalTitle"`
	SignalDetail     string                    `json:"signalDetail"`
	LastSignalAt     string                    `json:"lastSignalAt"`
	LastSignalMsg    string                    `json:"lastSignalMsg"`
	CandidatesDate   string                    `json:"candidatesDate"`
	CandidatesRecAt  string                    `json:"candidatesReceivedAt"`
	CandidatesActive bool                      `json:"candidatesActive"`
	Positions        []todayPositionView       `json:"positions"`
	Candidates       []todayCandidateView      `json:"candidates"`
	Trades           []todayTradeView          `json:"trades"`
}

func (s *server) buildTodayData() todayDashboardData {
	return s.buildTodayDataForDate("")
}

// selectedDate가 비었거나 형식이 잘못되면 오늘을 선택한 것으로 봅니다.
func (s *server) buildTodayDataForDate(selectedDate string) todayDashboardData {
	cfg := s.store.loadConfig()
	if cfg == nil {
		cfg = &Config{Trading: defaultTrading()}
	}
	set := cfg.settings()
	st := s.store.loadState()
	now := time.Now().In(kst)
	nowUnix := now.Unix()
	today := now.Format("2006-01-02")
	selTime, err := time.ParseInLocation("2006-01-02", selectedDate, kst)
	if err != nil || selectedDate > today {
		selTime = now
		selectedDate = today
	}
	prevDate := selTime.AddDate(0, 0, -1).Format("2006-01-02")
	nextDate := selTime.AddDate(0, 0, 1).Format("2006-01-02")
	names := s.store.candidateNames()

	latestSnap := func(sym string) (float64, bool) {
		if st.Date != today {
			return 0, false
		}
		snaps := st.Snapshots[sym]
		if len(snaps) == 0 {
			return 0, false
		}
		p := snaps[len(snaps)-1][1]
		return p, p > 0
	}

	// 1) 현재 보유 포지션
	positions := make([]todayPositionView, 0, len(st.positions()))
	totalUnrealized := 0.0
	for _, p := range st.positions() {
		name := names[p.Symbol]
		if name == "" {
			name = p.Symbol
		}
		cur, hasLive := latestSnap(p.Symbol)
		invested := p.EntryPrice * float64(p.Qty)
		unrealized := 0.0
		unrealizedRate := 0.0
		if hasLive && p.EntryPrice > 0 {
			unrealized = (cur - p.EntryPrice) * float64(p.Qty)
			unrealizedRate = (cur - p.EntryPrice) / p.EntryPrice * 100
			totalUnrealized += unrealized
		}
		positions = append(positions, todayPositionView{
			Symbol:         p.Symbol,
			Name:           name,
			Qty:            p.Qty,
			EntryPrice:     p.EntryPrice,
			EntryUnix:      p.EntryTime,
			EntryTime:      time.Unix(p.EntryTime, 0).In(kst).Format("2006-01-02 15:04"),
			EntryDate:      p.Date,
			Mode:           p.Mode,
			Invested:       invested,
			CurrentPrice:   cur,
			HasLivePrice:   hasLive,
			UnrealizedPnL:  unrealized,
			UnrealizedRate: unrealizedRate,
		})
	}

	investedAmt := st.investedAmount()
	remainingBudget := float64(set.Budget) - investedAmt
	if remainingBudget < 0 {
		remainingBudget = 0
	}

	todayRealized := 0.0
	tradesToday := 0
	if st.Date == today {
		todayRealized = st.RealizedToday
		tradesToday = st.TradesToday
	}

	// 2) 매수/매도 거래 이력 및 누적 수익률
	rawTrades := s.store.loadTrades()
	tradeViews := make([]todayTradeView, 0, len(rawTrades)+len(positions))
	dayTrades := make([]todayTradeView, 0)
	days := dashboardDays{}
	day := days.day(selectedDate)
	openSymbolsInTrades := map[string]bool{}
	cumRealized := 0.0
	closedCount := 0
	winCount := 0

	for _, tr := range rawTrades {
		if tr == nil {
			continue
		}
		name := tr.Name
		if name == "" {
			name = names[tr.Symbol]
		}
		if name == "" {
			name = tr.Symbol
		}
		tv := todayTradeView{
			EntryID:     tr.EntryID,
			ID:          tr.ID,
			Date:        tr.Date,
			Symbol:      tr.Symbol,
			Name:        name,
			Mode:        tr.Mode,
			Qty:         tr.Qty,
			BuyPrice:    tr.BuyPrice,
			BuyTime:     time.Unix(tr.BuyTime, 0).In(kst).Format("2006-01-02 15:04"),
			BuyTimeUnix: tr.BuyTime,
			Status:      tr.Status,
			IsToday:     tr.Date == today,
		}
		sellDate := ""
		if tr.Status == "CLOSED" {
			closedCount++
			cumRealized += tr.PnL
			if tr.PnL > 0 {
				winCount++
			}
			tv.SellPrice = tr.SellPrice
			sellDate = tr.Date // 매도 시각이 없는 이전 기록
			if tr.SellTime > 0 {
				tv.SellUnix = tr.SellTime
				soldAt := time.Unix(tr.SellTime, 0).In(kst)
				sellDate = soldAt.Format(time.DateOnly)
				tv.SellTime = soldAt.Format("2006-01-02 15:04")
			}
			tv.SellReason = tr.SellReason
			tv.PnL = tr.PnL
			tv.ReturnRate = tr.ReturnRate * 100
		} else {
			openSymbolsInTrades[tr.Symbol] = true
			if cur, ok := latestSnap(tr.Symbol); ok && tr.BuyPrice > 0 {
				tv.CurrentPrice = cur
				tv.HasLivePrice = true
				tv.PnL = (cur - tr.BuyPrice) * float64(tr.Qty)
				tv.ReturnRate = (cur - tr.BuyPrice) / tr.BuyPrice * 100
			}
		}
		tradeViews = append(tradeViews, tv)

		days.addTrade(tv, sellDate)
		if tr.Date == selectedDate || sellDate == selectedDate {
			// 과거 조회에는 그날 이후의 매도 결과나 현재 평가액을 섞지 않는다.
			if selectedDate != today && (tv.Status == "OPEN" || sellDate > selectedDate) {
				tv.Status = "OPEN"
				tv.SellTime, tv.SellReason = "", ""
				tv.SellPrice, tv.CurrentPrice, tv.PnL, tv.ReturnRate = 0, 0, 0, 0
				tv.HasLivePrice = false
			}
			dayTrades = append(dayTrades, tv)
		}
	}
	signals := s.store.loadSignals()
	for _, sig := range signals {
		if sig == nil {
			continue
		}
		d := days.day(sig.Date)
		if sig.Side == "SELL" {
			d.SellSignals++
		} else {
			d.BuySignals++
		}
	}

	// trades.json 도입 이전부터 보유 중인 포지션이 있으면 내역에 함께 표시
	for _, p := range positions {
		if !openSymbolsInTrades[p.Symbol] {
			synthetic := todayTradeView{
				ID:           "pos-" + p.Symbol,
				Date:         p.EntryDate,
				Symbol:       p.Symbol,
				Name:         p.Name,
				Mode:         p.Mode,
				Qty:          p.Qty,
				BuyPrice:     p.EntryPrice,
				BuyTime:      p.EntryTime,
				BuyTimeUnix:  p.EntryUnix,
				Status:       "OPEN",
				CurrentPrice: p.CurrentPrice,
				HasLivePrice: p.HasLivePrice,
				PnL:          p.UnrealizedPnL,
				ReturnRate:   p.UnrealizedRate,
				IsToday:      p.EntryDate == today,
			}
			tradeViews = append(tradeViews, synthetic)
			days.addTrade(synthetic, "")
			if p.EntryDate == selectedDate {
				if selectedDate != today {
					synthetic.CurrentPrice, synthetic.PnL, synthetic.ReturnRate = 0, 0, 0
					synthetic.HasLivePrice = false
				}
				dayTrades = append(dayTrades, synthetic)
			}
		}
	}
	history := days.history(now)
	sort.SliceStable(dayTrades, func(i, j int) bool {
		return dayTrades[i].BuyTimeUnix > dayTrades[j].BuyTimeUnix
	})

	sort.SliceStable(tradeViews, func(i, j int) bool {
		if tradeViews[i].Status != tradeViews[j].Status {
			return tradeViews[i].Status == "OPEN"
		}
		return tradeViews[i].BuyTimeUnix > tradeViews[j].BuyTimeUnix
	})

	totalPnL := cumRealized + totalUnrealized
	cumReturnRate := 0.0
	realizedRate := 0.0
	todayReturnRate := 0.0
	if set.Budget > 0 {
		cumReturnRate = totalPnL / float64(set.Budget) * 100
		realizedRate = cumRealized / float64(set.Budget) * 100
		todayReturnRate = (todayRealized + totalUnrealized) / float64(set.Budget) * 100
	}
	winRate := 0.0
	if closedCount > 0 {
		winRate = float64(winCount) / float64(closedCount) * 100
	}

	// 3) 매수·매도 신호 생성 여부
	signalActive := false
	signalBadge := "대기 중"
	signalTone := "idle"
	signalTitle := "신규 진입 신호 없음"
	signalDetail := st.LastTickResult
	if signalDetail == "" {
		signalDetail = "엔진 실행 대기 중입니다."
	}

	switch {
	case st.ForceClose && len(positions) > 0:
		signalActive = true
		signalBadge = "매도 신호"
		signalTone = "sell"
		signalTitle = "보유 포지션 강제 청산 진행"
		signalDetail = "정규장 중 미체결 확인 후 시장가 매도를 시도합니다."
	case st.Pending != nil:
		signalActive = true
		if st.Pending.Side == "BUY" {
			signalBadge = "매수 주문 중"
			signalTone = "buy"
		} else {
			signalBadge = "매도 주문 중"
			signalTone = "sell"
		}
		signalTitle = fmt.Sprintf("%s %s %d주 주문 진행 중", st.Pending.Side, s.store.symbolLabel(st.Pending.Symbol), st.Pending.Qty)
		signalDetail = fmt.Sprintf("사유: %s · 기준가 %s원", st.Pending.Reason, fmtNum(st.Pending.RefPrice))
	case st.Unknown != nil:
		signalActive = true
		signalBadge = "체결 확인 중"
		signalTone = "warn"
		signalTitle = fmt.Sprintf("%s %s 상태 확인 중", st.Unknown.Side, s.store.symbolLabel(st.Unknown.Symbol))
		signalDetail = "주문 응답 불명 상태로 미체결/보유 내역을 재확인하고 있습니다."
	case st.PendingDecision != nil:
		pd := st.PendingDecision
		signalActive = true
		if pd.TwoStage {
			signalBadge = "2단계 검토"
			if s.store.gptSettings().internal() {
				signalBadge = "GPT 매수 검토"
			}
			signalTone = "buy"
			signalTitle = s.store.signalProgress(pd) + " · " + s.store.symbolLabel(pd.Symbol)
			signalDetail = fmt.Sprintf("신호가 %s원 · 예상 %d주 · 만료 %s", fmtNum(pd.Price), pd.QtyEst, time.Unix(pd.ExpiresAt, 0).In(kst).Format("15:04:05"))
		} else if st.Approved != nil && st.Approved.ID == pd.ID {
			signalBadge = "매수 승인됨"
			signalTone = "buy"
			signalTitle = fmt.Sprintf("%s 매수 승인 완료 (체결 대기)", s.store.symbolLabel(pd.Symbol))
			signalDetail = fmt.Sprintf("신호가 %s원 · 15분 모멘텀 %+.2f%% · 예상 %d주", fmtNum(pd.Price), pd.Momentum*100, pd.QtyEst)
		} else {
			signalBadge = "매수 신호 생성"
			signalTone = "buy"
			signalTitle = fmt.Sprintf("%s 매수 신호 (Muse 판단 대기)", s.store.symbolLabel(pd.Symbol))
			signalDetail = fmt.Sprintf("신호가 %s원 · 15분 모멘텀 %+.2f%% · 30분 평균 %s원 · 만료 %s",
				fmtNum(pd.Price), pd.Momentum*100, fmtNum(pd.Avg30),
				time.Unix(pd.ExpiresAt, 0).In(kst).Format("15:04:05"))
		}
	case len(st.Rechecks) > 0 && set.Mode != "off":
		signalActive = true
		signalBadge = "매수 검토"
		signalTone = "warn"
		signalTitle = fmt.Sprintf("매수 재판단 대기 %d건", len(st.Rechecks))
		signalDetail = st.LastTickResult
	case set.Mode == "off":
		signalBadge = "거래 꺼짐"
		signalTone = "off"
		signalTitle = "자동매매가 꺼져 있습니다"
		if len(positions) > 0 {
			signalDetail = "신규 매수는 중단되며, 보유 종목의 익절/손절/강제청산은 계속 감시합니다."
		}
	}

	// 4) 후보 목록 및 종목별 신호 상태
	cand := s.store.loadCandidates()
	candDate := ""
	candRecAt := ""
	candActive := false
	candViews := []todayCandidateView{}
	if cand != nil {
		candDate = cand.Date
		candActive = candidatesActive(cand, today)
		if cand.ReceivedAt > 0 {
			candRecAt = time.Unix(cand.ReceivedAt, 0).In(kst).Format("2006-01-02 15:04")
		}
		for _, c := range cand.Candidates {
			name := c.Name
			if name == "" {
				name = names[c.Symbol]
			}
			candViews = append(candViews, todayCandidateView{Symbol: c.Symbol, Name: name, Reason: c.Reason})
		}
	}
	morning := s.store.morningForDay(selectedDate, selectedDate == today)
	recommendations := s.store.dashboardRecommendations(selectedDate, selectedDate == today, cand, candActive, morning, names)
	fillMetrics := func(cv *todayCandidateView) {
		cur, hasLive := latestSnap(cv.Symbol)
		if hasLive {
			cv.Price = cur
		}
		var past float64
		hasPast := false
		sum30, cnt30 := 0.0, 0
		if st.Date == today {
			for _, pt := range st.Snapshots[cv.Symbol] {
				ts := int64(pt[0])
				if ts <= nowUnix-720 && ts >= nowUnix-1500 {
					past = pt[1]
					hasPast = true
				}
				if ts >= nowUnix-1800 {
					sum30 += pt[1]
					cnt30++
				}
			}
		}
		if hasLive && hasPast && cnt30 >= 8 && past > 0 {
			cv.Avg30 = sum30 / float64(cnt30)
			cv.MomentumPct = (cur - past) / past * 100
			cv.HasMetrics = true
		}

		switch {
		case st.findPosition(cv.Symbol) != nil:
			cv.SignalState = "HOLDING"
			cv.SignalLabel = "보유 중"
		case st.PendingDecision != nil && st.PendingDecision.Symbol == cv.Symbol:
			cv.SignalState = "PENDING"
			cv.SignalLabel = "매수 신호"
		case st.watching(cv.Symbol):
			cv.SignalState = "PENDING"
			cv.SignalLabel = "매수 재판단 대기"
		case st.Cooldown[cv.Symbol] > nowUnix:
			cv.SignalState = "COOLDOWN"
			cv.SignalLabel = "쿨다운"
		case cv.HasMetrics && cv.MomentumPct >= set.momentumMin()*100 && cv.MomentumPct <= set.momentumMax()*100 && cv.Price > cv.Avg30:
			cv.SignalState = "BUY_SIGNAL"
			cv.SignalLabel = "모멘텀 조건 충족"
		case cv.HasMetrics:
			cv.SignalState = "WATCHING"
			cv.SignalLabel = "감시 중"
		default:
			cv.SignalState = "COLLECTING"
			cv.SignalLabel = "시세 대기"
		}
	}
	for i := range candViews {
		fillMetrics(&candViews[i])
	}
	if selectedDate == today {
		for i := range recommendations {
			if recommendations[i].SignalLabel == "" {
				fillMetrics(&recommendations[i])
			}
		}
	}
	session := krxDay(selTime)
	marketStatus := session.reason()
	if marketStatus == "" {
		marketStatus = "정규장 " + session.open.Format("15:04") + "–" + session.close.Format("15:04")
	}

	lastRunAt := "없음"
	if st.LastRun > 0 {
		lastRunAt = time.Unix(st.LastRun, 0).In(kst).Format("2006-01-02 15:04:05")
	}
	lastSignalAt := ""
	if st.LastSignalAt > 0 {
		lastSignalAt = time.Unix(st.LastSignalAt, 0).In(kst).Format("01-02 15:04")
	}

	return todayDashboardData{
		MorningHTML:      s.store.renderMorning(now, selectedDate, morning, false),
		Recommendations:  recommendations,
		MarketStatus:     marketStatus,
		Timeline:         s.store.stockTimelines(selectedDate, dayTrades, signals),
		Signals:          s.dashboardSignals(cfg, st, signals, rawTrades, selectedDate, now),
		MuseBuys:         s.store.museBuySummary(selectedDate),
		InternalGPT:      s.store.gptSettings().internal(),
		GeneratedAt:      now.Format("2006-01-02 15:04:05"),
		Today:            today,
		SelectedDate:     selectedDate,
		PrevDate:         prevDate,
		NextDate:         nextDate,
		IsTodaySelected:  selectedDate == today,
		DaySummary:       *day,
		History:          history,
		DayTrades:        dayTrades,
		Mode:             set.Mode,
		RequireMuse:      set.RequireMuse,
		Budget:           set.Budget,
		MaxTrades:        set.MaxTrades,
		MaxPositions:     maxPositions,
		DailyLossLimit:   set.DailyLossLimit,
		StopLossPct:      -set.stopLossRate() * 100,
		TakeProfitPct:    set.takeProfitRate() * 100,
		StopLossAmount:   set.StopLossAmount,
		Rules:            set.rulesSummary(),
		TradesToday:      tradesToday,
		InvestedAmount:   investedAmt,
		RemainingBudget:  remainingBudget,
		TodayRealizedPnL: todayRealized,
		TodayReturnRate:  todayReturnRate,
		CumRealizedPnL:   cumRealized,
		UnrealizedPnL:    totalUnrealized,
		TotalPnL:         totalPnL,
		CumReturnRate:    cumReturnRate,
		RealizedRate:     realizedRate,
		ClosedCount:      closedCount,
		WinCount:         winCount,
		WinRate:          winRate,
		LastRunAt:        lastRunAt,
		LastTickResult:   st.LastTickResult,
		SignalActive:     signalActive,
		SignalBadge:      signalBadge,
		SignalTone:       signalTone,
		SignalTitle:      signalTitle,
		SignalDetail:     signalDetail,
		LastSignalAt:     lastSignalAt,
		LastSignalMsg:    st.LastSignalMsg,
		CandidatesDate:   candDate,
		CandidatesRecAt:  candRecAt,
		CandidatesActive: candActive,
		Positions:        positions,
		Candidates:       candViews,
		Trades:           tradeViews,
	}
}

func (s *server) todayLogs(w http.ResponseWriter, date string) {
	w.Header().Set("Cache-Control", "no-store")
	if date == "" {
		date = time.Now().In(kst).Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		writeError(w, 400, "날짜를 확인하세요.")
		return
	}
	lines := s.store.recentLogLines(3000)
	rows := make([]logRowView, 0, 200)
	total := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(lines[i], "["+date+" ") {
			continue
		}
		row := parseLogLine(lines[i])
		if row.Date != date {
			continue
		}
		total++
		if len(rows) < 200 {
			rows = append(rows, row)
		}
	}
	writeJSON(w, 200, map[string]any{"selectedDate": date, "logRows": rows, "logTotal": total})
}

func (s *server) handleToday(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.loadConfig()
	if cfg == nil {
		cfg = &Config{Trading: defaultTrading()}
	}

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

	// X-Proxy-Token 헤더로도 JSON 조회 허용
	proxyAuth := false
	if given := r.Header.Get("X-Proxy-Token"); given != "" && cfg.ProxyToken != "" {
		proxyAuth = subtle.ConstantTimeCompare([]byte(cfg.ProxyToken), []byte(given)) == 1
	}

	selectedDate := r.URL.Query().Get("date")
	loginErr := ""
	if r.Method == http.MethodPost && cfg.AdminPasswordHash != "" {
		r.ParseForm()
		if r.PostForm.Has("login") {
			if s.checkLogin(r, r.PostForm.Get("password"), cfg.AdminPasswordHash) {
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
				target := r.URL.Path
				if _, err := time.ParseInLocation("2006-01-02", selectedDate, kst); err == nil {
					target += "?date=" + selectedDate
				}
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
			loginErr = "비밀번호가 올바르지 않습니다."
		}
	}

	if r.URL.Query().Get("format") == "logs" {
		if !loggedIn && !proxyAuth {
			writeError(w, 401, "인증이 필요합니다.")
			return
		}
		s.todayLogs(w, selectedDate)
		return
	}
	if r.URL.Query().Get("format") == "json" {
		if !loggedIn && !proxyAuth {
			writeError(w, 401, "인증이 필요합니다.")
			return
		}
		writeJSON(w, 200, s.buildTodayDataForDate(selectedDate))
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !loggedIn {
		w.Write([]byte(renderTodayLogin(cfg.AdminPasswordHash == "", loginErr)))
		return
	}
	data := s.buildTodayDataForDate(selectedDate)
	dataJSON, _ := json.Marshal(data)
	w.Write([]byte(renderTodayHTML(string(dataJSON))))
}

func renderTodayLogin(needsSetup bool, errMsg string) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="ko">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>퀀트 거래 대시보드 · 로그인</title>
<style>
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:20px;background:#f3f5f9;font-family:-apple-system,BlinkMacSystemFont,"Pretendard","Apple SD Gothic Neo","Malgun Gothic",sans-serif;color:#111827}
.card{width:100%;max-width:400px;background:#fff;border:1px solid #e5e7eb;border-radius:20px;padding:28px 24px;box-shadow:0 12px 32px rgba(15,23,42,.06)}
.eyebrow{font-size:12px;font-weight:700;letter-spacing:.04em;color:#2563eb;text-transform:uppercase;margin-bottom:6px}
h1{margin:0 0 8px;font-size:22px;font-weight:800;letter-spacing:-.02em}
p{margin:0 0 20px;color:#6b7280;font-size:14px;line-height:1.5}
label{display:block;font-size:13px;font-weight:600;color:#374151;margin-bottom:6px}
input[type=password]{width:100%;padding:12px 14px;border:1px solid #d1d5db;border-radius:12px;font-size:15px;outline:none;transition:border-color .15s}
input[type=password]:focus{border-color:#2563eb;box-shadow:0 0 0 3px rgba(37,99,235,.12)}
button,.btn{display:block;width:100%;margin-top:16px;padding:12px 16px;border:none;border-radius:12px;background:#111827;color:#fff;font-size:15px;font-weight:700;cursor:pointer;text-align:center;text-decoration:none}
.err{background:#fef2f2;color:#b91c1c;border:1px solid #fecaca;border-radius:10px;padding:10px 12px;font-size:13px;margin-bottom:14px}
.sub{margin-top:16px;text-align:center;font-size:13px}
.sub a{color:#6b7280;text-decoration:none}
</style>
</head>
<body>
<div class="card">
  <div class="eyebrow">Quant Dashboard</div>
  <h1>오늘의 퀀트 거래</h1>
`)
	if needsSetup {
		b.WriteString(`  <p>아직 관리자 비밀번호가 설정되지 않았습니다. 먼저 관리 화면에서 비밀번호와 API 키를 설정해 주세요.</p>
  <a class="btn" href="admin">관리 화면으로 이동</a>`)
	} else {
		b.WriteString(`  <p>보유 현황, 누적 수익률, 신호 및 매매 이력을 확인하려면 관리자 비밀번호로 로그인하세요.</p>`)
		if errMsg != "" {
			b.WriteString(`<div class="err">` + h(errMsg) + `</div>`)
		}
		b.WriteString(`  <form method="post">
    <label for="pw">관리자 비밀번호</label>
    <input id="pw" type="password" name="password" placeholder="비밀번호 입력" required autofocus>
    <button type="submit" name="login" value="1">대시보드 열기</button>
  </form>
  <div class="sub"><a href="admin">설정 관리 (admin)</a></div>`)
	}
	b.WriteString(`
</div>
</body>
</html>`)
	return b.String()
}

func renderTodayHTML(initialJSON string) string {
	// </script> 이스케이프 처리
	safeJSON := strings.ReplaceAll(initialJSON, "</", `<\/`)
	return `<!DOCTYPE html>
<html lang="ko">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>오늘의 퀀트 거래 대시보드</title>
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
html,body{margin:0;padding:0;background:var(--bg);color:var(--text);font-family:-apple-system,BlinkMacSystemFont,"Pretendard","Apple SD Gothic Neo","Malgun Gothic",sans-serif;-webkit-font-smoothing:antialiased}
.num{font-variant-numeric:tabular-nums}
.wrap{max-width:1120px;margin:0 auto;padding:16px 14px 48px}
@media(min-width:768px){.wrap{padding:24px 24px 64px}}

/* Top bar */
.topbar{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;margin-bottom:18px}
.brand{display:flex;align-items:center;gap:10px}
.brand-dot{width:10px;height:10px;border-radius:999px;background:#94a3b8;flex-shrink:0}
.brand-dot.live{background:var(--pos);box-shadow:0 0 0 4px rgba(5,150,105,.15)}
.brand-dot.paper{background:var(--primary);box-shadow:0 0 0 4px rgba(37,99,235,.15)}
.brand h1{margin:0;font-size:20px;font-weight:800;letter-spacing:-.02em}
.brand-sub{font-size:12px;color:var(--muted);margin-top:2px}
.actions{display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.pill{display:inline-flex;align-items:center;gap:5px;padding:6px 11px;border-radius:999px;font-size:12px;font-weight:700;border:1px solid var(--line);background:var(--card);color:var(--text);text-decoration:none;cursor:pointer}
.pill.mode-live{background:var(--pos-soft);color:var(--pos);border-color:#a7f3d0}
.pill.mode-paper{background:var(--primary-soft);color:var(--primary);border-color:#bfdbfe}
.pill.mode-off{background:var(--slate-soft);color:var(--muted)}
.pill:hover{filter:brightness(.98)}

/* 누적 지표와 일별 지표는 같은 순서로 정렬하고 배경으로 구분한다. */
[hidden]{display:none!important}
button,input,select{font:inherit}
button,a,summary,select{touch-action:manipulation}
:focus-visible{outline:3px solid #60a5fa;outline-offset:3px}
.wrap{max-width:1180px;overflow-wrap:anywhere}
.overview{background:#152844;color:#fff;border-radius:19px;padding:21px 24px;margin-bottom:12px}
.overview .card-sub,.overview .metric span,.overview .metric small{color:#b7c7dc}
.overview .pos{color:#65e4c0}.overview .neg{color:#ff9baf}
.metrics{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:0}
.metric{min-width:0;padding:0 18px;border-left:1px solid var(--line)}
.metric:first-child{padding-left:0;border:0}
.metric:last-child{padding-right:0}
.overview .metric{border-color:#354864}
.metric span,.metric small{font-size:12px;display:block;color:var(--muted);line-height:1.5}
.metric span{font-weight:600;font-size:13px}
.metric strong{display:block;font-size:clamp(18px,2vw,24px);font-weight:750;letter-spacing:-.035em;margin:5px 0}
.overview .metric:first-child strong{font-size:clamp(20px,2.4vw,28px);line-height:1.05}
.pos{color:var(--pos)}.neg{color:var(--neg)}
.current{background:var(--card);border:1px solid var(--line);border-radius:16px;padding:0 20px;margin-bottom:24px}
.current summary{padding:14px 0;gap:8px;justify-content:flex-start;flex-wrap:wrap}
.current summary:after,.feed-row summary:after,#morningDashboard summary:after{content:'＋';margin-left:auto;color:var(--primary)}
.current[open] summary:after,.feed-row details[open] summary:after,#morningDashboard details[open] summary:after{content:'−'}
#posContainer{padding-bottom:16px}
.scope-title{display:flex;align-items:baseline;gap:10px;flex-wrap:wrap}
.scope-title h2{font-size:18px;letter-spacing:-.03em;margin:0}
.day-section{border:1px solid #d6e4fb;background:#fff;border-radius:17px;padding:20px 22px;margin-bottom:20px}
.day-section .card-head{padding-bottom:16px;border-bottom:1px solid var(--line);margin-bottom:16px}
.day-section h2{color:#1d4ed8}
.views{display:flex;gap:24px;border-bottom:1px solid var(--line);margin-bottom:16px;overflow-x:auto}
.views button{border:0;border-bottom:3px solid transparent;padding:6px 1px 14px;white-space:nowrap;font-size:15px;font-weight:700;background:none;color:var(--muted);cursor:pointer}
.views button[aria-pressed=true]{border-color:var(--primary);color:var(--primary)}
.views button span{margin-left:5px;font-size:12px;font-variant-numeric:tabular-nums}
.toolbar{display:flex;justify-content:space-between;align-items:center;gap:10px;flex-wrap:wrap;margin-bottom:14px}
.toolbar select{font-size:13px;font-weight:650;background:#fff;color:var(--text);border:1px solid var(--line);padding:7px 10px;border-radius:9px}
#morningDashboard .morning-box{border:0;border-top:1px solid var(--line);box-shadow:none;border-radius:0;margin:16px 0 0;padding:16px 0 0}
#morningDashboard .morning-head h2{font-size:14px}
#morningDashboard pre{overflow-wrap:anywhere}
#tradeContainer td{white-space:nowrap}
#tradeContainer .trade-table-wrap{max-height:64vh}
#tradeContainer th{background:#f6f8fc;position:sticky;top:0}
#tradeContainer .card-sub{margin-top:4px}
@media(max-width:850px){
 .metrics{grid-template-columns:repeat(2,minmax(0,1fr));row-gap:18px}
 .metric:nth-child(odd){padding-left:0;border-left:0}
 .metric{padding:0 10px}
 .metric:nth-child(even){padding-right:0}
}
@media(max-width:580px){
 .wrap{padding:14px 10px 40px}
 .overview,.day-section,.wrap .card{padding:16px 14px}
 .current{padding:0 14px;margin-bottom:16px}
 .brand h1{font-size:18px}
 .topbar .actions{gap:6px}
 .pill{padding:7px 9px}
 .views{gap:16px}.views button{font-size:14px}
 .views button span{margin-left:3px}
 .metric strong,.overview .metric:first-child strong{font-size:clamp(15px,4.4vw,19px);line-height:1.25}
 .metric small{font-size:11px}
 .date-nav form{width:100%;order:-1}
 .date-nav form input{flex:1;min-width:0}
 #posSummary{order:2;width:100%}
 .tab{padding:6px 9px}
}

/* Signal Banner */
.signal-card{padding:14px 0;display:flex;align-items:center;justify-content:space-between;gap:10px;border-bottom:1px solid var(--line);flex-wrap:wrap}
.signal-left{display:flex;align-items:flex-start;gap:12px}
.badge{display:inline-flex;align-items:center;padding:4px 10px;border-radius:999px;font-size:12px;font-weight:700;white-space:nowrap}
.badge.buy{background:var(--primary-soft);color:var(--primary)}
.badge.sell{background:var(--neg-soft);color:var(--neg)}
.badge.warn{background:var(--warn-soft);color:var(--warn)}
.badge.pos{background:var(--pos-soft);color:var(--pos)}
.badge.idle,.badge.off{background:var(--slate-soft);color:var(--muted)}
.signal-title{font-size:15px;font-weight:700;margin-bottom:2px}
.signal-desc{font-size:13px;color:var(--muted);line-height:1.45}
.signal-meta{font-size:12px;color:var(--muted);white-space:nowrap}

/* Sections */
.card{background:var(--card);border:1px solid var(--line);border-radius:18px;padding:18px;box-shadow:var(--shadow);margin-bottom:16px}
.card-head{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;margin-bottom:14px}
.card-title{font-size:16px;font-weight:800;letter-spacing:-.01em;margin:0}
.card-sub{font-size:12px;color:var(--muted)}

/* Positions */
.pos-list{display:flex;flex-direction:column;gap:10px}
.pos-item{border:1px solid var(--line);border-radius:14px;padding:14px;background:#fafbfd}
.pos-top{display:flex;justify-content:space-between;align-items:flex-start;gap:10px;margin-bottom:10px}
.sym-name{font-size:15px;font-weight:800}
.sym-code{font-size:12px;color:var(--muted);margin-left:4px;font-weight:600}
.pos-pnl{text-align:right}
.pos-pnl-main{font-size:16px;font-weight:800}
.pos-pnl-sub{font-size:12px;font-weight:700}
.pos-meta{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;font-size:12px;color:var(--muted)}
@media(min-width:520px){.pos-meta{grid-template-columns:repeat(4,minmax(0,1fr))}}
.meta-box strong{display:block;color:var(--text);font-size:13px;margin-top:2px}
.bar-wrap{margin-top:10px;height:6px;background:#e2e8f0;border-radius:999px;overflow:hidden;position:relative}
.bar-fill{height:100%;border-radius:999px;transition:width .25s ease}
.bar-labels{display:flex;justify-content:space-between;font-size:11px;color:var(--muted);margin-top:4px}

/* Candidates */
.cand-list{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,320px),1fr));gap:10px}
.cand-item .badge{white-space:normal}
.cand-top>div{display:flex;gap:5px;align-items:center;flex-wrap:wrap}
.source{font-size:11px;font-weight:700;border-radius:6px;padding:4px 7px;color:#455c86;background:#eaf0fa}
.source.shared{color:#6340b8;background:#f1edff}
.cand-item{border:1px solid var(--line-soft);border-radius:13px;padding:12px 14px;background:#fcfdff}
.cand-top{display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:4px}
.cand-reason{font-size:12px;color:var(--muted);line-height:1.45;margin-top:4px}
.cand-metrics{display:flex;flex-wrap:wrap;gap:10px;font-size:12px;color:var(--muted);margin-top:6px}

/* Filter tabs */
.tabs{display:flex;gap:6px;flex-wrap:wrap}
.tab{padding:6px 12px;border-radius:999px;font-size:12px;font-weight:700;border:1px solid var(--line);background:#fff;color:var(--muted);cursor:pointer}
.tab.active{background:var(--text);color:#fff;border-color:var(--text)}

/* 한 거래 행을 좁은 화면에서는 카드로 표시한다. */
.trade-table-wrap{overflow:auto}
table{width:100%;border-collapse:collapse;font-size:13px}
th{text-align:left;font-size:12px;font-weight:700;color:var(--muted);padding:10px 10px;border-bottom:1px solid var(--line);white-space:nowrap}
td{padding:12px 10px;border-bottom:1px solid var(--line-soft);vertical-align:middle}
tr:last-child td{border-bottom:none}
.td-right{text-align:right}
@media(max-width:767px){
  #tradeContainer .trade-table-wrap{max-height:none}
  #tradeContainer thead{position:absolute;clip-path:inset(50%);width:1px;height:1px;overflow:hidden}
  #tradeContainer table,#tradeContainer tbody{display:block}
  #tradeContainer tr{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:11px 8px;padding:14px 12px;border:1px solid var(--line);border-radius:14px;margin-top:10px}
  #tradeContainer td{border:0;padding:0;white-space:normal;line-height:1.45}
  #tradeContainer td[data-label]:before{content:attr(data-label);display:block;color:var(--muted);font-size:11px}
  #tradeContainer td:nth-child(2){text-align:right}
  #tradeContainer td:last-child{grid-column:1/-1;border-top:1px dashed var(--line);padding-top:10px}
  #tradeContainer td:last-child:before{float:left}
  #tradeContainer .badge{white-space:normal;text-align:left}
}

.empty{padding:24px 12px;text-align:center;color:var(--muted);font-size:13px;background:#fafbfd;border:1px dashed var(--line);border-radius:14px}
details summary{cursor:pointer;font-size:14px;font-weight:700;color:var(--text);list-style:none;display:flex;align-items:center;justify-content:space-between}
details summary::-webkit-details-marker{display:none}
pre.logbox{margin:12px 0 0;background:#0f172a;color:#e2e8f0;padding:12px;border-radius:12px;font-size:11.5px;line-height:1.5;overflow:auto;max-height:260px}

/* Date navigation */
.date-nav{display:flex;flex-wrap:wrap;align-items:center;gap:8px}
.date-nav form{display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.date-nav input[type=date]{padding:7px 10px;border:1px solid var(--line);border-radius:999px;font-size:13px;font-weight:700;background:var(--card);color:var(--text);font-family:inherit}
.date-nav .pill[aria-disabled=true]{opacity:.45;pointer-events:none}

/* Log table */
#logDialog{width:min(960px,94vw);max-height:90dvh;padding:20px;border:0;border-radius:18px;color:inherit;background:var(--card,#fff);box-shadow:0 20px 80px #0f172a33}
#logDialog::backdrop{background:#0f172a80}
#logDialog .log-scroll{max-height:60dvh}
#logDialog .card-head{flex-wrap:wrap;gap:10px}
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
#signalFeed{max-height:620px;overflow:auto;scrollbar-gutter:stable}
.feed-row{padding:15px 2px;border-top:1px solid var(--line);font-size:13px;line-height:1.55;overflow-wrap:anywhere}
.feed-main{display:grid;grid-template-columns:1fr 1.2fr 1.35fr 1.7fr 1.15fr;gap:12px;align-items:start}
.feed-main strong{display:block;font-size:15px;font-variant-numeric:tabular-nums}
.feed-main small,.feed-row small{display:block;color:var(--muted);font-size:12px}
.feed-vote{display:flex;gap:6px;align-items:center;justify-content:space-between;margin-bottom:3px}
.feed-vote .badge{padding:2px 7px}
.feed-reason{margin-top:8px;color:var(--muted)}
.feed-row summary{cursor:pointer;color:var(--primary);font-weight:600;margin-top:5px}
.feed-explain{border-left:3px solid var(--line);padding:4px 10px;margin:8px 0}
@media(max-width:760px){.feed-main{grid-template-columns:1fr 1fr;gap:8px}.feed-main>div:first-child{grid-column:span 2;display:flex;align-items:center;flex-wrap:wrap;gap:6px}.feed-main strong{font-size:14px}}
` + morningCSS + historyCSS + timelineCSS + `
</style>
</head>
<body>
<div class="wrap">
  <header class="topbar">
    <div class="brand">
      <span id="modeDot" class="brand-dot"></span>
      <div>
        <h1>퀀트 거래 대시보드</h1>
        <div class="brand-sub" id="subtitle">불러오는 중...</div>
      </div>
    </div>
    <div class="actions">
      <span id="modeBadge" class="pill mode-off">-</span>
      <button id="refreshBtn" class="pill" type="button">새로고침</button>
      <button id="logsBtn" class="pill" type="button" aria-haspopup="dialog">서버 로그</button>
      <a class="pill" href="backtest">모델 백테스트</a>
      <a class="pill" href="admin">관리 설정</a>
      <a class="pill" href="?logout=1">로그아웃</a>
    </div>
  </header>

  <section class="overview" aria-labelledby="allTitle">
    <div class="card-head"><div class="scope-title"><h2 id="allTitle">전체 누적</h2><span class="card-sub" id="allMeta"></span></div>
      <div class="actions"><span class="card-sub">실거래 · 모의투자 합산</span>
        <button class="pill" type="button" id="historyBtn" aria-haspopup="dialog" aria-controls="historyDialog">상세 조회</button></div></div>
    <div class="metrics" id="kpiGrid"></div>
  </section>
  <section class="current" aria-label="현재 운영 상태">
    <div class="signal-card" id="signalCard"></div>
    <details id="positionsPanel">
      <summary>현재 보유 <span class="card-sub num" id="posSummary"></span></summary>
      <div id="posContainer"></div>
    </details>
  </section>

  <section id="daySection" class="day-section" aria-labelledby="dayTitle">
    <div class="card-head">
      <div class="scope-title"><h2 id="dayTitle">일별 거래</h2><span class="card-sub" id="selectedDateLabel"></span></div>
      <div class="date-nav">
      <a class="pill" id="prevDateLink" href="today">← 이전 날</a>
      <form method="get" action="today">
        <input type="date" name="date" id="dateInput" aria-label="조회 날짜">
        <button class="pill" type="submit">날짜 조회</button>
      </form>
      <a class="pill" id="nextDateLink" href="today">다음 날 →</a>
      <a class="pill" href="today">오늘</a>
      </div>
    </div>
    <div class="metrics" id="daySummary"></div>
  </section>

  <section class="card" aria-label="상세 내역">
    <nav class="views" id="views" aria-label="상세 내역 선택">
      <button type="button" aria-pressed="true" aria-controls="tradesView">거래 내역<span id="tradeCount"></span></button>
      <button type="button" aria-pressed="false" aria-controls="picksView">추천 종목<span id="pickCount"></span></button>
      <button type="button" aria-pressed="false" aria-controls="signalsView">시그널<span id="signalCount"></span></button>
    </nav>
    <div id="tradesView">
      <section id="stockChart" hidden>
        <div class="toolbar"><strong>거래 타임라인</strong><select id="chartSymbol" aria-label="차트 종목"></select></div>
        <div id="chartBody"></div>
      </section>
      <div class="toolbar">
        <div class="actions">
          <select id="tradeScope" aria-label="거래 내역 기간"><option value="day">조회일</option><option value="all">전체 기간</option></select>
          <div class="tabs" id="tradeTabs" aria-label="거래 상태">
            <button class="tab active" data-filter="all" aria-pressed="true" type="button">전체</button>
            <button class="tab" data-filter="open" aria-pressed="false" type="button">보유 중</button>
            <button class="tab" data-filter="closed" aria-pressed="false" type="button">매도 완료</button>
          </div>
        </div>
        <span class="card-sub" id="tradeMeta"></span>
      </div>
      <div id="tradeContainer"></div>
    </div>
    <div id="picksView" hidden>
      <div class="toolbar">
        <div class="tabs" id="sourceTabs" aria-label="추천 출처">
          <button class="tab active" data-source="all" aria-pressed="true" type="button">전체</button>
          <button class="tab" data-source="GPT" aria-pressed="false" type="button">GPT</button>
          <button class="tab" data-source="Muse" aria-pressed="false" type="button">Muse</button>
          <button class="tab" data-source="공동" aria-pressed="false" type="button">공동</button>
          <button class="tab" data-source="장전 보충" aria-pressed="false" type="button">장전 보충</button>
        </div>
        <span class="card-sub" id="candMeta"></span>
      </div>
      <div id="candContainer"></div>
      <div id="morningDashboard"></div>
    </div>
    <div id="signalsView" hidden>
    <div class="card-head"><div><h2 class="card-title" id="feedTitle">금일 시그널</h2>
      <div class="card-sub" id="feedMeta"></div></div>
      <div class="tabs" id="feedTabs" aria-label="시그널 필터">
        <button type="button" class="tab active" data-kind="all">전체</button>
        <button type="button" class="tab" data-kind="BUY">매수</button>
        <button type="button" class="tab" data-kind="SELL">매도</button>
        <button type="button" class="tab" data-kind="Waiting">검토 중</button>
        <button type="button" class="tab" data-kind="Filled">체결</button>
        <button type="button" class="tab" data-kind="none">체결 기록 없음</button>
      </div>
    </div>
    <div id="signalFeed"></div>
      <details id="museBuyCard" hidden><summary>최근 Muse 매수 판단</summary>
        <div id="museBuys" style="overflow-wrap:anywhere;line-height:1.7;font-size:13px"></div>
      </details>
    </div>
  </section>

` + historyDialogHTML + `
  <dialog id="logDialog" aria-labelledby="logTitle">
    <div class="card-head">
      <div><h2 class="card-title" id="logTitle">서버 로그</h2>
      <div class="card-sub" id="lastRunMeta"></div></div>
      <div class="actions"><button class="pill" id="reloadLogs" type="button">로그 갱신</button>
      <form method="dialog"><button class="pill" autofocus>닫기</button></form></div>
    </div>
    <div id="logContainer" aria-live="polite"></div>
  </dialog>
</div>

<script>
const INITIAL_DATA = ` + safeJSON + `;
let currentData = INITIAL_DATA;
let currentFilter = 'all';

const esc = (s) => String(s ?? '').replace(/[&<>"']/g, m => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m]));
const fmtNum = (n) => Math.round(Number(n || 0)).toLocaleString('ko-KR');
const fmtSignedNum = (n) => {
  const v = Math.round(Number(n || 0));
  return (v > 0 ? '+' : '') + v.toLocaleString('ko-KR');
};
const fmtPct = (n) => {
  const v = Number(n || 0);
  return (v > 0 ? '+' : '') + v.toFixed(2) + '%';
};
const pnlClass = (n) => Number(n || 0) > 0 ? 'pos' : (Number(n || 0) < 0 ? 'neg' : '');
const modeLabel = (m) => m === 'live' ? '실거래' : (m === 'paper' ? '모의투자' : '꺼짐');

` + timelineScript + `
let feedKind='all';
function renderSignalFeed(d){
  const box=document.getElementById('signalFeed'), all=d.signals||[];
  const open=new Set(Array.from(box.querySelectorAll('details[open]'),el=>el.dataset.key));
  const list=all.filter(a=>feedKind==='all'||a.Side===feedKind||(feedKind==='none'?!a.Filled:a[feedKind]===true));
  document.getElementById('feedTitle').textContent=(d.isTodaySelected?'금일':d.selectedDate)+' 시그널 · '+list.length+' / '+all.length+'건';
  document.getElementById('feedMeta').textContent='최신순 · 검토 중 '+all.filter(a=>a.Waiting).length+'건 · 체결 '+all.filter(a=>a.Filled).length+'건'+(d.isTodaySelected?' · 등락률은 신호가 대비 가격 변화입니다.':' · 현재가는 오늘만 표시합니다.');
  const badge=(text,tone)=>'<span class="badge '+tone+'">'+esc(text)+'</span>';
  const tone=v=>['승인','매도'].includes(v)?'pos':['거절','오류'].includes(v)?'sell':['유보','분석 중'].includes(v)?'warn':'idle';
  box.innerHTML=list.map(a=>{
    const votes=a.Votes||[], seen=new Set();
    const latest=votes.filter(v=>{const k=v.Model.toLowerCase()+(v.Role==='최종'?'#final':'');if(seen.has(k))return false;seen.add(k);return true;});
    const model=v=>esc(v.Model)+(v.Role?' · '+esc(v.Role):'');
    const summary=latest.map(v=>'<div class="feed-vote"><span>'+model(v)+(v.Round?' · '+esc(v.Round.split(' · ')[0]):'')+'</span>'+badge(v.Action,tone(v.Action))+'</div>').join('');
    const details=votes.map(v=>'<div class="feed-explain"><small>'+esc(v.Round)+'</small><b>'+model(v)+' · '+esc(v.Action)+'</b> '+esc(v.Reason)+'</div>').join('');
    const quote=!d.isTodaySelected?'조회일 기록':a.Current>0?
      '<small>'+(a.Stale?'마지막 시세':'현재가')+' · '+esc(a.QuoteAt)+'</small><strong>'+fmtNum(a.Current)+'원</strong>'+
      (a.Price>0?'<b class="'+pnlClass(a.Change)+'">'+fmtPct(a.Change)+'</b>':''):'시세 미수신';
    return '<article class="feed-row"><div class="feed-main"><div>'+badge(a.Side==='SELL'?'매도':'매수',a.Side==='SELL'?'sell':'buy')+
      '<strong>'+esc(a.Name||a.Symbol)+'</strong><small>'+esc(a.Symbol)+' · '+esc(a.Time)+'</small></div>'+
      '<div><small>신호가'+(a.Mode?' · '+modeLabel(a.Mode):'')+'</small><strong>'+(a.Price>0?fmtNum(a.Price)+'원':'—')+'</strong><small>'+(a.Qty?'신호 수량 '+fmtNum(a.Qty)+'주':'')+'</small></div>'+
      '<div>'+quote+'</div><div><small>AI 판단</small>'+(summary||'판단 기록 없음')+'</div>'+
      '<div><small>엔진 결정 · 체결</small>'+badge(a.Decision,a.Waiting?'warn':tone(a.Decision))+
      (a.NextRetry?'<div class="num">'+esc(a.NextRetry)+'</div>':'')+
      (a.RetryDelay?'<div style="color:var(--warn)">지연 · '+esc(a.RetryDelay)+'</div>':'')+
      (a.Expiry?'<small>'+esc(a.Expiry)+' 만료</small>':'')+'<div>'+esc(a.Fill)+'</div></div></div>'+
      '<div class="feed-reason"><b>발생 사유</b> '+esc(a.Reason)+'</div>'+
      '<details data-key="'+esc(a.ID)+'"'+(open.has(a.ID)?' open':'')+'><summary>판단 근거와 회차 이력</summary>'+details+'<small>신호 ID · '+esc(a.ID)+'</small></details></article>';
  }).join('')||'<div class="card-sub">표시할 시그널이 없습니다.</div>';
}
document.getElementById('feedTabs').addEventListener('click',event=>{
  const target=event.target.closest('button[data-kind]');if(!target)return;
  feedKind=target.dataset.kind;
  document.querySelectorAll('#feedTabs button').forEach(b=>{b.classList.toggle('active',b===target);b.setAttribute('aria-pressed',String(b===target));});
  renderSignalFeed(currentData);document.getElementById('signalFeed').scrollTop=0;
});
let lastMorningHTML;
let sourceFilter='all';
const el=id=>document.getElementById(id);
function metric(label,value,note,sign=0){
  return '<div class="metric"><span>'+esc(label)+'</span><strong class="num '+pnlClass(sign)+'">'+esc(value)+'</strong><small>'+esc(note)+'</small></div>';
}
` + historyScript + `
function render(d) {
  currentData = d;
  el('subtitle').textContent = d.generatedAt+' KST 갱신 · 30초 간격';
  el('prevDateLink').href = 'today?date=' + encodeURIComponent(d.prevDate);
  const nextLink = el('nextDateLink');
  if (d.isTodaySelected) nextLink.removeAttribute('href');
  else nextLink.href='today?date='+encodeURIComponent(d.nextDate);
  nextLink.setAttribute('aria-disabled',String(d.isTodaySelected));
  const input=el('dateInput');
  if (document.activeElement!==input) input.value = d.selectedDate;
  input.max = d.today;
  el('selectedDateLabel').textContent=d.marketStatus;
  el('dayTitle').textContent=d.isTodaySelected?'오늘 거래':d.selectedDate+' 거래';
  el('tradeScope').options[0].textContent=d.isTodaySelected?'오늘':d.selectedDate;
  el('signalCount').textContent=(d.signals||[]).length;
  el('pickCount').textContent=(d.recommendations||[]).length;
  renderSignalFeed(d);
  renderTimeline(d);
  const dot = document.getElementById('modeDot');
  dot.className = 'brand-dot ' + (d.mode === 'live' ? 'live' : (d.mode === 'paper' ? 'paper' : ''));
  const badge = document.getElementById('modeBadge');
  badge.className = 'pill mode-' + d.mode;
  badge.textContent = modeLabel(d.mode) + (!d.requireMuse ? ' · 기계적진입' : d.internalGPT ? ' · GPT 주도' : ' · 주모델 검토');
  const morning=document.getElementById('morningDashboard');
  const html=d.morningHTML||'';
  if(lastMorningHTML!==html){
    const expanded=morning.querySelector('details[open]');
    morning.innerHTML=html;
    lastMorningHTML=html;
    if(expanded && morning.querySelector('details'))morning.querySelector('details').open=true;
  }
  const museBuys=d.museBuys||[];
  document.getElementById('museBuyCard').hidden=!museBuys.length;
  document.getElementById('museBuys').innerHTML=museBuys.map(x=>'<div>'+esc(x)+'</div>').join('');

  // 현재 보유분의 가격이 없으면 총 손익이 확정된 것처럼 표시하지 않는다.
  const priced=d.positions.every(p=>p.hasLivePrice);
  el('allMeta').textContent=d.today+' 기준';
  el('kpiGrid').innerHTML=
    metric('총 손익',priced?fmtSignedNum(d.totalPnL)+'원':'평가 대기',
      priced && d.budget>0?'투입 한도 대비 '+fmtPct(d.cumReturnRate):'실현손익 + 평가손익',priced?d.totalPnL:0)+
    metric('누적 실현손익',fmtSignedNum(d.cumRealizedPnL)+'원',d.budget>0?'투입 한도 대비 '+fmtPct(d.realizedRate):'매도 완료 기준',d.cumRealizedPnL)+
    metric('보유 평가손익',priced?fmtSignedNum(d.unrealizedPnL)+'원':'시세 대기',
      d.positions.length?'투입 '+fmtNum(d.investedAmount)+'원':'투입 금액 0원',priced?d.unrealizedPnL:0)+
    metric('누적 승률',d.closedCount?d.winRate.toFixed(1)+'%':'—','수익 거래 '+d.winCount+'건 / 청산 '+d.closedCount+'건');
  if (historyDialog.open) renderHistory(d.history);
  const day=d.daySummary;
  el('daySummary').innerHTML=
    metric('실현손익',fmtSignedNum(day.realizedPnL)+'원',day.sellCount?'매도 원금 대비 '+fmtPct(day.returnRate):'매도 내역 없음',day.realizedPnL)+
    metric('매수 금액',fmtNum(day.buyAmount)+'원','매수 '+day.buyCount+'건'+(d.isTodaySelected?' · 진입 '+d.tradesToday+'/'+d.maxTrades+'회':''))+
    metric('매도 금액',fmtNum(day.sellAmount)+'원','매도 '+day.sellCount+'건 · '+day.winCount+'승 '+day.lossCount+'패')+
    metric('매매 신호',(day.buySignals+day.sellSignals)+'건','매수 '+day.buySignals+'건 · 매도 '+day.sellSignals+'건');

  // Signal Banner
  const lastSig = d.lastSignalAt ? ` + "`" + `<div class="signal-meta">최근 신호 · ${esc(d.lastSignalAt)}</div>` + "`" + ` : '';
  document.getElementById('signalCard').innerHTML = ` + "`" + `
    <div class="signal-left">
      <span class="badge ${esc(d.signalTone)}">${esc(d.signalBadge)}</span>
      <div>
        <div class="signal-title">현재 · ${esc(d.signalTitle)}</div>
        <div class="signal-desc">${esc(d.signalDetail)}</div>
      </div>
    </div>
    ${lastSig}
  ` + "`" + `;

  // Positions
  document.getElementById('posSummary').textContent = d.positions.length + '/' + d.maxPositions + '종목 · 잔여 한도 ' + fmtNum(d.remainingBudget) + '원 / ' + fmtNum(d.budget) + '원';
  if (!d.positions.length) {
    document.getElementById('posContainer').innerHTML = '<div class="empty">현재 보유 중인 종목이 없습니다.</div>';
  } else {
    document.getElementById('posContainer').innerHTML = '<div class="pos-list">' + d.positions.map(p => {
      const rate = p.hasLivePrice ? p.unrealizedRate : 0;
      // 손절선 ~ 익절선 구간에서의 진행률(설정값 기준)
      const slPct = d.stopLossPct || 1.2, tpPct = d.takeProfitPct || 2.0;
      const pctBar = Math.max(0, Math.min(100, ((rate + slPct) / (tpPct + slPct)) * 100));
      const barColor = rate >= 0 ? 'var(--pos)' : 'var(--neg)';
      const priceText = p.hasLivePrice ? fmtNum(p.currentPrice) + '원' : '시세 대기';
      const pnlMain = p.hasLivePrice ? fmtSignedNum(p.unrealizedPnL) + '원' : '-';
      const pnlSub = p.hasLivePrice ? fmtPct(p.unrealizedRate) : '장중 시세 없음';
      return ` + "`" + `
        <div class="pos-item">
          <div class="pos-top">
            <div>
              <span class="sym-name">${esc(p.name)}</span>
              <span class="sym-code">${esc(p.symbol)}</span>
              <span class="badge ${p.mode === 'live' ? 'pos' : 'buy'}" style="margin-left:6px">${esc(modeLabel(p.mode))}</span>
            </div>
            <div class="pos-pnl ${pnlClass(p.unrealizedPnL)}">
              <div class="pos-pnl-main num">${pnlMain}</div>
              <div class="pos-pnl-sub num">${pnlSub}</div>
            </div>
          </div>
          <div class="pos-meta">
            <div class="meta-box">매수가<strong class="num">${fmtNum(p.entryPrice)}원</strong></div>
            <div class="meta-box">현재가<strong class="num">${priceText}</strong></div>
            <div class="meta-box">수량 / 투입<strong class="num">${p.qty}주 · ${fmtNum(p.invested)}원</strong></div>
            <div class="meta-box">매수 시각<strong class="num">${esc(p.entryTime)}</strong></div>
          </div>
          <div class="bar-wrap"><div class="bar-fill" style="width:${pctBar}%;background:${barColor}"></div></div>
          <div class="bar-labels num"><span>손절 -${slPct}%</span><span>진입 0%</span><span>익절 +${tpPct}%</span></div>
        </div>
      ` + "`" + `;
    }).join('') + '</div>';
  }

  renderPicks();
  renderTrades();
}

function renderPicks(){
  const d=currentData, all=d.recommendations||[];
  const list=all.filter(c=>sourceFilter==='all'||c.source===sourceFilter||(c.source==='공동'&&['GPT','Muse'].includes(sourceFilter)));
  const sourceDate=d.isTodaySelected&&d.candidatesActive?' · Muse 기준일 '+d.candidatesDate:'';
  const active=d.isTodaySelected?' · 진입 후보 '+all.filter(c=>c.active).length+'종목':'';
  el('candMeta').textContent=d.selectedDate+active+' · 표시 '+list.length+'종목'+sourceDate;
  el('candContainer').innerHTML=list.length?'<div class="cand-list">'+list.map(c=>{
    const tone={HOLDING:'pos',PENDING:'buy',BUY_SIGNAL:'buy',COOLDOWN:'warn'}[c.signalState]||'idle';
    const quote=c.price>0?'최근가 '+fmtNum(c.price)+'원':'';
    const metrics=c.hasMetrics?' · 15분 '+fmtPct(c.momentumPct)+' · 30분 평균 '+fmtNum(c.avg30)+'원':'';
    return '<article class="cand-item"><div class="cand-top"><div><span class="source '+(c.source==='공동'?'shared':'')+'">'+
      (c.source==='공동'?'GPT + Muse':esc(c.source))+'</span><span class="sym-name">'+esc(c.name||c.symbol)+'</span>'+
      (c.name&&c.name!==c.symbol?'<span class="sym-code">'+esc(c.symbol)+'</span>':'')+'</div>'+
      (c.signalLabel?'<span class="badge '+tone+'">'+esc(c.signalLabel)+'</span>':'')+'</div>'+
      (quote?'<div class="cand-metrics num">'+esc(quote+metrics)+'</div>':'')+
      (c.reason?'<div class="cand-reason">'+esc(c.reason)+'</div>':'')+
      (c.verification?'<div class="cand-reason">'+esc(c.verification)+'</div>':'')+'</article>';
  }).join('')+'</div>':'<div class="empty">이 조건에 해당하는 추천 기록이 없습니다.</div>';
}

function selectButton(group,btn){
  el(group).querySelectorAll('button').forEach(b=>{
    b.classList.toggle('active',b===btn);
    b.setAttribute('aria-pressed',String(b===btn));
  });
}
el('views').addEventListener('click',e=>{
  const btn=e.target.closest('button');
  if(!btn)return;
  selectButton('views',btn);
  el('views').querySelectorAll('button').forEach(b=>el(b.getAttribute('aria-controls')).hidden=b!==btn);
});
el('sourceTabs').addEventListener('click',e=>{
  const btn=e.target.closest('button');if(!btn)return;
  sourceFilter=btn.dataset.source;
  selectButton('sourceTabs',btn);
  renderPicks();
});
el('tradeScope').addEventListener('change',renderTrades);

const logDialog=document.getElementById('logDialog');
let logRequest;
async function loadLogs(){
  if(logRequest)logRequest.abort();
  const request=logRequest=new AbortController();
  const date=currentData.selectedDate;
  const box=document.getElementById('logContainer');
  document.getElementById('logTitle').textContent=date+' 서버 로그';
  document.getElementById('lastRunMeta').textContent='';
  box.textContent='로그를 불러오는 중입니다…';
  logDialog.scrollTop=0;
  try{
    const res=await fetch('today?format=logs&date='+encodeURIComponent(date),{cache:'no-store',signal:request.signal});
    if(res.status===401){location.reload();return;}
    if(!res.ok)throw Error();
    const data=await res.json();
    if(!request.signal.aborted)renderLog(data);
  }catch(err){if(!request.signal.aborted)box.textContent='로그 조회 실패 · 로그 갱신을 눌러 다시 시도하세요.';}
}
document.getElementById('logsBtn').addEventListener('click',()=>{logDialog.showModal();loadLogs();});
document.getElementById('reloadLogs').addEventListener('click',loadLogs);
logDialog.addEventListener('close',()=>{if(logRequest)logRequest.abort();});
function renderLog(d) {
  const rowsData = d.logRows || [];
  const shownNote = d.logTotal > rowsData.length ? ' · 최근 ' + rowsData.length + '줄 표시' : '';
  document.getElementById('lastRunMeta').textContent = '최신순 · 최근 3,000줄 중 ' + (d.logTotal || 0) + '줄' + shownNote;
  if (!rowsData.length) {
    document.getElementById('logContainer').innerHTML = '<div class="empty">이 날짜의 로그가 없습니다. (오래된 로그는 파일 회전으로 사라졌을 수 있습니다)</div>';
    return;
  }
  const rows = rowsData.map(function(r) {
    return '<tr><td class="num log-time">' + esc(r.time) + '</td>' +
      '<td><span class="log-badge log-' + esc(r.tone) + '">' + esc(r.category) + '</span></td>' +
      '<td class="log-msg">' + esc(r.message) + '</td></tr>';
  }).join('');
  document.getElementById('logContainer').innerHTML =
    '<div class="log-scroll" tabindex="0"><table class="log-table"><thead><tr><th>시각</th><th>구분</th><th>내용</th></tr></thead><tbody>' +
    rows + '</tbody></table></div>';
}

function renderTrades() {
  const dayOnly=el('tradeScope').value==='day';
  const historical=dayOnly&&!currentData.isTodaySelected;
  const all = (dayOnly?currentData.dayTrades:currentData.trades)||[];
  const list = all.filter(t => currentFilter==='all'||t.status===currentFilter.toUpperCase());
  el('tradeCount').textContent=all.length;
  el('tradeMeta').textContent=(dayOnly?'매수일 · 매도일 기준':'전체 기간')+' · '+list.length+'건'+(historical?' · 조회일 종료 기준':'');
  el('tradeTabs').querySelector('[data-filter="open"]').textContent=historical?'당시 보유':'보유 중';

  if (!list.length) {
    document.getElementById('tradeContainer').innerHTML = '<div class="empty">표시할 매수 · 매도 내역이 없습니다.</div>';
    return;
  }

  const rowsHTML = list.map(t => {
    const isOpen = t.status === 'OPEN';
    const statusBadge = isOpen
      ? '<span class="badge buy">'+(historical?'당시 보유':'보유 중')+'</span>'
      : ` + "`" + `<span class="badge ${t.pnl >= 0 ? 'pos' : 'sell'}">${esc(t.sellReason || '매도 완료')}</span>` + "`" + `;
    const sellPriceCell = isOpen
      ? (t.hasLivePrice ? ` + "`" + `<span class="num">${fmtNum(t.currentPrice)}원</span> <span class="card-sub">(현재가)</span>` + "`" + ` : '—')
      : ` + "`" + `<span class="num">${fmtNum(t.sellPrice)}원</span>` + "`" + `;
    const sellTimeCell = isOpen ? '—' : '<span class="num">'+esc(t.sellTime || '—')+'</span>';
    const pnlCell = (isOpen && !t.hasLivePrice)
      ? '-'
      : ` + "`" + `<span class="num ${pnlClass(t.pnl)}" style="font-weight:700">${fmtSignedNum(t.pnl)}원 (${fmtPct(t.returnRate)})</span>` + "`" + `;
    return ` + "`" + `
      <tr>
        <td><strong>${esc(t.name)}</strong> <span class="sym-code">${esc(t.symbol)}</span><div class="card-sub">${esc(modeLabel(t.mode))}</div></td>
        <td>${statusBadge}</td>
        <td class="num" data-label="매수 일시">${esc(t.buyTime)}</td>
        <td class="td-right num" data-label="매수가 · 수량">${fmtNum(t.buyPrice)}원 · ${t.qty}주<div class="card-sub">${fmtNum(t.buyPrice*t.qty)}원</div></td>
        <td data-label="매도 일시">${sellTimeCell}</td>
        <td class="td-right" data-label="${isOpen ? (historical ? '매도가' : '현재가') : '매도가'}">${sellPriceCell}</td>
        <td class="td-right" data-label="손익 (수익률)">${pnlCell}</td>
      </tr>
    ` + "`" + `;
  }).join('');

  const tableHTML = ` + "`" + `
    <div class="trade-table-wrap">
      <table>
        <thead>
          <tr>
            <th>종목</th>
            <th>상태</th>
            <th>매수 일시</th>
            <th class="td-right">매수가 · 수량</th>
            <th>매도 일시</th>
            <th class="td-right">매도가 / 현재가</th>
            <th class="td-right">손익 (수익률)</th>
          </tr>
        </thead>
        <tbody>${rowsHTML}</tbody>
      </table>
    </div>
  ` + "`" + `;

  document.getElementById('tradeContainer').innerHTML = tableHTML;
}

document.getElementById('tradeTabs').addEventListener('click', (e) => {
  const btn = e.target.closest('.tab');
  if (!btn) return;
  currentFilter = btn.dataset.filter;
  selectButton('tradeTabs',btn);
  renderTrades();
});

async function refreshData() {
  const btn = document.getElementById('refreshBtn');
  btn.textContent = '갱신 중...';
  try {
    const dateParam = new URLSearchParams(location.search).has('date') ? '&date=' + encodeURIComponent(currentData.selectedDate) : '';
    const res = await fetch('today?format=json' + dateParam, {cache: 'no-store'});
    if (res.status === 401) {
      location.reload();
      return;
    }
    if (!res.ok) throw Error();
    render(await res.json());
  } catch (err) {
    el('subtitle').textContent='갱신 실패 · 마지막 확인 '+currentData.generatedAt;
    console.error(err);
  } finally {
    btn.textContent = '새로고침';
  }
}

document.getElementById('refreshBtn').addEventListener('click', refreshData);
render(INITIAL_DATA);
setInterval(refreshData, 30000);
</script>
</body>
</html>`
}
