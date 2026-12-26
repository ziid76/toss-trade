package main

import (
	"sort"
	"time"
)

// 일별 거래와 누적 상세가 동일한 체결 기록과 날짜 기준을 사용한다.
type dashboardDays map[string]*todayDaySummary

func (days dashboardDays) day(date string) *todayDaySummary {
	if days[date] == nil {
		days[date] = &todayDaySummary{Date: date}
	}
	return days[date]
}

func (days dashboardDays) addTrade(tr todayTradeView, sellDate string) {
	cost := tr.BuyPrice * float64(tr.Qty)
	buy := days.day(tr.Date)
	buy.BuyCount++
	buy.BuyAmount += cost
	buy.TradeCount++
	if sellDate == "" || sellDate > tr.Date {
		buy.OpenCount++
	}
	if sellDate != "" {
		sell := days.day(sellDate)
		if sellDate != tr.Date {
			sell.TradeCount++
		}
		sell.SellCount++
		sell.SellAmount += tr.SellPrice * float64(tr.Qty)
		sell.RealizedPnL += tr.PnL
		sell.soldCost += cost
		if sell.soldCost > 0 {
			sell.ReturnRate = sell.RealizedPnL / sell.soldCost * 100
		}
		if tr.PnL > 0 {
			sell.WinCount++
		} else if tr.PnL < 0 {
			sell.LossCount++
		}
	}
}

type dashboardTrendPoint struct {
	Date          string  `json:"date"`
	RealizedPnL   float64 `json:"realizedPnL"`
	CumulativePnL float64 `json:"cumulativePnL"`
	SellCount     int     `json:"sellCount"`
}

type dashboardHistory struct {
	Days        []*todayDaySummary    `json:"days"`   // 거래 또는 신호가 있는 날, 최신순
	Recent      []dashboardTrendPoint `json:"recent"` // 오늘 포함 30일, 시간순
	SellCount   int                   `json:"sellCount"`
	WinCount    int                   `json:"winCount"`
	LossCount   int                   `json:"lossCount"`
	RealizedPnL float64               `json:"realizedPnL"`
	SoldCost    float64               `json:"soldCost"`
	MaxDrawdown float64               `json:"maxDrawdown"` // 기간 시작 0원과 각 일자의 누적 실현손익 기준
}

func (days dashboardDays) history(now time.Time) dashboardHistory {
	now = now.In(kst)
	today := now.Format(time.DateOnly)
	h := dashboardHistory{Days: make([]*todayDaySummary, 0, len(days))}
	for date, d := range days {
		if date > today || d.TradeCount+d.BuySignals+d.SellSignals == 0 {
			continue
		}
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			continue
		}
		h.Days = append(h.Days, d)
	}
	sort.Slice(h.Days, func(i, j int) bool { return h.Days[i].Date > h.Days[j].Date })

	peak := 0.0
	for i := 29; i >= 0; i-- {
		p := dashboardTrendPoint{Date: now.AddDate(0, 0, -i).Format(time.DateOnly)}
		if d := days[p.Date]; d != nil {
			p.RealizedPnL, p.SellCount = d.RealizedPnL, d.SellCount
			h.RealizedPnL += d.RealizedPnL
			h.SoldCost += d.soldCost
			h.SellCount += d.SellCount
			h.WinCount += d.WinCount
			h.LossCount += d.LossCount
		}
		p.CumulativePnL = h.RealizedPnL
		peak = max(peak, h.RealizedPnL)
		h.MaxDrawdown = max(h.MaxDrawdown, peak-h.RealizedPnL)
		h.Recent = append(h.Recent, p)
	}
	return h
}
