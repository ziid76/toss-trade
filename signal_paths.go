package main

// 매수 신호 이후의 가격 경로를 날짜별 파일(paths-YYYY-MM-DD.json)에 남깁니다.
// 백테스트 화면에서 익절·손절 기준을 바꿔도 이 경로를 따라 다시 계산할 수 있습니다.
// 엔진이 1분마다 관측한 현재가 표본이라, 틱 사이의 극값과 실제 체결 가능성은 반영하지 못합니다.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const signalPathKeepDays = 120

// 신호 ID -> [[unix, price], ...]
type signalPaths map[string][][2]float64

func (s *store) pathFile(day string) string { return s.path("paths-" + day + ".json") }

func (s *store) loadPaths(day string) signalPaths {
	paths := signalPaths{}
	if dateRe.MatchString(day) {
		readJSON(s.pathFile(day), &paths)
	}
	return paths
}

// 오늘 발생한 매수 신호의 현재가를 경로에 추가합니다. 장 마감 전 강제 청산 시각까지만 기록합니다.
func (s *store) recordSignalPaths(signals []*SignalRecord, prices map[string]float64, today, hm string, nowUnix int64) {
	if hm > krxDay(time.Unix(nowUnix, 0)).force().Format("15:04") {
		return
	}
	var paths signalPaths
	for _, sig := range signals {
		if sig == nil || sig.Side != "BUY" || sig.Date != today || sig.SignalPrice <= 0 || sig.CreatedAt > nowUnix {
			continue
		}
		price := prices[sig.Symbol]
		if price <= 0 {
			continue
		}
		if paths == nil {
			_, err := os.Stat(s.pathFile(today))
			paths = s.loadPaths(today)
			if os.IsNotExist(err) {
				s.prunePaths(today)
			}
		}
		paths[sig.ID] = append(paths[sig.ID], [2]float64{float64(nowUnix), price})
	}
	if paths != nil {
		writeJSONAtomic(s.pathFile(today), paths)
	}
}

// 보관 기간이 지난 경로 파일을 지웁니다(하루에 한 번, 그날 첫 기록 때).
func (s *store) prunePaths(today string) {
	day, err := time.ParseInLocation("2006-01-02", today, kst)
	if err != nil {
		return
	}
	cutoff := day.AddDate(0, 0, -signalPathKeepDays).Format("2006-01-02")
	files, _ := filepath.Glob(s.path("paths-*.json"))
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "paths-"), ".json")
		if dateRe.MatchString(name) && name < cutoff {
			os.Remove(f)
		}
	}
}

// 경로를 따라 익절·손절 기준을 적용합니다. 반환 수익률은 비용을 빼기 전의 가격 변화율입니다.
// 기준에 닿은 표본의 실제 가격을 쓰므로 손절선을 뚫고 내려간 폭도 그대로 반영됩니다.
func replayExit(path [][2]float64, base float64, from int64, tp, sl float64) (rate float64, label string, ok bool) {
	if base <= 0 {
		return 0, "", false
	}
	for _, pt := range path {
		if int64(pt[0]) < from || pt[1] <= 0 {
			continue
		}
		rate, ok = (pt[1]-base)/base, true
		switch {
		case rate <= sl:
			return rate, "손절", true
		case rate >= tp:
			return rate, "익절", true
		}
	}
	return rate, "장마감", ok
}
