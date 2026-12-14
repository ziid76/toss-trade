package main

// 기존 engine.log에 남아 있는 매수/매도 체결 로그를 파싱해 trades.json으로 복구합니다.
// 중복 방지(idempotent) 처리가 되어 있어 여러 번 실행해도 같은 거래가 중복 저장되지 않습니다.

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	logLineRe   = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\]\s*(.+)$`)
	logBuyRe    = regexp.MustCompile(`^매수 체결:\s*([0-9A-Z]{6})(?:\(([^)]*)\))?\s+(\d+)주\s*@\s*([0-9,]+)원`)
	logPaperRe  = regexp.MustCompile(`^모의 매수:\s*([0-9A-Z]{6})(?:\(([^)]*)\))?\s+(\d+)주`)
	logSellRe   = regexp.MustCompile(`^매도 체결\((.+)\):\s*([0-9A-Z]{6})(?:\(([^)]*)\))?\s+(\d+)주\s*@\s*([0-9,]+)원,\s*실현손익\s*(-?[0-9,]+)원`)
	logManualRe = regexp.MustCompile(`^보유 내역에 종목이 없어 포지션 기록을 지웁니다\(수동 매도 추정\):\s*([0-9A-Z]{6})`)
)

func parseCommaFloat(s string) float64 {
	clean := strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	v, _ := strconv.ParseFloat(clean, 64)
	return v
}

func importTradesFromLog(s *store) (added int, updated int, skipped int, err error) {
	lines := readLines(s.path("engine.log"))
	if len(lines) == 0 {
		return 0, 0, 0, nil
	}

	// 로그를 순서대로 파싱해 거래 목록 재구성
	parsed := []*TradeRecord{}
	names := s.candidateNames()

	for _, raw := range lines {
		m := logLineRe.FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		ts, parseErr := time.ParseInLocation("2006-01-02 15:04:05", m[1], kst)
		if parseErr != nil {
			continue
		}
		unixTS := ts.Unix()
		dateStr := ts.Format("2006-01-02")
		msg := m[2]

		if bm := logBuyRe.FindStringSubmatch(msg); bm != nil {
			sym := bm[1]
			name := bm[2]
			if name == "" {
				name = names[sym]
			}
			qty, _ := strconv.ParseInt(bm[3], 10, 64)
			price := parseCommaFloat(bm[4])
			if qty <= 0 || price <= 0 {
				continue
			}
			parsed = append(parsed, &TradeRecord{
				ID:       fmt.Sprintf("log-%d-%s-%d", unixTS, sym, qty),
				Date:     dateStr,
				Symbol:   sym,
				Name:     name,
				Mode:     "live", // 직후 "모의 매수:" 로그가 나오면 paper로 보정
				Qty:      qty,
				BuyPrice: price,
				BuyTime:  unixTS,
				Status:   "OPEN",
			})
			continue
		}

		if pm := logPaperRe.FindStringSubmatch(msg); pm != nil {
			sym := pm[1]
			qty, _ := strconv.ParseInt(pm[3], 10, 64)
			for i := len(parsed) - 1; i >= 0; i-- {
				tr := parsed[i]
				if tr.Symbol == sym && tr.Qty == qty && tr.Status == "OPEN" && unixTS-tr.BuyTime <= 5 {
					tr.Mode = "paper"
					break
				}
			}
			continue
		}

		if sm := logSellRe.FindStringSubmatch(msg); sm != nil {
			reason := sm[1]
			sym := sm[2]
			qty, _ := strconv.ParseInt(sm[4], 10, 64)
			sellPrice := parseCommaFloat(sm[5])
			pnl := parseCommaFloat(sm[6])
			isPaper := strings.Contains(reason, "모의")

			remain := qty
			for i := len(parsed) - 1; i >= 0 && remain > 0; i-- {
				tr := parsed[i]
				if tr.Symbol != sym || tr.Status != "OPEN" {
					continue
				}
				if isPaper {
					tr.Mode = "paper"
				}
				if remain >= tr.Qty {
					sellQty := tr.Qty
					pnlPart := pnl * (float64(sellQty) / float64(qty))
					cost := tr.BuyPrice * float64(sellQty)
					retRate := 0.0
					if cost > 0 {
						retRate = pnlPart / cost
					}
					tr.Status = "CLOSED"
					tr.SellPrice = sellPrice
					tr.SellTime = unixTS
					tr.SellReason = reason
					tr.PnL = pnlPart
					tr.ReturnRate = retRate
					remain -= sellQty
				} else {
					sellQty := remain
					pnlPart := pnl * (float64(sellQty) / float64(qty))
					cost := tr.BuyPrice * float64(sellQty)
					retRate := 0.0
					if cost > 0 {
						retRate = pnlPart / cost
					}
					closed := &TradeRecord{
						ID:         fmt.Sprintf("%s-p%d", tr.ID, unixTS),
						Date:       tr.Date,
						Symbol:     tr.Symbol,
						Name:       tr.Name,
						Mode:       tr.Mode,
						Qty:        sellQty,
						BuyPrice:   tr.BuyPrice,
						BuyTime:    tr.BuyTime,
						Status:     "CLOSED",
						SellPrice:  sellPrice,
						SellTime:   unixTS,
						SellReason: reason,
						PnL:        pnlPart,
						ReturnRate: retRate,
					}
					tr.Qty -= sellQty
					parsed = append(parsed, closed)
					remain = 0
				}
			}
			continue
		}

		if mm := logManualRe.FindStringSubmatch(msg); mm != nil {
			sym := mm[1]
			for i := len(parsed) - 1; i >= 0; i-- {
				tr := parsed[i]
				if tr.Symbol == sym && tr.Status == "OPEN" {
					tr.Status = "CLOSED"
					tr.SellTime = unixTS
					tr.SellReason = "수동 매도 추정"
					break
				}
			}
		}
	}

	if len(parsed) == 0 {
		return 0, 0, 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing := s.loadTrades()
	findMatch := func(cand *TradeRecord) *TradeRecord {
		for _, ex := range existing {
			if ex.Symbol == cand.Symbol && ex.Qty == cand.Qty &&
				math.Abs(float64(ex.BuyTime-cand.BuyTime)) <= 5 &&
				math.Abs(ex.BuyPrice-cand.BuyPrice) <= 1 {
				return ex
			}
		}
		return nil
	}

	for _, cand := range parsed {
		if ex := findMatch(cand); ex != nil {
			// 기존에 OPEN이었는데 로그상 CLOSED라면 상태 보완
			if ex.Status == "OPEN" && cand.Status == "CLOSED" {
				ex.Status = cand.Status
				ex.SellPrice = cand.SellPrice
				ex.SellTime = cand.SellTime
				ex.SellReason = cand.SellReason
				ex.PnL = cand.PnL
				ex.ReturnRate = cand.ReturnRate
				updated++
			} else {
				skipped++
			}
			continue
		}
		existing = append(existing, cand)
		added++
	}

	if added > 0 || updated > 0 {
		sort.SliceStable(existing, func(i, j int) bool {
			return existing[i].BuyTime < existing[j].BuyTime
		})
		if saveErr := s.saveTrades(existing); saveErr != nil {
			return added, updated, skipped, saveErr
		}
	}
	return added, updated, skipped, nil
}
