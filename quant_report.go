package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

func (q *Indicators) addRatios(dst map[string]string) {
	for k, v := range q.Values {
		switch {
		case strings.HasSuffix(k, "_pct"):
			dst[k] = pctValueString(v)
		case k == "rs15_pp":
			dst[k] = fmt.Sprintf("%+.2f%%p", v)
		case k == "rvol5":
			dst[k] = fmt.Sprintf("%.2fx", v)
		}
	}
}

func (t *TradeRecord) observe(price float64) bool {
	if !t.Tracked || !positive(t.BuyPrice) || !positive(price) {
		return false
	}
	r := price/t.BuyPrice - 1
	if r > t.MFE {
		t.MFE = r
		return true
	}
	if r < t.MAE {
		t.MAE = r
		return true
	}
	return false
}
func (s *store) observeTrades(prices map[string]float64) {
	rows := s.loadTrades()
	changed := false
	for _, t := range rows {
		if t.Status == "OPEN" && t.observe(prices[t.Symbol]) {
			changed = true
		}
	}
	if changed && s.saveTrades(rows) != nil {
		s.engineLog("거래 MFE·MAE 저장 실패")
	}
}

type excursion struct {
	cost, pnl, mfe, mae float64
	open                bool
	mode                string
}

func closedEntries(rows []*TradeRecord) map[string]*excursion {
	entries := map[string]*excursion{}
	for _, t := range rows {
		if !t.Tracked || t.EntryID == "" {
			continue
		}
		a := entries[t.EntryID]
		if a == nil {
			a = &excursion{mode: t.Mode}
			entries[t.EntryID] = a
		}
		if t.Status != "CLOSED" || t.BuyPrice <= 0 || t.Qty <= 0 || t.Mode != a.mode {
			a.open = true
			continue
		}
		a.cost += t.BuyPrice * float64(t.Qty)
		a.pnl += t.PnL
		a.mfe = math.Max(a.mfe, t.MFE)
		a.mae = math.Min(a.mae, t.MAE)
	}
	for id, a := range entries {
		if a.open || a.cost <= 0 {
			delete(entries, id)
		}
	}
	return entries
}

type quantStats struct {
	n, wins                int
	returns, pnl, mfe, mae float64
}

func (a *quantStats) add(t *excursion) {
	a.n++
	if t.pnl > 0 {
		a.wins++
	}
	a.returns += t.pnl / t.cost
	a.pnl += t.pnl
	a.mfe += t.mfe
	a.mae += t.mae
}

func clockQuant(sec int64) string {
	if sec <= 0 {
		return "—"
	}
	return time.Unix(sec, 0).In(kst).Format("01/02 15:04:05")
}
func quantCells(q *Indicators) string {
	if q == nil {
		return `<td colspan="8">관측 없음</td>`
	}
	value := func(k string) string {
		v, ok := q.Values[k]
		if !ok {
			return "—"
		}
		return fmt.Sprintf("%.2f", v)
	}
	market := q.Market
	if q.Estimated {
		market += " 추정"
	}
	return fmt.Sprintf("<td>%s<br>봉 %s</td><td>%s</td><td>%s (%s일)</td><td>%s %s</td><td>%s / %s / %s / %s</td><td>%s / %s</td><td>%s</td><td>%s</td>", clockQuant(q.At), clockQuant(q.Bar), value("vwap"), value("rvol5"), value("rvol_days"), h(market), value("rs15_pp"), value("roc1_pct"), value("roc5_pct"), value("roc15_pct"), value("roc30_pct"), value("ema5"), value("ema20"), value("atr14"), value("spread_pct"))
}
func (s *store) quantPanel() string {
	entries := closedEntries(s.loadTrades())
	signals := map[string]*SignalRecord{}
	for _, sig := range s.loadSignals() {
		signals[sig.ID] = sig
	}
	stats := map[string]*quantStats{}
	virtual := map[string]*quantStats{}
	add := func(key string, t *excursion) {
		if stats[key] == nil {
			stats[key] = &quantStats{}
		}
		stats[key].add(t)
	}
	for _, t := range entries {
		add(t.mode+" · 전체", t)
	}
	rows := reportJudgments(s.loadModelJudgments())
	seen := map[[2]string]bool{}
	var details strings.Builder
	count := 0
	for i := len(rows) - 1; i >= 0; i-- {
		j := rows[i]
		sig := signals[j.DecisionID]
		if sig == nil || sig.Mode == "" || sig.Symbol != j.Symbol {
			continue
		}
		t := entries[sig.EntryID]
		key := [2]string{sig.ID, j.Model}
		if seen[key] {
			continue
		}
		seen[key] = true
		if sig.Side == "BUY" && sig.OutcomePrice > 0 && sig.Outcome != "PENDING" && j.ReceivedAt < sig.OutcomeTime && (j.Action == "approve" || j.Action == "reject") {
			group := sig.Mode + " · " + j.Model + " · " + verdictLabel(j.Action)
			if virtual[group] == nil {
				virtual[group] = &quantStats{}
			}
			virtual[group].add(&excursion{cost: 1, pnl: netOfCosts(sig.OutcomeRate), mfe: sig.MaxFavRate, mae: sig.MaxAdvRate})
		}
		actual := "—"
		if t != nil {
			actual = fmt.Sprintf("%s / %s / %s", pctString(t.mfe), pctString(t.mae), pctString(t.pnl/t.cost))
			if sig.Side == "BUY" && j.Action == "approve" {
				add(t.mode+" · "+j.Model+" 승인", t)
			}
		}
		if count >= 100 {
			continue
		}
		count++
		hypothetical := "—"
		if sig.Side == "BUY" && sig.Outcome != "PENDING" && sig.OutcomePrice > 0 {
			hypothetical = fmt.Sprintf("%s / %s / %s", pctString(sig.MaxFavRate), pctString(sig.MaxAdvRate), pctString(sig.OutcomeRate))
		}
		fmt.Fprintf(&details, `<tr><td>%s<br>%s %s %s<br>%s</td><td>%s<br>%s</td>%s<td>%s</td><td>%s</td></tr>`, clockQuant(j.ReceivedAt), h(sig.Mode), h(sig.Symbol), h(sig.Side), h(sig.ID), h(j.Model), h(j.Action), quantCells(j.Indicators), actual, hypothetical)
	}
	var b strings.Builder
	b.WriteString(`<section class="card" id="quant"><h2 class="card-title">판단 지표와 체결 성과</h2>
 <p class="card-sub">추적 시작 이후 완전히 청산한 진입 기준 · 부분 매도 합산 · 승인 집단은 중복될 수 있습니다. 기대수익은 기록된 비용을 반영한 거래별 실현수익률과 손익의 산술평균입니다.</p>
 <style>#quant{min-width:0}#quant table{white-space:nowrap;border-collapse:collapse;font-size:13px;width:100%}#quant td,#quant th{text-align:right;padding:9px;border-bottom:1px solid #8884}#quant th:first-child,#quant td:first-child{text-align:left}#quant summary{cursor:pointer;padding:14px 0;font-weight:600}</style>
 <div style="overflow:auto"><table><thead><tr><th>모드 · 매수 판단</th><th>거래</th><th>승률</th><th>기대수익률</th><th>기대손익</th><th>평균 MFE</th><th>평균 MAE</th></tr></thead><tbody>`)
	keys := []string{}
	for k := range stats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := stats[k]
		n := float64(a.n)
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%d</td><td>%.1f%%</td><td>%s</td><td>%.0f원</td><td>%s</td><td>%s</td></tr>", h(k), a.n, float64(a.wins)/n*100, pctString(a.returns/n), a.pnl/n, pctString(a.mfe/n), pctString(a.mae/n))
	}
	if len(stats) == 0 {
		b.WriteString(`<tr><td colspan="7">추적 완료된 거래가 없습니다.</td></tr>`)
	}
	b.WriteString(`</tbody></table></div><details><summary>매수 승인·거절별 가상 성과</summary>
 <p class="card-sub">결과 확정 전 판단한 신호를 신호가에 매수했다고 가정합니다. 거절 행도 매수 가정입니다. 평균 수익률은 왕복 거래 비용(약 0.33%: 수수료·거래세·시장가 미끄러짐 가정)을 뺀 값이며, 체결 지연과 자금 제약은 반영하지 않습니다.</p>
 <div style="overflow:auto"><table><thead><tr><th>모드 · 모델 · 판단</th><th>신호</th><th>상승 비율</th><th>평균 수익률</th><th>평균 MFE</th><th>평균 MAE</th></tr></thead><tbody>`)
	keys = nil
	for k := range virtual {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := virtual[k]
		n := float64(a.n)
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%d</td><td>%.1f%%</td><td>%s</td><td>%s</td><td>%s</td></tr>", h(k), a.n, float64(a.wins)/n*100, pctString(a.returns/n), pctString(a.mfe/n), pctString(a.mae/n))
	}
	b.WriteString(`</tbody></table></div></details><details><summary>모델별 판단 시점 비교 · 최근 100건</summary>
 <p class="card-sub">KST · 판단 수신 당시 최근 관측값(최대 120초). VWAP는 분봉 근사치입니다. — 는 자료 부족입니다. 체결 성과는 연결된 매수부터 전체 청산까지, 가상 성과는 매수 신호부터 기존 목표·손절·장 마감까지입니다. MFE와 MAE는 관측한 최대 상승률과 최대 하락률입니다.</p>
 <div style="overflow:auto;max-height:520px"><table><thead><tr><th>판단 시각 · 신호</th><th>모델 · 의견</th><th>관측 · 봉 시작</th><th>VWAP</th><th>5분 RVOL ×</th><th>상대강도 %p</th><th>ROC 1/5/15/30분 %</th><th>EMA 5/20</th><th>ATR14</th><th>호가 차이 %</th><th>체결 MFE / MAE / 수익률</th><th>가상 MFE / MAE / 수익률</th></tr></thead><tbody>`)
	b.WriteString(details.String())
	b.WriteString("</tbody></table></div></details></section>")
	return b.String()
}
