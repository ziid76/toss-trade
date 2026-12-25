package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// KRX 주식 정규장. 한국천문연구원 월력요항(2026·2027), KRX 시장운영 공지.
// 주말은 별도 처리한다. 다음 연도를 추가할 때 휴장일과 개장식 시간을 함께 검증한다.
var krxHolidays = map[string]string{
	"2026-01-01": "신정", "2026-02-16": "설", "2026-02-17": "설", "2026-02-18": "설",
	"2026-03-02": "삼일절 대체공휴일", "2026-05-01": "노동절", "2026-05-05": "어린이날",
	"2026-05-25": "부처님오신날 대체공휴일", "2026-06-03": "지방선거", "2026-07-17": "제헌절",
	"2026-08-17": "광복절 대체공휴일", "2026-09-24": "추석", "2026-09-25": "추석",
	"2026-10-05": "개천절 대체공휴일", "2026-10-09": "한글날", "2026-12-25": "성탄절", "2026-12-31": "연말",
	"2027-01-01": "신정", "2027-02-08": "설", "2027-02-09": "설 대체공휴일", "2027-03-01": "삼일절",
	"2027-05-03": "노동절 대체공휴일", "2027-05-05": "어린이날", "2027-05-13": "부처님오신날",
	"2027-07-19": "제헌절 대체공휴일", "2027-08-16": "광복절 대체공휴일",
	"2027-09-14": "추석", "2027-09-15": "추석", "2027-09-16": "추석",
	"2027-10-04": "개천절 대체공휴일", "2027-10-11": "한글날 대체공휴일",
	"2027-12-27": "성탄절 대체공휴일", "2027-12-31": "연말",
}

type krxSession struct {
	open, close time.Time
	closed      string // 휴장 확정. 주문 대조와 보유 확인만 수행
	issue       string // 일정 미확인. 신규 위험은 차단하고 기존 청산은 유지
}

func (d krxSession) reason() string {
	if d.closed != "" {
		return d.closed
	}
	return d.issue
}
func (d krxSession) morning() time.Time { return d.open.Add(-time.Hour) }
func (d krxSession) force() time.Time   { return d.close.Add(-15 * time.Minute) }
func (d krxSession) minutes() int       { return int(d.close.Sub(d.open) / time.Minute) }
func (d krxSession) active(t time.Time) bool {
	return d.reason() == "" && !t.Before(d.open) && t.Before(d.close)
}
func (d krxSession) beforeForce(t time.Time) bool {
	return d.active(t) && t.Before(d.force())
}
func (d krxSession) entryStart(set TradingSettings) string {
	// 개장 직후 지표 준비 시간을 확보하되 설정한 종료 시각은 연장하지 않는다.
	start, _ := time.Parse("15:04", set.entryStartHM())
	return d.open.Add(time.Duration(start.Hour()-9)*time.Hour + time.Duration(start.Minute())*time.Minute).Format("15:04")
}
func (d krxSession) basketWindow(t time.Time) bool {
	open := d.open.Add(10 * time.Minute)
	return d.active(t) && ((!t.Before(open) && t.Before(open.Add(2*time.Minute))) ||
		(!t.Before(d.force()) && t.Before(d.force().Add(2*time.Minute))))
}

type krxOverrides struct {
	days    map[string]string
	invalid bool
}

// Both processes read the same optional DATA_DIR file at scheduling boundaries.
// Publish complete snapshots only. A bad update must not erase a known closure.
var krxFile string
var krxReloadMu sync.Mutex
var krxExtra atomic.Pointer[krxOverrides]

func readKRXFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var days map[string]string
	if json.Unmarshal(raw, &days) != nil || days == nil {
		return nil, fmt.Errorf("날짜별 일정 JSON 객체 필요")
	}
	for date, hours := range days {
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			return nil, err
		}
		if hours == "closed" {
			continue
		}
		a, b, ok := strings.Cut(hours, "-")
		if !ok || !hmRe.MatchString(a) || !hmRe.MatchString(b) || a < "09:00" || a > "14:00" || b < "15:30" || b > "16:30" {
			return nil, fmt.Errorf("%s 정규장 시각 오류", date)
		}
	}
	return days, nil
}

func reloadKRX() {
	if krxFile == "" {
		return
	}
	krxReloadMu.Lock()
	defer krxReloadMu.Unlock()
	days, err := readKRXFile(krxFile)
	old := krxExtra.Load()
	if err != nil {
		if old != nil && old.invalid {
			return
		}
		if old != nil {
			days = old.days
		}
		log.Printf("krx-calendar.json 오류 · 선정·수집·신규 매수 중단: %v", err)
	} else if old != nil && old.invalid {
		log.Print("krx-calendar.json 정상 복구")
	}
	krxExtra.Store(&krxOverrides{days, err != nil})
}

func krxDay(t time.Time) krxSession {
	t = t.In(kst)
	date := t.Format(time.DateOnly)
	d := krxSession{
		open:  time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, kst),
		close: time.Date(t.Year(), t.Month(), t.Day(), 15, 30, 0, 0, kst),
	}
	switch {
	case t.Weekday() == time.Saturday || t.Weekday() == time.Sunday:
		d.closed = "주말 휴장"
	case krxHolidays[date] != "":
		d.closed = krxHolidays[date] + " 휴장"
	case t.Year() < 2026 || t.Year() > 2027:
		d.issue = "KRX 캘린더 미등록 연도"
	case date == "2026-01-02" || date == "2027-01-04":
		d.open = d.open.Add(time.Hour)
	case date == "2026-11-19":
		d.open = d.open.Add(time.Hour)
		d.close = d.close.Add(time.Hour)
	}
	if extra := krxExtra.Load(); extra != nil {
		if extra.invalid {
			d.issue = "KRX 캘린더 파일 오류"
		}
		if hours := extra.days[date]; hours == "closed" {
			d.closed = "임시 휴장"
		} else if hours != "" && d.closed == "" {
			d.open, _ = time.ParseInLocation("2006-01-02 15:04", date+" "+hours[:5], kst)
			d.close, _ = time.ParseInLocation("2006-01-02 15:04", date+" "+hours[6:], kst)
		}
	}
	return d
}
