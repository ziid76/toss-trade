package main

// 설정·상태·후보·판단·로그를 서버 로컬 JSON 파일에 저장합니다.
// 모든 쓰기는 임시 파일 + rename으로 원자적으로 교체하고 권한 600을 적용합니다.
// 토스 키(client_id/client_secret)는 이 서버 밖으로 나가지 않습니다.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	br "toss-aws-server/buyreview"
)

const tossAPIBase = "https://openapi.tossinvest.com"

// 코드에 박힌 하드캡. 관리 화면 설정으로는 줄일 수만 있고 늘릴 수 없습니다.
const (
	hardBudgetCap      = 20000000 // 총 투입 한도 (원, 전 포지션 합산)
	hardMaxTrades      = 20       // 하루 최대 진입 횟수
	maxPositions       = 3        // 동시 보유 종목 수 상한
	hardDailyLossLimit = 1000000  // 하루 손실 한도로 설정할 수 있는 최대값 (원). 기본값은 rules.go
	takeProfitRate     = 0.02     // 익절 기본값 +2% (설정으로 조정, rules.go)
	stopLossRate       = -0.012   // 손절 기본값 -1.2% (설정으로 조정, rules.go)
	entryStart         = "09:15"
	entryEnd           = "14:30"

	decisionWaitSeconds  = 1200 // Muse 판단 대기 최대 20분
	candidatesMaxAgeDays = 4    // 후보 목록 유효 기간(주말 포함)
)

var symbolRe = regexp.MustCompile(`^[0-9A-Z]{6}$`)
var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
var proxyPathRe = regexp.MustCompile(`^/api/v1/[a-zA-Z0-9/_-]+$`)

func defaultUniverse() []string {
	return []string{"005930", "000660", "035420", "035720", "005380", "000270", "105560", "373220"}
}

func universeNames() map[string]string {
	return map[string]string{
		"005930": "삼성전자", "000660": "SK하이닉스", "035420": "NAVER",
		"035720": "카카오", "005380": "현대차", "000270": "기아",
		"105560": "KB금융", "373220": "LG에너지솔루션", "012330": "현대모비스",
	}
}

type TradingSettings struct {
	DisableOpeningExtension bool   `json:"disable_opening_extension,omitempty"`
	BEApply                 bool   `json:"be_apply,omitempty"`
	BEPolicy                string `json:"be_policy,omitempty"`

	AllowSameDayReentry bool `json:"allow_same_day_reentry,omitempty"`
	DisableShadowReview bool `json:"disable_shadow_review,omitempty"`

	PeriodicMinutes *int   `json:"periodic_minutes,omitempty"`
	PeriodicLive    bool   `json:"periodic_live,omitempty"`
	Mode            string `json:"mode"`
	Budget          int64  `json:"budget"`
	MaxTrades       int    `json:"max_trades"`
	DailyLossLimit  int64  `json:"daily_loss_limit"`
	// 종목당 투입 상한(원). 0이면 자동(costs.go positionLimit 참조).
	PerPositionLimit int64    `json:"per_position_limit,omitempty"`
	Universe         []string `json:"universe"`
	RequireMuse      bool     `json:"require_muse"`
	PrimaryModel     string   `json:"primary_model,omitempty"`
	// 매도 방식: full(전량거래, 기본) | partial(부분거래) | trailing(트레일링). sell_mode.go 참조.
	SellMode string `json:"sell_mode,omitempty"`
	// 매도 파라미터(% 단위). 비어 있으면 기본값(부분 익절 1, 트레일링 활성화 2, 추적 폭 1).
	PartialTakeProfitPct  float64 `json:"partial_take_profit_pct,omitempty"`
	TrailingActivationPct float64 `json:"trailing_activation_pct,omitempty"`
	TrailingDropPct       float64 `json:"trailing_drop_pct,omitempty"`
	// 진입 규칙(entry_rules.go). 포인터라 구버전 설정(없음)과 0 설정을 구분합니다.
	StopLossCooldownMin  *int    `json:"stop_loss_cooldown_min,omitempty"`  // 손절 후 쿨다운(분, 기본 60)
	StopLossReentryLimit *int    `json:"stop_loss_reentry_limit,omitempty"` // 손절 후 당일 재진입 허용 횟수(기본 1)
	Avg30DeviationCapPct float64 `json:"avg30_deviation_cap_pct,omitempty"` // 30분 평균 이격 상한(%, 기본 1.0)
	// 손절·익절 기준과 신호 조건(rules.go). 비어 있으면 기본값.
	StopLossPct      float64 `json:"stop_loss_pct,omitempty"`      // 손절선(%, 기본 1.2)
	TakeProfitPct    float64 `json:"take_profit_pct,omitempty"`    // 익절선(%, 기본 2.0)
	StopLossAmount   int64   `json:"stop_loss_amount,omitempty"`   // 종목당 손절 금액(원, 0=사용 안 함)
	MomentumMinPct   float64 `json:"momentum_min_pct,omitempty"`   // 15분 모멘텀 하한(%, 기본 0.3)
	MomentumMaxPct   float64 `json:"momentum_max_pct,omitempty"`   // 15분 모멘텀 상한(%, 기본 3.0)
	ApprovalDriftPct float64 `json:"approval_drift_pct,omitempty"` // 승인 후 허용 가격 이탈(%, 기본 1.5)
	IndexCrashPct    float64 `json:"index_crash_pct,omitempty"`    // 지수 급락 기준(하락 %, 기본 2.0)
	IndexRecoveryPP  float64 `json:"index_recovery_pp,omitempty"`  // 급락 구간 진입 허용 회복폭(%p, 기본 0.3)
	EntryStart       string  `json:"entry_start,omitempty"`        // 신규 신호 시작(HH:MM, 기본 09:15)
	EntryEnd         string  `json:"entry_end,omitempty"`          // 신규 신호 종료(HH:MM, 기본 14:30)
	// 손절 타이밍 보완(protect.go). 포인터는 구버전 설정(없음=기본값)과 0(끄기)을 구분합니다.
	ProfitProtectPct *float64 `json:"profit_protect_pct,omitempty"` // 이 수익률(%)에 닿으면 손절선을 본전으로 올림(기본 1.0, 0=끄기)
	StopAtrMult      float64  `json:"stop_atr_mult,omitempty"`      // 손절 폭 = 1분봉 ATR(14) × 배수(0=끄기, 고정 손절선 사용)
	StopLossMinPct   float64  `json:"stop_loss_min_pct,omitempty"`  // ATR 손절의 최소 폭(%, 기본 0.8). 최대 폭은 손절선(%)
	MinRelVolume     *float64 `json:"min_rel_volume,omitempty"`     // 진입 직전 5분 상대 거래량 하한(배, 기본 1.0, 0=끄기)
	// 진입 신호 필터와 판단 생략(entry_filters.go).
	MinAtrPct         *float64 `json:"min_atr_pct,omitempty"`         // 신호 종목의 1분봉 ATR(14) 하한(%, 기본 0.5, 0=끄기)
	AllowFailedSignal bool     `json:"allow_failed_signal,omitempty"` // 오늘 가상 손절로 끝난 신호가 있던 종목의 재신호 허용(기본 차단)
	SkipBuyReview     bool     `json:"skip_buy_review,omitempty"`     // 매수 신호를 모델 판단 없이 바로 주문(매도 검토는 유지)
	// 하락 중 반등 신호 허용(기본 차단). 차단하면 30분 전보다 낮거나 분봉 15·30분 변화가 음수인 종목에는 신호를 내지 않습니다.
	AllowReversalSignal bool `json:"allow_reversal_signal,omitempty"`
	// 트레일링 보유 중 추가 상승 재검토 간격(%p). 직전 검토 때 수익률보다 이만큼 더 오르면 익절 검토를 다시 엽니다(기본 2, 0=끄기).
	TrailingRecheckPct *float64 `json:"trailing_recheck_pct,omitempty"`
	// 트레일링 익절 검토에서 매도 판단이 나오면 이 비율(%)만 팔고 나머지는 모델 검토 없이
	// 넓힌 기준선(TrailingRestDropPct)으로 기계적 트레일링을 이어갑니다(기본 50, 0=전량 매도).
	TrailingPartialPct  *float64 `json:"trailing_partial_pct,omitempty"`
	TrailingRestDropPct float64  `json:"trailing_rest_drop_pct,omitempty"` // 잔여분 추적 폭(%, 기본 1.5)
	// 트레일링 활성화선에 닿으면 모델 판단 없이 TrailingPartialPct만큼 바로 팔고 나머지는 잔여분 기준선으로 따라갑니다(기본 끔).
	TrailingAutoSplit bool `json:"trailing_auto_split,omitempty"`
}

func defaultTrading() TradingSettings {
	return TradingSettings{
		Mode:           "off",
		Budget:         hardBudgetCap,
		MaxTrades:      hardMaxTrades,
		DailyLossLimit: defaultDailyLossLimit,
		Universe:       defaultUniverse(),
		RequireMuse:    true, // 기본은 주모델 판단 대기 ON
		PrimaryModel:   "muse",
		SellMode:       sellModeFull, // 기본은 기존 전량거래

		PartialTakeProfitPct:  defaultPartialTakeProfitPct,
		TrailingActivationPct: defaultTrailingActivationPct,
		TrailingDropPct:       defaultTrailingDropPct,
		StopLossCooldownMin:   intPtr(defaultStopLossCooldownMin),
		StopLossReentryLimit:  intPtr(defaultStopLossReentryLimit),
		Avg30DeviationCapPct:  defaultAvg30DeviationCapPct,
	}
}

// 설정값을 하드캡 안으로 정규화합니다.
func normalizeTrading(t TradingSettings) TradingSettings {
	if t.BEPolicy != "30" && t.BEPolicy != "50" {
		t.BEPolicy = "entry"
	}
	if t.Mode != "off" && t.Mode != "paper" && t.Mode != "live" {
		t.Mode = "off"
	}
	if t.Budget < 0 {
		t.Budget = 0
	}
	if t.Budget > hardBudgetCap {
		t.Budget = hardBudgetCap
	}
	if t.MaxTrades < 0 {
		t.MaxTrades = 0
	}
	if t.MaxTrades > hardMaxTrades {
		t.MaxTrades = hardMaxTrades
	}
	if t.DailyLossLimit < 0 {
		t.DailyLossLimit = 0
	}
	if t.DailyLossLimit > hardDailyLossLimit {
		t.DailyLossLimit = hardDailyLossLimit
	}
	if t.PerPositionLimit < 0 {
		t.PerPositionLimit = 0
	}
	if t.PerPositionLimit > t.Budget {
		t.PerPositionLimit = t.Budget
	}
	seen := map[string]bool{}
	clean := []string{}
	for _, s := range t.Universe {
		s = strings.ToUpper(strings.TrimSpace(s))
		if symbolRe.MatchString(s) && !seen[s] {
			seen[s] = true
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		clean = defaultUniverse()
	}
	t.Universe = clean
	t.PrimaryModel = normalizeModelName(t.PrimaryModel)
	t.SellMode = normalizeSellMode(t.SellMode)
	t.PartialTakeProfitPct = normalizeSellPct(t.PartialTakeProfitPct, defaultPartialTakeProfitPct, 0.1, 5)
	t.TrailingActivationPct = normalizeSellPct(t.TrailingActivationPct, defaultTrailingActivationPct, 0.5, 10)
	t.TrailingDropPct = normalizeSellPct(t.TrailingDropPct, defaultTrailingDropPct, 0.1, 5)
	t.StopLossCooldownMin = normalizeEntryInt(t.StopLossCooldownMin, defaultStopLossCooldownMin, 0, 480)
	t.StopLossReentryLimit = normalizeEntryInt(t.StopLossReentryLimit, defaultStopLossReentryLimit, 0, 10)
	t.Avg30DeviationCapPct = normalizeSellPct(t.Avg30DeviationCapPct, defaultAvg30DeviationCapPct, 0.1, 10)
	return normalizeRules(t)
}

func normalizeModelName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "muse"
	}
	return truncateRunes(s, 32)
}

type Config struct {
	AdminPasswordHash string `json:"admin_password_hash"`
	ProxyToken        string `json:"proxy_token"`
	// 명령 전용 토큰(선택). 설정하면 후보 전송·판단 명령·엔진 실행은 이 토큰만 받고,
	// 프록시 토큰은 조회(시세 중계·상태·대시보드)에만 쓰입니다.
	CommandToken string `json:"command_token,omitempty"`
	// 분석 토큰(선택). 외부 LLM·분석 도구가 조회 API와 MCP(llm_api.go)를 읽을 때만 쓰는 읽기 전용 토큰입니다.
	AnalysisToken string          `json:"analysis_token,omitempty"`
	ClientID      string          `json:"client_id"`
	ClientSecret  string          `json:"client_secret"`
	Trading       TradingSettings `json:"trading"`
	TradingSet    bool            `json:"trading_set"`
}

// 설정을 읽지 못하면 기본값을 돌려줍니다(규칙 기준값 조회용).
func (s *store) tradingSettings() TradingSettings {
	if cfg := s.loadConfig(); cfg != nil {
		return cfg.settings()
	}
	return defaultTrading()
}

func (c *Config) settings() TradingSettings {
	if !c.TradingSet {
		return defaultTrading()
	}
	return normalizeTrading(c.Trading)
}

type Position struct {
	BEUsed bool     `json:"be_used,omitempty"`
	BEHold *beTrial `json:"be_hold,omitempty"`

	LastPeriodicAt int64   `json:"last_periodic_at,omitempty"`
	PeriodicSell   int64   `json:"periodic_sell,omitempty"` // 정기 검토의 첫 매도 판정 시각. 재확인에서도 매도일 때만 주문합니다
	Symbol         string  `json:"symbol"`
	Qty            int64   `json:"qty"`
	EntryPrice     float64 `json:"entry_price"`
	EntryTime      int64   `json:"entry_time"`
	Date           string  `json:"date"`
	Mode           string  `json:"mode"`
	BuyOrderID     string  `json:"buy_order_id,omitempty"`
	BuyFee         float64 `json:"buy_fee,omitempty"` // 매수 수수료 중 아직 손익에 반영하지 않은 금액
	// 매도 방식용 상태(sell_mode.go). 구버전 상태 파일에는 없어도 됩니다.
	HighPrice      float64 `json:"high_price,omitempty"`      // 진입 후 최고가(트레일링 기준)
	PartialSold    bool    `json:"partial_sold,omitempty"`    // 부분 익절 완료 여부
	PartialSkipped bool    `json:"partial_skipped,omitempty"` // 1주 보유로 부분 매도 불가 안내를 남겼는지
	StopPrice      float64 `json:"stop_price,omitempty"`      // 조정된 손절선(부분 매도 후 본전)
	TrailingActive bool    `json:"trailing_active,omitempty"` // 트레일링 활성화 여부
	// 활성화 시점 익절 검토를 마쳤는지. 구버전 상태 파일에는 없어서,
	// 이미 활성화된 포지션도 재배포 후 첫 틱에 검토 신호가 한 번 발생합니다.
	TrailingReviewDone bool    `json:"trailing_review_done,omitempty"`
	SignalID           string  `json:"signal_id,omitempty"`       // 진입을 만든 매수 시그널 ID(성과 연결용)
	SellHoldUntil      int64   `json:"sell_hold_until,omitempty"` // Muse 보유 판단 후 매도 재신호 억제 기한
	SellHoldHigh       float64 `json:"sell_hold_high,omitempty"`  // 보유 판단 시점 최고가(새 고점 시 재신호)
	StopPct            float64 `json:"stop_pct,omitempty"`        // 진입 때 변동성(ATR)으로 정한 손절 폭(%). 0이면 설정의 손절선
	Protected          bool    `json:"protected,omitempty"`       // 수익 보호로 손절선을 본전으로 올렸는지
	ReviewRate         float64 `json:"review_rate,omitempty"`     // 마지막 트레일링 익절 검토를 연 시점의 수익률(비율)
	ReviewCount        int     `json:"review_count,omitempty"`    // 추가 상승 재검토 횟수
	ReviewWait         int64   `json:"review_wait,omitempty"`     // 지표가 현재가보다 늦어 익절 검토를 미루기 시작한 시각
}

// PendingSell은 매도 신호(트레일링·익절 등)에 대한 GPT 1차 판단과
// Muse(주모델) 검토를 기다리는 상태입니다. 손절·강제 청산은 이 대기를 거치지 않습니다.
type PendingSell struct {
	Indicators *Indicators `json:"indicators,omitempty"`
	ID         string      `json:"id"`
	Symbol     string      `json:"symbol"`
	Name       string      `json:"name"`
	Price      float64     `json:"price"`       // 매도 신호 가격
	EntryPrice float64     `json:"entry_price"` // 진입가
	HighPrice  float64     `json:"high_price"`  // 진입 후 최고가
	Qty        int64       `json:"qty"`         // 매도 예정 수량
	Reason     string      `json:"reason"`      // 트레일링 매도 | 익절 | 부분 익절
	Detail     string      `json:"detail,omitempty"`
	Mode       string      `json:"mode"`
	CreatedAt  int64       `json:"created_at"`
	ExpiresAt  int64       `json:"expires_at"`            // 기한 내 Muse 검토가 없으면 기계적으로 매도
	MuseAction string      `json:"muse_action,omitempty"` // sell | hold
	MuseReason string      `json:"muse_reason,omitempty"`
}

type PendingOrder struct {
	SignalID      string  `json:"signal_id,omitempty"`
	OrderID       string  `json:"order_id"`
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side"`
	Qty           int64   `json:"qty"`
	Mode          string  `json:"mode"`
	PlacedAt      int64   `json:"placed_at"`
	Reason        string  `json:"reason"`
	RefPrice      float64 `json:"ref_price"`
	ClientOrderID string  `json:"client_order_id"`
	LookupFails   int     `json:"lookup_fails,omitempty"` // 주문 상태 조회 연속 실패 횟수
}

// orderSlot은 아직 정리되지 않은 주문 한 건입니다(Pending 또는 Unknown 중 하나).
// 다른 종목의 기계적 청산 주문을 내야 할 때 기존 미해결 주문을 여기로 옮겨 둡니다.
type orderSlot struct {
	Pending *PendingOrder `json:"pending,omitempty"`
	Unknown *UnknownOrder `json:"unknown,omitempty"`
}

func (o *orderSlot) symbol() string {
	if o.Pending != nil {
		return o.Pending.Symbol
	}
	if o.Unknown != nil {
		return o.Unknown.Symbol
	}
	return ""
}

type UnknownOrder struct {
	SignalID      string  `json:"signal_id,omitempty"`
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side"`
	Qty           int64   `json:"qty"`
	PlacedAt      int64   `json:"placed_at"`
	Reason        string  `json:"reason"`
	RefPrice      float64 `json:"ref_price"`
	ClientOrderID string  `json:"client_order_id"`
}

type PendingDecision struct {
	OpeningExtension bool `json:"opening_extension,omitempty"`
	roleTask         string
	trendData        string
	V2               bool        `json:"entry_v2,omitempty"`
	ConsentOnly      bool        `json:"consent_only,omitempty"`
	RetryDue         int64       `json:"retry_due,omitempty"`
	RetryDelay       string      `json:"retry_delay,omitempty"`
	RetryAttempt     int64       `json:"retry_attempt,omitempty"`
	Round            int         `json:"round,omitempty"`
	ReviewContext    string      `json:"-"`
	FinalRound       bool        `json:"-"`
	MuseAction       string      `json:"muse_action,omitempty"`
	MuseActionAt     int64       `json:"muse_action_at,omitempty"`
	MuseHoldCount    int         `json:"muse_hold_count,omitempty"`
	Indicators       *Indicators `json:"indicators,omitempty"`
	TwoStage         bool        `json:"two_stage,omitempty"`
	ReviewRevision   string      `json:"review_revision,omitempty"`
	Market           string      `json:"market,omitempty"`
	IndexChangeRate  float64     `json:"index_change_rate"`
	IndexRecoveryPP  float64     `json:"index_recovery_pp"`
	IndexTrend15m    *float64    `json:"index_trend_15m,omitempty"`
	IndexFetchedAt   int64       `json:"index_fetched_at,omitempty"`
	ID               string      `json:"id"`
	Symbol           string      `json:"symbol"`
	Name             string      `json:"name"`
	Price            float64     `json:"price"`
	Momentum         float64     `json:"momentum"`
	Avg30            float64     `json:"avg30"`
	Avg30Deviation   float64     `json:"avg30_deviation,omitempty"` // 30분 평균 대비 이격(비율, 0.01=+1%)
	QtyEst           int64       `json:"qty_est"`
	Mode             string      `json:"mode"`
	CreatedAt        int64       `json:"created_at"`
	ExpiresAt        int64       `json:"expires_at"`
}

type ApprovedDecision struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// 지수 회복 재신호 감시. 급락 구간에서 거절/억제된 종목을 표시해 두고,
// 지수 회복 방향이 확인되면 쿨다운을 풀어 신호를 다시 만들 수 있게 합니다.
type IndexWatch struct {
	Market   string `json:"market"`             // KOSPI | KOSDAQ
	Active   bool   `json:"active"`             // 회복 확인 대기 중인지
	Since    int64  `json:"since"`              // 감시 표시 시각(unix)
	Releases int    `json:"releases,omitempty"` // 오늘 쿨다운을 풀어준 횟수
}

type State struct {
	FirstBuy        map[string]br.Point     `json:"first_buy,omitempty"`
	BuyRetry        map[string]buyRetry     `json:"buy_retry,omitempty"`
	Entered         map[string]bool         `json:"entered_today,omitempty"`
	IndexQuotes     map[string]*IndexQuote  `json:"index_quotes,omitempty"`
	IndexFailStreak int                     `json:"index_fail_streak,omitempty"`
	IndexWatch      map[string]*IndexWatch  `json:"index_watch,omitempty"`
	Date            string                  `json:"date"`
	Snapshots       map[string][][2]float64 `json:"snapshots"`
	// Positions가 실제 보유 목록입니다(최대 maxPositions종목).
	Positions []*Position `json:"positions"`
	// Position은 구버전 단일 포지션 상태 파일 호환용입니다.
	// 읽을 때 Positions로 마이그레이션하고, 저장할 때는 첫 포지션을 복사해 둡니다.
	Position      *Position          `json:"position"`
	Pending       *PendingOrder      `json:"pending"`
	Unknown       *UnknownOrder      `json:"unknown"`
	Parked        []*orderSlot       `json:"parked_orders,omitempty"` // 다른 종목 청산을 위해 옮겨 둔 미해결 주문
	TradesToday   int                `json:"trades_today"`
	RealizedToday float64            `json:"realized_today"`
	ForceClose    bool               `json:"force_close"`
	Cooldown      map[string]int64   `json:"cooldown"`
	StopLossCount map[string]int     `json:"stop_loss_count,omitempty"` // 오늘 종목별 손절 청산 횟수(날짜 바뀌면 리셋)
	StopPlan      map[string]float64 `json:"stop_plan,omitempty"`       // 승인 시점에 정한 종목별 손절 폭(%). 체결되면 포지션으로 옮깁니다
	DayHigh       map[string]float64 `json:"day_high,omitempty"`        // 오늘 장중 관측 최고가(후보 관측 기록용, 날짜 바뀌면 리셋)
	AccountSeq    string             `json:"account_seq"`
	LastRun       int64              `json:"last_run"`

	ExcludedHoldings []string `json:"excluded_holdings,omitempty"` // 마지막 실계좌 매수 후보 검사에서 제외된 종목

	LastBlock       string             `json:"last_block"`
	HaltedDate      string             `json:"halted_date"`
	AlertedDate     string             `json:"alerted_date"`
	PendingDecision *PendingDecision   `json:"pending_decision"`
	Rechecks        []*PendingDecision `json:"rechecks,omitempty"`
	OtherSells      []*PendingSell     `json:"other_sells,omitempty"`
	PendingSell     *PendingSell       `json:"pending_sell,omitempty"`
	Approved        *ApprovedDecision  `json:"approved_decision"`
	LastDecisionID  string             `json:"last_decision_id"`
	LastTickResult  string             `json:"last_tick_result,omitempty"`
	LastSignalAt    int64              `json:"last_signal_at,omitempty"`
	LastSignalSym   string             `json:"last_signal_symbol,omitempty"`
	LastSignalMsg   string             `json:"last_signal_msg,omitempty"`
}

func newState() *State {
	return &State{
		Snapshots: map[string][][2]float64{},
		Cooldown:  map[string]int64{},
	}
}

// 실행 중에는 Positions만 사용합니다. 마지막 매도 후 호환용 복사본을 복원하지 않습니다.
func (st *State) positions() []*Position {
	return st.Positions
}

func (st *State) syncLegacyPosition() {
	st.Position = nil
	if len(st.Positions) > 0 {
		st.Position = st.Positions[0]
	}
}

func (st *State) findPosition(symbol string) *Position {
	for _, p := range st.positions() {
		if p.Symbol == symbol {
			return p
		}
	}
	return nil
}

func (st *State) removePosition(symbol string) {
	st.focusSell(symbol)
	st.PendingSell = nil
	st.restoreSell()
	kept := st.positions()[:0]
	for _, p := range st.positions() {
		if p.Symbol != symbol {
			kept = append(kept, p)
		}
	}
	st.Positions = kept
	st.syncLegacyPosition()
}

// 전 포지션 투입액 합계 (진입가 × 수량). 총 한도 판정의 기준입니다.
func (st *State) investedAmount() float64 {
	total := 0.0
	for _, p := range st.positions() {
		total += p.EntryPrice * float64(p.Qty)
	}
	return total
}

type Candidate struct {
	Market string `json:"market,omitempty"`
	Symbol string `json:"symbol"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type CandidatesData struct {
	Date       string      `json:"date"`
	Candidates []Candidate `json:"candidates"`
	ReceivedAt int64       `json:"received_at"`
}

type DecisionData struct {
	DecisionID string `json:"decisionId"`
	Action     string `json:"action"`
	Reason     string `json:"reason"`
	Model      string `json:"model,omitempty"`
	ReceivedAt int64  `json:"received_at"`
	Scope      string `json:"scope,omitempty"` // "all": 전 포지션 청산 명령
}

// SignalRecord는 매수/매도 신호 발생 시점과 이후 실제 가격 추적 결과를 저장합니다.
type SignalRecord struct {
	DecisionAt int64    `json:"decision_at,omitempty"`
	BE         *beTrial `json:"breakeven,omitempty"`

	OrderStatus    string      `json:"order_status,omitempty"`
	Origin         string      `json:"origin,omitempty"`
	Follow         *followUp   `json:"follow,omitempty"`
	Reason         string      `json:"reason,omitempty"`
	Indicators     *Indicators `json:"indicators,omitempty"`
	EntryID        string      `json:"entry_id,omitempty"`
	Mode           string      `json:"mode,omitempty"`
	ID             string      `json:"id"`
	Date           string      `json:"date"`
	Symbol         string      `json:"symbol"`
	Name           string      `json:"name"`
	Side           string      `json:"side"` // "BUY" | "SELL"
	SignalPrice    float64     `json:"signal_price"`
	Momentum       float64     `json:"momentum,omitempty"`
	Avg30          float64     `json:"avg30,omitempty"`
	Avg30Deviation float64     `json:"avg30_deviation,omitempty"`
	CreatedAt      int64       `json:"created_at"`
	Outcome        string      `json:"outcome"` // "PENDING" | "TP" | "SL" | "EOD"
	OutcomePrice   float64     `json:"outcome_price,omitempty"`
	OutcomeTime    int64       `json:"outcome_time,omitempty"`
	OutcomeRate    float64     `json:"outcome_rate,omitempty"`
	MaxFavRate     float64     `json:"max_fav_rate,omitempty"`
	MaxAdvRate     float64     `json:"max_adv_rate,omitempty"`
	QtyEst         int64       `json:"qty_est,omitempty"`        // 시그널 기준 추정 수량(금액 환산용)
	FinalDecision  string      `json:"final_decision,omitempty"` // approve | reject | sell | hold | expired | mechanical | filtered
	ResultPnL      float64     `json:"result_pnl,omitempty"`     // 실제 체결 기준 실현손익(원)
	HasResult      bool        `json:"has_result,omitempty"`
	// 강화 조건 모의 판정(signal_quality.go). 진입에는 쓰지 않고 기록만 합니다.
	Strict     string `json:"strict,omitempty"` // pass | fail | unknown
	StrictNote string `json:"strict_note,omitempty"`
}

// ModelJudgment는 각 AI 모델(muse, gpt, luna, terra 등)이 특정 신호에 대해 내린 판정 기록입니다.
type ModelJudgment struct {
	Indicators  *Indicators `json:"indicators,omitempty"`
	ID          string      `json:"id"`
	DecisionID  string      `json:"decisionId"`
	Model       string      `json:"model"`
	Action      string      `json:"action"` // "approve" | "reject" | "hold" | "sell"
	Reason      string      `json:"reason,omitempty"`
	Symbol      string      `json:"symbol,omitempty"`
	Applied     bool        `json:"applied"`
	ReceivedAt  int64       `json:"received_at"`
	Side        string      `json:"side,omitempty"`         // BUY | SELL
	SignalPrice float64     `json:"signal_price,omitempty"` // 판단 시점 시그널 금액
	Qty         int64       `json:"qty,omitempty"`
}

// TradeRecord는 매수부터 매도(또는 보유 중)까지의 개별 거래 이력입니다.
type TradeRecord struct {
	Shadow *shadowReview `json:"shadow_review,omitempty"`

	Origin     string    `json:"origin,omitempty"`
	Follow     *followUp `json:"follow,omitempty"`
	StopSim    *stopSim  `json:"stop_sim,omitempty"` // 손절 뒤 분할 손절·반등 재매수 가상 기록(stop_sim.go)
	EntryID    string    `json:"entry_id,omitempty"`
	MFE        float64   `json:"mfe"`
	MAE        float64   `json:"mae"`
	Tracked    bool      `json:"tracked,omitempty"`
	ID         string    `json:"id"`
	Date       string    `json:"date"`
	Symbol     string    `json:"symbol"`
	Name       string    `json:"name"`
	Mode       string    `json:"mode"`
	Qty        int64     `json:"qty"`
	BuyPrice   float64   `json:"buy_price"`
	BuyTime    int64     `json:"buy_time"`
	BuyOrderID string    `json:"buy_order_id,omitempty"`
	Status     string    `json:"status"` // "OPEN" | "CLOSED"
	SellPrice  float64   `json:"sell_price,omitempty"`
	SellTime   int64     `json:"sell_time,omitempty"`
	SellReason string    `json:"sell_reason,omitempty"`
	Commission float64   `json:"commission,omitempty"`
	Tax        float64   `json:"tax,omitempty"`
	PnL        float64   `json:"pnl,omitempty"`
	ReturnRate float64   `json:"return_rate,omitempty"`
}

type tokenCache struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
}

// store는 데이터 파일 접근을 직렬화합니다.
type store struct {
	journalOnce  sync.Once
	journal      br.Journal
	shadowSlot   chan struct{}
	screenQuotes dashboardQuotes
	quant        sync.Map
	dir          string
	mu           sync.Mutex
}

func newStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &store{dir: dir}, nil
}

func (s *store) path(name string) string { return filepath.Join(s.dir, name) }

// 읽기에 실패했을 때 빈 값으로 덮어쓰면 안 되는 파일입니다.
// 파일이 없는 것은 최초 실행이라 정상이고, 그 외 실패(I/O 오류·손상)는
// 다음 읽기가 성공할 때까지 해당 파일 쓰기를 막습니다.
var protectedFiles = map[string]bool{
	"state.json": true, "config.json": true, "gpt.json": true,
	"trades.json": true, "signals.json": true, "model_judgments.json": true,
}

// 마지막 읽기가 실패한 보호 파일. 경로 -> 오류 문자열
var unreadable sync.Map

// 원자적 쓰기: 같은 폴더의 고유한 임시 파일에 쓰고 fsync 후 rename. 권한 600.
func writeJSONAtomic(path string, v interface{}) error {
	if msg, bad := unreadable.Load(path); bad {
		return fmt.Errorf("읽기에 실패한 %s 파일은 덮어쓰지 않습니다: %v", filepath.Base(path), msg)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// rename이 전원 장애 뒤에도 남도록 폴더도 동기화합니다(지원하지 않는 OS는 무시).
	if d, derr := os.Open(filepath.Dir(path)); derr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

func readJSON(path string, v interface{}) bool {
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		unreadable.Delete(path)
		return err == nil
	}
	if protectedFiles[filepath.Base(path)] {
		if _, seen := unreadable.Swap(path, err.Error()); !seen {
			log.Printf("경고: %s 읽기 실패 - 다시 읽힐 때까지 이 파일을 덮어쓰지 않습니다: %v", path, err)
		}
	}
	return false
}

// 보호 파일의 마지막 읽기가 실패했으면 그 사유를 반환합니다. 정상이면 "".
func (s *store) readFailure(name string) string {
	if msg, bad := unreadable.Load(s.path(name)); bad {
		return fmt.Sprint(msg)
	}
	return ""
}

func (s *store) loadConfig() *Config {
	var cfg Config
	if !readJSON(s.path("config.json"), &cfg) {
		return nil
	}
	return &cfg
}

func (s *store) saveConfig(cfg *Config) error {
	return writeJSONAtomic(s.path("config.json"), cfg)
}

func (s *store) loadState() *State {
	st := newState()
	readJSON(s.path("state.json"), st)
	if st.Snapshots == nil {
		st.Snapshots = map[string][][2]float64{}
	}
	if st.Cooldown == nil {
		st.Cooldown = map[string]int64{}
	}
	// 명시적인 빈 목록은 전량 청산 상태입니다. 구버전 데이터는 로드 시에만 변환합니다.
	if st.Positions == nil && st.Position != nil {
		st.Positions = []*Position{st.Position}
	}
	st.syncLegacyPosition()
	return st
}

func (s *store) saveState(st *State) error {
	// 구버전 바이너리로 롤백해도 첫 포지션은 보이도록 position에 복사해 둡니다.
	st.syncLegacyPosition()
	return writeJSONAtomic(s.path("state.json"), st)
}

func (s *store) loadCandidates() *CandidatesData {
	var c CandidatesData
	if !readJSON(s.path("candidates.json"), &c) || len(c.Candidates) == 0 {
		return nil
	}
	return &c
}

func (s *store) saveCandidates(c *CandidatesData) error {
	return writeJSONAtomic(s.path("candidates.json"), c)
}

func (s *store) loadDecision() *DecisionData {
	var d DecisionData
	if !readJSON(s.path("decision.json"), &d) || d.Action == "" {
		return nil
	}
	return &d
}

func (s *store) saveDecision(d *DecisionData) error {
	return writeJSONAtomic(s.path("decision.json"), d)
}

func (s *store) clearDecision() { os.Remove(s.path("decision.json")) }

func (s *store) loadToken() *tokenCache {
	var t tokenCache
	if !readJSON(s.path("token.json"), &t) || t.AccessToken == "" {
		return nil
	}
	return &t
}

func (s *store) saveToken(t *tokenCache) {
	writeJSONAtomic(s.path("token.json"), t)
}

func (s *store) clearToken() { os.Remove(s.path("token.json")) }

func (s *store) loadTrades() []*TradeRecord {
	var list []*TradeRecord
	if !readJSON(s.path("trades.json"), &list) || list == nil {
		return []*TradeRecord{}
	}
	return list
}

func (s *store) saveTrades(list []*TradeRecord) error {
	if len(list) > 2000 {
		list = list[len(list)-2000:]
	}
	return writeJSONAtomic(s.path("trades.json"), list)
}

func (s *store) loadSignals() []*SignalRecord {
	var list []*SignalRecord
	if !readJSON(s.path("signals.json"), &list) || list == nil {
		return []*SignalRecord{}
	}
	return list
}

func (s *store) saveSignals(list []*SignalRecord) error {
	if len(list) > 2000 {
		list = list[len(list)-2000:]
	}
	return writeJSONAtomic(s.path("signals.json"), list)
}

func (s *store) loadModelJudgments() []*ModelJudgment {
	var list []*ModelJudgment
	if !readJSON(s.path("model_judgments.json"), &list) || list == nil {
		return []*ModelJudgment{}
	}
	return list
}

func (s *store) saveModelJudgments(list []*ModelJudgment) error {
	if len(list) > 5000 {
		list = list[len(list)-5000:]
	}
	return writeJSONAtomic(s.path("model_judgments.json"), list)
}

// 후보 목록이 오늘 사용할 수 있는 상태인지. 날짜가 너무 오래됐으면 후보 없음으로 취급합니다.
func candidatesActive(c *CandidatesData, today string) bool {
	if c == nil || c.Date == "" {
		return false
	}
	d, err1 := time.ParseInLocation("2006-01-02", c.Date, kst)
	t, err2 := time.ParseInLocation("2006-01-02", today, kst)
	if err1 != nil || err2 != nil {
		return false
	}
	ageDays := t.Sub(d).Hours() / 24
	return ageDays <= candidatesMaxAgeDays && ageDays >= -candidatesMaxAgeDays
}

// 독립 GPT 후보와 병합하기 전의 Muse 목록입니다.
// 후보가 없거나 만료됐으면 빈 목록을 반환해 진입하지 않습니다(고정 기본 후보군 폴백 없음).
func (s *store) museUniverse(today string) []string {
	cand := s.loadCandidates()
	if candidatesActive(cand, today) {
		seen := map[string]bool{}
		symbols := []string{}
		for _, c := range cand.Candidates {
			if symbolRe.MatchString(c.Symbol) && !seen[c.Symbol] {
				seen[c.Symbol] = true
				symbols = append(symbols, c.Symbol)
			}
		}
		if len(symbols) > 0 {
			return symbols
		}
	}
	return []string{}
}

func (s *store) candidateNames() map[string]string {
	names := universeNames()
	day := time.Now().In(kst).Format(time.DateOnly)
	for _, p := range s.liveList(day).Extra {
		names[p.Symbol] = p.Name
	}
	for _, p := range s.dailyPicks(day) {
		names[p.Symbol] = p.Name
	}
	if cand := s.loadCandidates(); cand != nil {
		for _, c := range cand.Candidates {
			if c.Name != "" {
				names[c.Symbol] = c.Name
			}
		}
	}
	return names
}

func (s *store) symbolLabel(symbol string) string {
	if name, ok := s.candidateNames()[symbol]; ok && name != "" {
		return symbol + "(" + name + ")"
	}
	return symbol
}

// ---- 로그 ----

// engine.log 쓰기 실패는 조용히 삼키지 않고 stderr(systemd journal)에 남깁니다.
// 같은 실패가 매분 반복돼 journal을 채우지 않도록 10분에 한 번만 출력합니다.
var (
	logErrMu   sync.Mutex
	logErrLast time.Time
)

func reportLogWriteError(path string, err error) {
	logErrMu.Lock()
	defer logErrMu.Unlock()
	if time.Since(logErrLast) < 10*time.Minute {
		return
	}
	logErrLast = time.Now()
	fmt.Fprintf(os.Stderr, "engine.log 쓰기 실패 (%s): %v - 데이터 폴더 권한/소유자를 확인하세요\n", path, err)
}

func (s *store) engineLog(msg string) {
	path := s.path("engine.log")
	if info, err := os.Stat(path); err == nil && info.Size() > 1048576 {
		lines := readLines(path)
		if len(lines) > 1000 {
			lines = lines[len(lines)-1000:]
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			reportLogWriteError(path, err)
		}
	}
	line := "[" + time.Now().In(kst).Format("2006-01-02 15:04:05") + "] " + msg + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		reportLogWriteError(path, err)
		return
	}
	if _, err := f.WriteString(line); err != nil {
		reportLogWriteError(path, err)
	}
	f.Close()
}

func readLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (s *store) recentLogLines(n int) []string {
	lines := readLines(s.path("engine.log"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if lines == nil {
		return []string{}
	}
	return lines
}

// ---- 비밀번호 해시 (표준 라이브러리만 사용: 솔트 + SHA-256 반복) ----

const pwIterations = 200000

func hashPassword(pw string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	h := sha256.Sum256(append(salt, []byte(pw)...))
	for i := 1; i < pwIterations; i++ {
		h = sha256.Sum256(append(salt, h[:]...))
	}
	return fmt.Sprintf("sha256$%d$%s$%s", pwIterations, hex.EncodeToString(salt), hex.EncodeToString(h[:]))
}

func verifyPassword(pw, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 || iter > 10000000 {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	h := sha256.Sum256(append(salt, []byte(pw)...))
	for i := 1; i < iter; i++ {
		h = sha256.Sum256(append(salt, h[:]...))
	}
	return subtle.ConstantTimeCompare(h[:], want) == 1
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// 천 단위 구분 숫자 포맷 (PHP number_format 대응)
func fmtNum(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	intPart := int64(v + 0.5)
	s := strconv.FormatInt(intPart, 10)
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
