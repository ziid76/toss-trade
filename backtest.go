package main

// 모델별 판정 백테스트 시뮬레이션 및 주모델 지정 (/toss-proxy/backtest).
// signals.json + model_judgments.json + gpt-reviews.json 데이터를 통합해
// 각 모델(muse, gpt, luna, terra 등)의 승률·정확도·누적수익률·금액 합계를 시뮬레이션하고
// 가장 성과가 좋은 모델을 주모델(판단 주도 모델)로 지정할 수 있습니다.
// 관리 화면에 있던 "모델별 장중 시그널 비교"와 판단 사유 메시지도 이 화면의
// 시그널 표(종목·시그널 금액별 정리, 매수/매도 판단과 사유 포함)로 통합했습니다.

import (
	"crypto/subtle"
	"encoding/json"
	"math"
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
	SellCount        int     `json:"sellCount"`
	HoldCount        int     `json:"holdCount"`
	ExecutedTrades   int     `json:"executedTrades"`
	Wins             int     `json:"wins"`
	Losses           int     `json:"losses"`
	PendingCount     int     `json:"pendingCount"`
	WinRate          float64 `json:"winRate"`
	DecisionAccuracy float64 `json:"decisionAccuracy"`
	AvgReturnPct     float64 `json:"avgReturnPct"`
	CumReturnPct     float64 `json:"cumReturnPct"`
	// CumAmount는 승인한 매수 시그널의 결과 금액 합계(원)입니다.
	// 실제 체결 손익이 기록된 시그널은 그 값을, 아니면 시뮬레이션 수익률×시그널 금액을 씁니다.
	CumAmount     float64 `json:"cumAmount"`
	SellWins      int     `json:"sellWins"` // 매도 판단 후 실제 손익이 플러스였던 건수
	SellAmount    float64 `json:"sellAmount"`
	AvoidedLosses int     `json:"avoidedLosses"`
	MissedWins    int     `json:"missedWins"`
	// 평균 수익률의 95% 신뢰구간 반폭(%p). 표본 2건 미만이면 0.
	AvgReturnCI float64 `json:"avgReturnCI"`
	// 순위·추천에 쓸 만큼 표본이 쌓였는지(승인 후 결과가 나온 신호 backtestMinSample건 이상).
	EnoughSample bool    `json:"enoughSample"`
	sumSq        float64 // 수익률(%) 제곱합
}

// 모델 순위와 추천에 필요한 최소 표본 수. 이보다 적으면 우연과 구분하기 어렵습니다.
const backtestMinSample = 30

type signalModelVote struct {
	Model   string `json:"model"`
	Action  string `json:"action"` // approve | reject | sell | hold | abstain | pending | error
	Reason  string `json:"reason,omitempty"`
	Usage   string `json:"usage,omitempty"`
	Applied bool   `json:"applied,omitempty"`
}

type signalBacktestRow struct {
	ID            string            `json:"id"`
	Date          string            `json:"date"`
	Time          string            `json:"time"`
	Symbol        string            `json:"symbol"`
	Name          string            `json:"name"`
	Side          string            `json:"side"` // BUY | SELL
	SideLabel     string            `json:"sideLabel"`
	Mode          string            `json:"mode,omitempty"`
	SignalPrice   float64           `json:"signalPrice"`
	QtyEst        int64             `json:"qtyEst"`
	QtyAssumed    bool              `json:"qtyAssumed"` // 수량 기록이 없어 1주 기준으로 계산
	Amount        float64           `json:"amount"`     // 시그널 금액 = 시그널가 × 추정 수량
	EntryPrice    float64           `json:"entryPrice,omitempty"`
	FinalDecision string            `json:"finalDecision,omitempty"`
	FinalLabel    string            `json:"finalLabel,omitempty"`
	Detail        string            `json:"detail,omitempty"` // 반영 방식·관리자 승인·관측 변동 등
	Outcome       string            `json:"outcome"`
	ReturnPct     float64           `json:"returnPct"`
	ReturnAmount  float64           `json:"returnAmount"`
	HasOutcome    bool              `json:"hasOutcome"`
	HasResult     bool              `json:"hasResult"` // 실제 체결 손익 기준인지
	BuyVotes      []signalModelVote `json:"buyVotes"`
	SellVotes     []signalModelVote `json:"sellVotes"`
	Votes         []signalModelVote `json:"votes"`
}

type symbolSummaryRow struct {
	Symbol       string  `json:"symbol"`
	Name         string  `json:"name"`
	Signals      int     `json:"signals"`
	BuySignals   int     `json:"buySignals"`
	SellSignals  int     `json:"sellSignals"`
	DecidedCount int     `json:"decidedCount"`
	ResultAmount float64 `json:"resultAmount"`
}

type backtestReport struct {
	GeneratedAt      string              `json:"generatedAt"`
	PrimaryModel     string              `json:"primaryModel"`
	RecommendedModel string              `json:"recommendedModel"`
	TPPct            float64             `json:"tpPct"`
	SLPct            float64             `json:"slPct"`
	SignalsCount     int                 `json:"signalsCount"`
	BuySignalsCount  int                 `json:"buySignalsCount"`
	SellSignalsCount int                 `json:"sellSignalsCount"`
	JudgmentsCount   int                 `json:"judgmentsCount"`
	UsageSummary     string              `json:"usageSummary,omitempty"`
	Models           []modelSimStat      `json:"models"`
	SymbolSummary    []symbolSummaryRow  `json:"symbolSummary"`
	RecentSignals    []signalBacktestRow `json:"recentSignals"`
}

type voteDetail struct {
	Action  string
	Reason  string
	Usage   string
	Applied bool
}

type simSignal struct {
	ID            string
	Date          string
	CreatedAt     int64
	Symbol        string
	Name          string
	Side          string // BUY | SELL
	Mode          string
	SignalPrice   float64
	QtyEst        int64
	EntryPrice    float64
	FinalDecision string
	ResultPnL     float64
	ResultRate    float64
	HasResult     bool
	Used          string
	Human         string
	ObservedAt    int64
	LaterPrice    float64
	Outcome       string
	OutcomeRate   float64
	MaxFavRate    float64
	MaxAdvRate    float64
	HasOutcome    bool
	Votes         map[string]*voteDetail // model -> 판단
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

func finalDecisionLabel(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "approve":
		return "승인"
	case "reject":
		return "거절"
	case "sell":
		return "매도"
	case "hold":
		return "보유"
	case "expired":
		return "만료"
	case "mechanical":
		return "기계적 실행"
	case "":
		return ""
	default:
		return v
	}
}

// setVote는 같은 모델의 판단을 병합합니다. 확정 판단(approve/reject/sell/hold 등)이
// pending/error 기록에 덮이지 않고, 사유·사용량은 비어 있지 않은 쪽을 유지합니다.
func (sig *simSignal) setVote(model, action, reason, usage string, applied bool) {
	model = normalizeModelName(model)
	action = normalizeAction(action)
	if model == "" || action == "" {
		return
	}
	cur, ok := sig.Votes[model]
	if !ok {
		sig.Votes[model] = &voteDetail{Action: action, Reason: reason, Usage: usage, Applied: applied}
		return
	}
	decided := func(a string) bool { return a != "pending" && a != "error" && a != "" }
	if decided(action) || !decided(cur.Action) {
		cur.Action = action
	}
	if reason != "" {
		cur.Reason = reason
	}
	if usage != "" {
		cur.Usage = usage
	}
	cur.Applied = cur.Applied || applied
}

func (s *server) runBacktestSimulation(tpPct, slPct float64) backtestReport {
	cfg := s.store.loadConfig()
	primaryModel := "muse"
	if cfg != nil {
		primaryModel = cfg.settings().PrimaryModel
	}
	if c := s.store.gptSettings(); c.internal() {
		primaryModel = c.Model
	}
	names := s.store.candidateNames()
	// 거래 기록의 종목명도 이름 보완에 사용합니다(구버전 비교 기록 대응).
	for _, tr := range s.store.loadTrades() {
		if tr != nil && tr.Name != "" && names[tr.Symbol] == "" {
			names[tr.Symbol] = tr.Name
		}
	}

	sigMap := map[string]*simSignal{}
	ensureSig := func(id, date, sym, name string, price float64, createdAt int64) *simSignal {
		if sig, ok := sigMap[id]; ok {
			if (sig.Name == "" || sig.Name == sig.Symbol) && name != "" {
				sig.Name = name
			}
			if sig.SignalPrice <= 0 && price > 0 {
				sig.SignalPrice = price
			}
			if sig.Symbol == "" {
				sig.Symbol = sym
			}
			if sig.CreatedAt == 0 && createdAt > 0 {
				sig.CreatedAt = createdAt
			}
			if sig.Date == "" {
				sig.Date = date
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
			Side:        "BUY",
			SignalPrice: price,
			Outcome:     "PENDING",
			Votes:       map[string]*voteDetail{},
		}
		sigMap[id] = sig
		return sig
	}

	// 1) signals.json 로드 (매수·매도/트레일링 시그널 모두 포함)
	for _, sr := range s.store.loadSignals() {
		sig := ensureSig(sr.ID, sr.Date, sr.Symbol, sr.Name, sr.SignalPrice, sr.CreatedAt)
		if sr.Side != "" {
			sig.Side = sr.Side
		}
		sig.Outcome = sr.Outcome
		sig.OutcomeRate = sr.OutcomeRate
		sig.MaxFavRate = sr.MaxFavRate
		sig.MaxAdvRate = sr.MaxAdvRate
		sig.HasOutcome = sr.Outcome != "" && sr.Outcome != "PENDING"
		if sr.QtyEst > 0 {
			sig.QtyEst = sr.QtyEst
		}
		if sr.FinalDecision != "" {
			sig.FinalDecision = sr.FinalDecision
		}
		if sr.HasResult {
			sig.HasResult = true
			sig.ResultPnL = sr.ResultPnL
		}
	}

	// 2) gpt-reviews.json (다중 모델 비교 기록) 통합: 판단·사유·사용량·최종 결정·실제 손익
	var usageSum tokenUsage
	usageMeasured := 0
	addUsage := func(u *tokenUsage) {
		if u == nil {
			return
		}
		usageMeasured++
		usageSum.Input += u.Input
		usageSum.Output += u.Output
		usageSum.Details.Reasoning += u.Details.Reasoning
	}
	for _, c := range s.store.comparisons() {
		date := ""
		if c.Created > 0 {
			date = time.Unix(c.Created, 0).In(kst).Format("2006-01-02")
		}
		name := c.Name
		if name == "" {
			// comparison.label은 "이름 (코드)" 형태라 이름만 분리해 씁니다.
			if lbl := c.label(names); lbl != c.Symbol {
				name = strings.TrimSuffix(lbl, " ("+c.Symbol+")")
			}
		}
		sig := ensureSig(c.ID, date, c.Symbol, name, c.SignalPrice, c.Created)
		if c.Side != "" {
			sig.Side = c.Side
		}
		if c.Mode != "" {
			sig.Mode = c.Mode
		}
		if c.QtyEst > 0 && sig.QtyEst == 0 {
			sig.QtyEst = c.QtyEst
		}
		if c.EntryPrice > 0 {
			sig.EntryPrice = c.EntryPrice
		}
		if c.FinalDecision != "" && sig.FinalDecision == "" {
			sig.FinalDecision = c.FinalDecision
		}
		if c.HasResult && !sig.HasResult {
			sig.HasResult = true
			sig.ResultPnL = c.ResultPnL
			sig.ResultRate = c.ResultRate
		} else if c.ResultRate != 0 && sig.ResultRate == 0 {
			sig.ResultRate = c.ResultRate
		}
		sig.Used = c.Used
		sig.Human = c.Human
		sig.ObservedAt = c.ObservedAt
		sig.LaterPrice = c.LaterPrice
		if !sig.HasOutcome && !sig.HasResult && c.SignalPrice > 0 && c.LaterPrice > 0 {
			rate := (c.LaterPrice - c.SignalPrice) / c.SignalPrice
			sig.OutcomeRate = rate
			sig.MaxFavRate = rate
			sig.MaxAdvRate = rate
			sig.Outcome = "OBS"
			sig.HasOutcome = true
		}
		if c.Muse != "" {
			sig.setVote("muse", c.Muse, c.MuseReason, "", true)
		}
		for _, v := range c.reviews() {
			if v.Model != "" && v.Verdict != "" {
				sig.setVote(v.Model, v.Verdict, v.Reason, v.Usage.label(), false)
			}
			if len(c.Rounds) < 2 {
				addUsage(v.Usage)
			}
		}
		if len(c.Rounds) > 1 {
			for _, round := range c.Rounds {
				for _, v := range round.Votes {
					addUsage(v.Usage)
				}
			}
		}
		if c.Final != nil && c.Final.Verdict != "" {
			mName := c.Final.Model
			if mName == "" {
				mName = c.FinalModel
			}
			if mName != "" {
				// 1차 판단과 구분해 "(최종)"으로 표시합니다.
				sig.setVote(mName+"(최종)", c.Final.Verdict, c.Final.Reason, c.Final.Usage.label(), false)
			}
			addUsage(c.Final.Usage)
		}
	}

	// 3) model_judgments.json 통합 (최신 판정 우선, 매도 판단 sell/hold 포함)
	judgments := reportJudgments(s.store.loadModelJudgments())
	for _, mj := range judgments {
		date := ""
		if mj.ReceivedAt > 0 {
			date = time.Unix(mj.ReceivedAt, 0).In(kst).Format("2006-01-02")
		}
		sig := ensureSig(mj.DecisionID, date, mj.Symbol, "", mj.SignalPrice, mj.ReceivedAt)
		if mj.Side != "" {
			sig.Side = mj.Side
		} else if act := normalizeAction(mj.Action); act == "sell" {
			sig.Side = "SELL"
		}
		if mj.Qty > 0 && sig.QtyEst == 0 {
			sig.QtyEst = mj.Qty
		}
		sig.setVote(mj.Model, mj.Action, mj.Reason, "", mj.Applied)
	}

	// 시그널 결과 평가: 실제 체결 손익이 있으면 그 값을, 없으면 TP/SL 시뮬레이션을 씁니다.
	// 금액 = 시그널 금액(시그널가 × 추정 수량, 수량 기록이 없으면 1주) × 수익률.
	pathCache := map[string]signalPaths{}
	pathsFor := func(day string) signalPaths {
		if p, ok := pathCache[day]; ok {
			return p
		}
		p := s.store.loadPaths(day)
		pathCache[day] = p
		return p
	}
	evalSignal := func(sig *simSignal) (rate float64, label string, has bool, amount float64) {
		qty := sig.QtyEst
		if qty <= 0 {
			qty = 1
		}
		base := sig.SignalPrice * float64(qty)
		if sig.HasResult {
			rate = sig.ResultRate
			if rate == 0 && base > 0 {
				rate = sig.ResultPnL / base
			}
			return rate, "실제손익", true, sig.ResultPnL
		}
		if !sig.HasOutcome {
			return 0, "대기", false, 0
		}
		if sig.Side == "SELL" {
			// 매도 시그널은 익절/손절 시뮬레이션 대상이 아니라 신호 후 가격 변동을 보여줍니다.
			return sig.OutcomeRate, "신호 후 변동", true, base * sig.OutcomeRate
		}
		tp := tpPct / 100.0
		sl := slPct / 100.0
		// 가상 결과에는 왕복 거래 비용(costs.go)을 뺍니다. 실제 체결 손익과 같은 기준으로 비교하기 위해서입니다.
		net := func(rate float64, label string) (float64, string, bool, float64) {
			rate = netOfCosts(rate)
			return rate, label, true, base * rate
		}
		// 신호 이후 가격 경로가 있으면 입력한 기준을 경로에 따라 다시 적용합니다.
		if rate, label, ok := replayExit(pathsFor(sig.Date)[sig.ID], sig.SignalPrice, sig.CreatedAt, tp, sl); ok {
			return net(rate, label)
		}
		// 경로가 없는 과거 신호: 기록된 최대 상승·하락폭으로 근사합니다. 이 값은 기본 기준
		// (+2%/-1.2%)에 처음 닿은 뒤 갱신이 멈추므로, 기준을 바꾸면 부정확할 수 있어 표시합니다.
		switch {
		case sig.MaxFavRate >= tp && sig.MaxAdvRate > sl:
			return net(tp, "익절(근사)")
		case sig.MaxAdvRate <= sl && sig.MaxFavRate < tp:
			return net(sl, "손절(근사)")
		case sig.Outcome == "TP" && sig.MaxFavRate >= tp:
			return net(tp, "익절(근사)")
		case sig.Outcome == "SL" && sig.MaxAdvRate <= sl:
			return net(sl, "손절(근사)")
		}
		label = "장마감(근사)"
		if sig.Outcome == "OBS" {
			label = "추적"
		}
		return net(sig.OutcomeRate, label)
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
	buySignals, sellSignals := 0, 0
	symbolMap := map[string]*symbolSummaryRow{}
	for _, sig := range sigMap {
		allSigs = append(allSigs, sig)
		if sig.Side == "SELL" {
			sellSignals++
		} else {
			buySignals++
		}
		rate, _, hasOut, amount := evalSignal(sig)
		if sig.Symbol != "" {
			row, ok := symbolMap[sig.Symbol]
			if !ok {
				row = &symbolSummaryRow{Symbol: sig.Symbol, Name: sig.Name}
				symbolMap[sig.Symbol] = row
			}
			row.Signals++
			if sig.Side == "SELL" {
				row.SellSignals++
			} else {
				row.BuySignals++
			}
			if hasOut {
				row.DecidedCount++
				// 금액 합계는 매수 신호만 더합니다. 실현손익은 매수·매도 신호 양쪽에 기록되고,
				// 실행되지 않은 매도 신호의 값은 손익이 아니라 신호 후 가격 변동이기 때문입니다.
				if sig.Side != "SELL" {
					row.ResultAmount += amount
				}
			}
		}
		for model, vote := range sig.Votes {
			totalVotes++
			st := getStat(model)
			st.TotalJudgments++
			switch vote.Action {
			case "approve":
				st.ApproveCount++
				if !hasOut {
					st.PendingCount++
					continue
				}
				st.ExecutedTrades++
				st.sumSq += rate * rate * 10000
				st.CumReturnPct += rate * 100
				st.CumAmount += amount
				if rate > 0 {
					st.Wins++
				} else if rate < 0 {
					st.Losses++
				}
			case "reject":
				st.RejectCount++
				if !hasOut {
					st.PendingCount++
					continue
				}
				if rate <= 0 {
					st.AvoidedLosses++
				} else {
					st.MissedWins++
				}
			case "sell":
				st.SellCount++
				if sig.HasResult {
					st.SellAmount += sig.ResultPnL
					if sig.ResultPnL > 0 {
						st.SellWins++
					}
				} else if !hasOut {
					st.PendingCount++
				}
			case "hold":
				if sig.Side == "SELL" {
					st.HoldCount++
				}
				if !hasOut {
					st.PendingCount++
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
		if n := float64(st.ExecutedTrades); n >= 2 {
			variance := (st.sumSq - n*st.AvgReturnPct*st.AvgReturnPct) / (n - 1)
			st.AvgReturnCI = 1.96 * math.Sqrt(math.Max(0, variance)/n)
		}
		st.EnoughSample = st.ExecutedTrades >= backtestMinSample
		decidedAll := st.ExecutedTrades + st.AvoidedLosses + st.MissedWins
		if decidedAll > 0 {
			st.DecisionAccuracy = float64(st.Wins+st.AvoidedLosses) / float64(decidedAll) * 100
		}
		models = append(models, *st)
	}

	sort.Slice(models, func(i, j int) bool {
		// 표본이 충분한 모델을 먼저 두고, 비용을 뺀 신호당 평균 수익률(기대수익)로 순위를 매깁니다.
		// 승률은 손익 크기를 반영하지 못해 순위 기준으로 쓰지 않습니다.
		if models[i].EnoughSample != models[j].EnoughSample {
			return models[i].EnoughSample
		}
		if models[i].ExecutedTrades > 0 != (models[j].ExecutedTrades > 0) {
			return models[i].ExecutedTrades > 0
		}
		if models[i].AvgReturnPct != models[j].AvgReturnPct {
			return models[i].AvgReturnPct > models[j].AvgReturnPct
		}
		if models[i].CumReturnPct != models[j].CumReturnPct {
			return models[i].CumReturnPct > models[j].CumReturnPct
		}
		if models[i].DecisionAccuracy != models[j].DecisionAccuracy {
			return models[i].DecisionAccuracy > models[j].DecisionAccuracy
		}
		return models[i].Model < models[j].Model
	})

	// 추천은 표본이 충분하고 평균 수익률의 신뢰구간 하한이 0보다 클 때만 표시합니다.
	recommended := ""
	if len(models) > 0 && models[0].EnoughSample && models[0].AvgReturnPct-models[0].AvgReturnCI > 0 {
		recommended = models[0].Model
	}

	symbolSummary := make([]symbolSummaryRow, 0, len(symbolMap))
	for _, row := range symbolMap {
		symbolSummary = append(symbolSummary, *row)
	}
	sort.Slice(symbolSummary, func(i, j int) bool {
		if symbolSummary[i].Signals != symbolSummary[j].Signals {
			return symbolSummary[i].Signals > symbolSummary[j].Signals
		}
		if math.Abs(symbolSummary[i].ResultAmount) != math.Abs(symbolSummary[j].ResultAmount) {
			return math.Abs(symbolSummary[i].ResultAmount) > math.Abs(symbolSummary[j].ResultAmount)
		}
		return symbolSummary[i].Symbol < symbolSummary[j].Symbol
	})

	sort.Slice(allSigs, func(i, j int) bool {
		return allSigs[i].CreatedAt > allSigs[j].CreatedAt
	})
	if len(allSigs) > 50 {
		allSigs = allSigs[:50]
	}
	recentRows := make([]signalBacktestRow, 0, len(allSigs))
	for _, sig := range allSigs {
		rate, outLabel, hasOut, amount := evalSignal(sig)
		qty := sig.QtyEst
		qtyAssumed := qty <= 0
		if qtyAssumed {
			qty = 1
		}
		buyVotes := []signalModelVote{}
		sellVotes := []signalModelVote{}
		allVotes := []signalModelVote{}
		for m, v := range sig.Votes {
			vote := signalModelVote{Model: m, Action: v.Action, Reason: v.Reason, Usage: v.Usage, Applied: v.Applied}
			allVotes = append(allVotes, vote)
			if v.Action == "sell" || sig.Side == "SELL" {
				sellVotes = append(sellVotes, vote)
			} else {
				buyVotes = append(buyVotes, vote)
			}
		}
		byModel := func(votes []signalModelVote) {
			sort.Slice(votes, func(i, j int) bool { return votes[i].Model < votes[j].Model })
		}
		byModel(buyVotes)
		byModel(sellVotes)
		byModel(allVotes)
		tStr := "-"
		if sig.CreatedAt > 0 {
			tStr = time.Unix(sig.CreatedAt, 0).In(kst).Format("2006-01-02 15:04")
		}
		sideLabel := "매수"
		if sig.Side == "SELL" {
			sideLabel = "매도"
		}
		detailParts := []string{}
		if sig.Used != "" {
			detailParts = append(detailParts, "반영: "+sig.Used)
		}
		if sig.Human != "" {
			detailParts = append(detailParts, "관리자 "+finalDecisionLabel(sig.Human))
		}
		if sig.ObservedAt > 0 && sig.SignalPrice > 0 && sig.LaterPrice > 0 && sig.CreatedAt > 0 {
			detailParts = append(detailParts, "신호 "+strconv.FormatInt(sig.ObservedAt-sig.CreatedAt, 10)+"초 후 "+
				strconv.FormatFloat((sig.LaterPrice/sig.SignalPrice-1)*100, 'f', 2, 64)+"%")
		}
		recentRows = append(recentRows, signalBacktestRow{
			ID:            sig.ID,
			Date:          sig.Date,
			Time:          tStr,
			Symbol:        sig.Symbol,
			Name:          sig.Name,
			Side:          sig.Side,
			SideLabel:     sideLabel,
			Mode:          sig.Mode,
			SignalPrice:   sig.SignalPrice,
			QtyEst:        qty,
			QtyAssumed:    qtyAssumed,
			Amount:        sig.SignalPrice * float64(qty),
			EntryPrice:    sig.EntryPrice,
			FinalDecision: sig.FinalDecision,
			FinalLabel:    finalDecisionLabel(sig.FinalDecision),
			Detail:        strings.Join(detailParts, " · "),
			Outcome:       outLabel,
			ReturnPct:     rate * 100,
			ReturnAmount:  amount,
			HasOutcome:    hasOut,
			HasResult:     sig.HasResult,
			BuyVotes:      buyVotes,
			SellVotes:     sellVotes,
			Votes:         allVotes,
		})
	}

	usageSummary := ""
	if usageMeasured > 0 {
		usageSummary = "보관 신호 중 사용량 확인 " + strconv.Itoa(usageMeasured) + "건 합계 · " +
			usageSum.label() + " · 연결 테스트 제외"
	}

	return backtestReport{
		GeneratedAt:      time.Now().In(kst).Format("2006-01-02 15:04:05"),
		PrimaryModel:     primaryModel,
		RecommendedModel: recommended,
		TPPct:            tpPct,
		SLPct:            slPct,
		SignalsCount:     len(sigMap),
		BuySignalsCount:  buySignals,
		SellSignalsCount: sellSignals,
		JudgmentsCount:   totalVotes,
		UsageSummary:     usageSummary,
		Models:           models,
		SymbolSummary:    symbolSummary,
		RecentSignals:    recentRows,
	}
}
func (s *server) handleBacktest(w http.ResponseWriter, r *http.Request) {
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

	proxyAuth := false
	if given := r.Header.Get("X-Proxy-Token"); given != "" && cfg.ProxyToken != "" {
		proxyAuth = subtle.ConstantTimeCompare([]byte(cfg.ProxyToken), []byte(given)) == 1
	}

	tpPct := cfg.settings().takeProfitRate() * 100
	slPct := cfg.settings().stopLossRate() * 100
	if v, err := strconv.ParseFloat(r.URL.Query().Get("tp"), 64); err == nil && v > 0 && v <= 20 {
		tpPct = v
	}
	if v, err := strconv.ParseFloat(r.URL.Query().Get("sl"), 64); err == nil && v < 0 && v >= -20 {
		slPct = v
	}

	message := ""
	loginErr := ""
	if r.Method == http.MethodPost {
		r.ParseForm()
		// 로그인 폼(renderTodayLogin)은 이 화면 주소로 제출되므로 여기서 처리합니다.
		if _, attempted, ok := s.tryLogin(w, r, cfg); attempted {
			if ok {
				http.Redirect(w, r, r.URL.Path, http.StatusFound)
				return
			}
			loginErr = "비밀번호가 올바르지 않습니다."
		} else if !loggedIn && !proxyAuth {
			if r.URL.Query().Get("format") == "json" {
				writeError(w, 401, "인증이 필요합니다.")
				return
			}
			loginErr = "로그인이 필요합니다. 다시 로그인해 주세요."
		}
		if loggedIn && !proxyAuth && !s.validCSRF(r, sessionToken) {
			message = "요청이 만료됐습니다. 페이지를 새로고침한 뒤 다시 시도하세요."
		} else if (loggedIn || proxyAuth) && r.PostForm.Has("set_primary") {
			model := normalizeModelName(r.PostForm.Get("primary_model"))
			message = s.store.changePrimary(model, loggedIn && s.validCSRF(r, sessionToken))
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
		w.Write([]byte(renderTodayLogin(cfg.AdminPasswordHash == "", loginErr)))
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
	page := `<!DOCTYPE html>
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
.wrap{max-width:1180px;margin:0 auto;padding:16px 14px 48px}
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
.badge.warn{background:var(--warn-soft);color:var(--warn)}
.badge.idle{background:var(--slate-soft);color:var(--muted)}
.pos{color:var(--pos)}.neg{color:var(--neg)}
.model-cards{display:flex;flex-direction:column;gap:10px}
.model-card{border:1px solid var(--line);border-radius:14px;padding:14px;background:#fafbfd}
.model-top{display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:10px}
.model-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;font-size:12px;color:var(--muted)}
.model-grid strong{display:block;color:var(--text);font-size:13px;margin-top:2px}
.table-wrap{display:none;overflow-x:auto;-webkit-overflow-scrolling:touch}
.scroll-wrap{display:block;overflow-x:auto;-webkit-overflow-scrolling:touch}
table{width:100%;border-collapse:collapse;font-size:13px}
th{text-align:left;font-size:12px;font-weight:700;color:var(--muted);padding:10px 8px;border-bottom:1px solid var(--line);white-space:nowrap}
td{padding:11px 8px;border-bottom:1px solid var(--line-soft);vertical-align:top}
.td-right{text-align:right}
.signal-table{min-width:1080px}
.symbol-table{min-width:640px}
@media(min-width:860px){.model-cards{display:none}.table-wrap{display:block}}
.empty{padding:24px 12px;text-align:center;color:var(--muted);font-size:13px;background:#fafbfd;border:1px dashed var(--line);border-radius:14px}
.vote-list{display:flex;flex-direction:column;gap:8px;min-width:190px}
.vote-item{font-size:12px;line-height:1.45}
.vote-reason{color:var(--muted);margin-top:2px;word-break:break-word}
.vote-usage{color:var(--muted);font-size:11px;margin-top:1px}
.footnote{font-size:12px;color:var(--muted);line-height:1.6;margin:12px 0 0;padding-left:16px}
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
  __MSG__
  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">주모델 지정 및 백테스트 시뮬레이션</h2>
        <div class="card-sub">주모델로 지정된 모델의 승인/거절만 실제 매매에 반영되며, 나머지 모델은 백테스트용으로 기록됩니다.</div>
      </div>
    </div>
    <div style="display:flex;flex-wrap:wrap;gap:16px;justify-content:space-between;align-items:flex-end">
      <form method="get" class="sim-bar">
        <label class="field-sm">익절 시뮬레이션 (%)
          <input type="number" step="0.1" min="0.1" max="20" name="tp" id="tpInput">
        </label>
        <label class="field-sm">손절 시뮬레이션 (%)
          <input type="number" step="0.1" min="-20" max="-0.1" name="sl" id="slInput">
        </label>
        <button class="primary" type="submit">시뮬레이션 실행</button>
      </form>
      <form method="post" class="sim-bar">
        <input type="hidden" name="csrf" value="__CSRF__">
        <label class="field-sm field-md">주모델 직접 지정
          <input type="text" name="primary_model" id="primaryInput" placeholder="예: muse, gpt, luna, terra">
        </label>
        <button class="primary" type="submit" name="set_primary" value="1">주모델 저장</button>
      </form>
    </div>
  </section>

  <section class="card">
    <div class="card-head">
      <h2 class="card-title">모델별 승률 · 금액 합계</h2>
      <span class="card-sub num" id="simMeta"></span>
    </div>
    <div id="modelsContainer"></div>
    <p class="card-sub" id="usageMeta" style="margin-top:10px"></p>
  </section>

  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">종목별 시그널 합계</h2>
        <div class="card-sub">종목별로 매수·매도 시그널 건수와 결과 금액 합계를 정리했습니다. 표는 좌우로 스크롤할 수 있습니다.</div>
      </div>
    </div>
    <div id="symbolContainer"></div>
  </section>

  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">시그널별 모델 판단 · 결과</h2>
        <div class="card-sub">매수·매도(트레일링 포함) 시그널을 종목과 시그널 금액 기준으로 정리했습니다. 모델별 판단과 당시 사유 메시지를 함께 보여줍니다.</div>
      </div>
      <span class="card-sub">최근 50건</span>
    </div>
    <div id="signalsContainer"></div>
    <ul class="footnote">
      <li>시그널 금액 = 시그널가 × 추정 수량입니다. 수량 기록이 없는 구버전 시그널은 1주 기준으로 계산하고 그렇게 표시합니다.</li>
      <li>결과 금액 = 시그널 금액 × 결과 수익률입니다. 실제 체결 손익이 기록된 시그널은 그 값을 그대로 쓰고 "실제손익"으로 표시합니다.</li>
      <li>실제 손익이 없는 매수 시그널은 신호 이후 1분 간격 가격 경로에 위 익절/손절 기준을 적용하고 왕복 거래 비용(약 0.33%: 수수료·거래세·시장가 미끄러짐 가정)을 뺀 값입니다. 경로 기록이 없는 과거 신호는 "(근사)"로 표시하며 기준을 바꾸면 부정확할 수 있습니다. 매도 시그널은 신호 이후 가격 변동 기준입니다.</li>
      <li>모델 순위는 승인한 신호의 비용 반영 평균 수익률 순입니다. 결과가 나온 승인 신호가 30건 미만이면 "표본 부족"으로 표시하고 추천하지 않습니다. ±값은 평균 수익률의 95% 신뢰구간입니다. 실행된 신호는 실제 체결 손익, 나머지는 가상 결과라 완전히 같은 조건의 비교는 아닙니다.</li>
      <li>종목별 결과 금액 합계는 매수 시그널만 더합니다(같은 손익이 매도 시그널에도 기록되어 중복되기 때문).</li>
      <li>모델별 금액 합계는 승인한 매수 시그널 기준이며, 매도 판단 금액 합계는 매도 판단 후 실제 손익이 기록된 건만 더합니다. 같은 거래가 양쪽에 겹칠 수 있습니다.</li>
    </ul>
  </section>
</div>

<script>
const REPORT = __REPORT__;
const CSRF = __CSRF_JS__;
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, m => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m]));
const pnlClass = (n) => Number(n || 0) > 0 ? 'pos' : (Number(n || 0) < 0 ? 'neg' : '');
const fmtNum = (n) => Math.round(Number(n || 0)).toLocaleString('ko-KR');
const fmtSigned = (n) => (Number(n || 0) > 0 ? '+' : '') + fmtNum(n);
const fmtPct = (n) => (Number(n || 0) > 0 ? '+' : '') + Number(n || 0).toFixed(2) + '%';
const actionLabel = (a) => ({approve:'승인', reject:'거절', buy_hold:'매수 보류', sell:'매도', hold:'보유', abstain:'유보', pending:'분석 중', error:'오류'}[a] || a);
const actionClass = (a) => a === 'approve' ? 'pos' : (a === 'reject' || a === 'sell' ? 'sell' : (a === 'hold' ? 'warn' : 'idle'));

document.getElementById('primaryPill').textContent = '주모델: ' + REPORT.primaryModel.toUpperCase();
document.getElementById('primaryInput').value = REPORT.primaryModel;
document.getElementById('tpInput').value = REPORT.tpPct;
document.getElementById('slInput').value = REPORT.slPct;
document.getElementById('subtitle').textContent = '업데이트 ' + REPORT.generatedAt + ' · 익절 ' + fmtPct(REPORT.tpPct) + ' / 손절 ' + fmtPct(REPORT.slPct);
document.getElementById('simMeta').textContent = '시그널 ' + REPORT.signalsCount + '건 (매수 ' + REPORT.buySignalsCount + ' · 매도 ' + REPORT.sellSignalsCount + ') · 판정 ' + REPORT.judgmentsCount + '건';
document.getElementById('usageMeta').textContent = REPORT.usageSummary || '';

function selectForm(model) {
  if(model==='muse'||model.startsWith('external/')) return '<span class="card-sub">참고 모델</span>';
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
      (idx === 0 && m.model === REPORT.recommendedModel ? '<span class="badge pos">기대수익 1위</span>' : '') + (m.enoughSample ? '' : ' <span class="badge idle">표본 부족</span>');
    return '<div class="model-card">' +
      '<div class="model-top"><div><strong>#' + (idx+1) + ' ' + esc(m.model) + '</strong> ' + badges + '</div>' +
      (m.isPrimary ? '' : selectForm(m.model)) + '</div>' +
      '<div class="model-grid">' +
      '<div>진입 승률<strong class="num">' + m.winRate.toFixed(1) + '% (' + m.wins + '승 ' + m.losses + '패)</strong></div>' +
      '<div>판정 정확도<strong class="num">' + m.decisionAccuracy.toFixed(1) + '%</strong></div>' +
      '<div>승인 금액 합계<strong class="num ' + pnlClass(m.cumAmount) + '">' + fmtSigned(m.cumAmount) + '원</strong></div>' +
      '<div>누적 수익률<strong class="num ' + pnlClass(m.cumReturnPct) + '">' + fmtPct(m.cumReturnPct) + '</strong></div>' +
      '<div>승인 / 거절<strong class="num">' + m.approveCount + ' / ' + m.rejectCount + '</strong></div>' +
      '<div>매도 / 보유 판단<strong class="num">' + m.sellCount + ' / ' + m.holdCount + '</strong></div>' +
      '<div>매도 판단 금액 합계<strong class="num ' + pnlClass(m.sellAmount) + '">' + fmtSigned(m.sellAmount) + '원</strong></div>' +
      '<div>손실방어 / 기회손실<strong class="num">' + m.avoidedLosses + ' / ' + m.missedWins + '</strong></div>' +
      '</div></div>';
  }).join('') + '</div>';

  const rows = REPORT.models.map((m, idx) => {
    const badges = (m.isPrimary ? '<span class="badge buy">주모델</span> ' : '') +
      (idx === 0 && m.model === REPORT.recommendedModel ? '<span class="badge pos">추천</span>' : '') + (m.enoughSample ? '' : ' <span class="badge idle">표본 부족</span>');
    return '<tr>' +
      '<td class="num"><strong>#' + (idx+1) + '</strong></td>' +
      '<td><strong>' + esc(m.model) + '</strong> ' + badges + '</td>' +
      '<td class="td-right num"><strong>' + m.winRate.toFixed(1) + '%</strong> (' + m.wins + '/' + (m.wins+m.losses) + ')</td>' +
      '<td class="td-right num">' + m.decisionAccuracy.toFixed(1) + '%</td>' +
      '<td class="td-right num ' + pnlClass(m.cumAmount) + '" style="font-weight:700">' + fmtSigned(m.cumAmount) + '원</td>' +
      '<td class="td-right num ' + pnlClass(m.cumReturnPct) + '">' + fmtPct(m.cumReturnPct) + '</td>' +
      '<td class="td-right num ' + pnlClass(m.avgReturnPct) + '">' + fmtPct(m.avgReturnPct) + ' <span class="card-sub">±' + m.avgReturnCI.toFixed(2) + '%p · ' + m.executedTrades + '건</span></td>' +
      '<td class="td-right num">' + m.approveCount + ' / ' + m.rejectCount + '</td>' +
      '<td class="td-right num">' + m.sellCount + ' / ' + m.holdCount + '</td>' +
      '<td class="td-right num ' + pnlClass(m.sellAmount) + '">' + fmtSigned(m.sellAmount) + '원</td>' +
      '<td class="td-right num">' + m.avoidedLosses + ' / ' + m.missedWins + '</td>' +
      '<td class="td-right">' + (m.isPrimary ? '<span class="card-sub">적용 중</span>' : selectForm(m.model)) + '</td>' +
      '</tr>';
  }).join('');

  const tbl = '<div class="table-wrap"><table><thead><tr>' +
    '<th>순위</th><th>모델</th><th class="td-right">진입 승률</th><th class="td-right">판정 정확도</th>' +
    '<th class="td-right">승인 금액 합계</th><th class="td-right">누적 수익률</th><th class="td-right">평균 수익률</th>' +
    '<th class="td-right">승인/거절</th><th class="td-right">매도/보유</th><th class="td-right">매도 판단 금액</th>' +
    '<th class="td-right">방어/놓침</th><th class="td-right">주모델</th>' +
    '</tr></thead><tbody>' + rows + '</tbody></table></div>';

  document.getElementById('modelsContainer').innerHTML = cards + tbl;
}

if (!REPORT.symbolSummary || !REPORT.symbolSummary.length) {
  document.getElementById('symbolContainer').innerHTML = '<div class="empty">아직 기록된 시그널이 없습니다.</div>';
} else {
  const symRows = REPORT.symbolSummary.map(s =>
    '<tr><td><strong>' + esc(s.name || s.symbol) + '</strong> <span class="card-sub">' + esc(s.symbol) + '</span></td>' +
    '<td class="td-right num">' + s.signals + '건</td>' +
    '<td class="td-right num">' + s.buySignals + ' / ' + s.sellSignals + '</td>' +
    '<td class="td-right num">' + s.decidedCount + '건</td>' +
    '<td class="td-right num ' + pnlClass(s.resultAmount) + '" style="font-weight:700">' + fmtSigned(s.resultAmount) + '원</td></tr>'
  ).join('');
  document.getElementById('symbolContainer').innerHTML =
    '<div class="scroll-wrap" tabindex="0"><table class="symbol-table"><thead><tr>' +
    '<th>종목</th><th class="td-right">시그널</th><th class="td-right">매수 / 매도</th>' +
    '<th class="td-right">결과 확정</th><th class="td-right">결과 금액 합계</th>' +
    '</tr></thead><tbody>' + symRows + '</tbody></table></div>';
}

function voteCell(votes, buy=false) {
  if (!votes || !votes.length) return '<span class="card-sub">-</span>';
  return '<div class="vote-list">' + votes.map(v =>
    '<div class="vote-item"><span class="badge ' + actionClass(v.action) + '">' + esc(v.model) + ': ' + esc(actionLabel(buy && v.action==='hold'?'buy_hold':v.action)) + '</span>' +
    (v.applied ? ' <span class="badge buy">반영</span>' : '') +
    (v.reason ? '<div class="vote-reason">' + esc(v.reason) + '</div>' : '') +
    (v.usage && v.usage !== '토큰 정보 없음' ? '<div class="vote-usage">' + esc(v.usage) + '</div>' : '') +
    '</div>'
  ).join('') + '</div>';
}

if (!REPORT.recentSignals || !REPORT.recentSignals.length) {
  document.getElementById('signalsContainer').innerHTML = '<div class="empty">아직 기록된 시그널이 없습니다.</div>';
} else {
  const sigRows = REPORT.recentSignals.map(s => {
    const sideBadge = '<span class="badge ' + (s.side === 'SELL' ? 'sell' : 'buy') + '">' + esc(s.sideLabel) + '</span>' +
      (s.mode ? '<div class="card-sub" style="margin-top:4px">' + esc(s.mode) + '</div>' : '');
    const amountCell = '<span class="num">' + fmtNum(s.signalPrice) + '원 × ' + s.qtyEst + '주</span>' +
      '<div class="num" style="font-weight:700">= ' + fmtNum(s.amount) + '원</div>' +
      (s.qtyAssumed ? '<div class="card-sub">수량 기록 없음 · 1주 기준</div>' : '') +
      (s.entryPrice ? '<div class="card-sub num">진입가 ' + fmtNum(s.entryPrice) + '원</div>' : '');
    const finalCell = (s.finalLabel ? '<span class="badge idle">' + esc(s.finalLabel) + '</span>' : '<span class="card-sub">-</span>') +
      (s.detail ? '<div class="card-sub" style="margin-top:4px">' + esc(s.detail) + '</div>' : '');
    const resultCell = !s.hasOutcome ? '<span class="badge idle">대기</span>'
      : '<span class="badge ' + (s.returnPct >= 0 ? 'pos' : 'sell') + '">' + esc(s.outcome) + '</span>' +
        '<div class="num ' + pnlClass(s.returnPct) + '" style="font-weight:700;margin-top:4px">' + fmtPct(s.returnPct) + '</div>' +
        '<div class="num ' + pnlClass(s.returnAmount) + '">' + fmtSigned(s.returnAmount) + '원</div>';
    return '<tr>' +
      '<td class="num" style="white-space:nowrap">' + esc(s.time) + '</td>' +
      '<td><strong>' + esc(s.name) + '</strong><div class="card-sub">' + esc(s.symbol) + '</div></td>' +
      '<td>' + sideBadge + '</td>' +
      '<td class="td-right">' + amountCell + '</td>' +
      '<td>' + voteCell(s.buyVotes,true) + '</td>' +
      '<td>' + voteCell(s.sellVotes) + '</td>' +
      '<td>' + finalCell + '</td>' +
      '<td class="td-right">' + resultCell + '</td>' +
      '</tr>';
  }).join('');
  document.getElementById('signalsContainer').innerHTML =
    '<div class="scroll-wrap" tabindex="0"><table class="signal-table"><thead><tr>' +
    '<th>날짜 · 시각</th><th>종목</th><th>구분</th><th class="td-right">시그널 금액</th>' +
    '<th>모델별 매수 판단</th><th>모델별 매도 판단</th><th>최종 결정</th><th class="td-right">결과 수익률 · 금액</th>' +
    '</tr></thead><tbody>' + sigRows + '</tbody></table></div>';
}
</script>
</body>
</html>`
	return strings.NewReplacer(
		"__MSG__", msgHTML,
		"__CSRF_JS__", strconv.Quote(csrf),
		"__CSRF__", h(csrf),
		"__REPORT__", safeJSON,
	).Replace(page)
}
