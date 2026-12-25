package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func krxTime(t *testing.T, dateTime string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", dateTime, kst)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestKRXClosedDays(t *testing.T) {
	e, s := testEngine(t)
	if err := writeJSONAtomic(s.path("gpt.json"), gptSettings{Key: "test", MorningModel: "model"}); err != nil {
		t.Fatal(err)
	}
	set := defaultTrading()
	for _, date := range []string{"2026-06-03", "2026-07-17", "2026-12-25", "2026-12-26", "2026-12-31", "2027-01-01", "2027-01-03", "2027-02-09", "2027-05-03", "2027-07-19", "2027-09-15", "2027-12-31", "2028-01-03"} {
		t.Run(date, func(t *testing.T) {
			morning := krxTime(t, date+" 08:00").UTC()
			now := morning.Add(3 * time.Hour)
			if krxDay(now).reason() == "" || set.entryWindow(now, 0) || set.entryWindow(now, now.Unix()+60) {
				t.Fatal("entry allowed")
			}
			s.scheduleMorning(set, morning)
			if !strings.Contains(s.runMorningNow(morning), "실행하지 않습니다") {
				t.Fatal("manual selection allowed")
			}
			if _, err := os.Stat(s.path("morning.json")); !os.IsNotExist(err) {
				t.Fatal("scheduled selection")
			}
			f := universeFeed{now: func() time.Time { return now }, st: s, dir: t.TempDir()}
			if err := f.step(); err != nil {
				t.Fatal(err)
			}
			if _, slot := universeSlot(now); slot != -1 {
				t.Fatal(slot)
			}
			e.sampleAt("005930", now, func(string, url.Values) any { t.Fatal("indicator collected"); return nil })
			e.clock = func() time.Time { return now }
			st := newState()
			st.Date = date
			for _, mode := range []string{"paper", "live"} {
				if got := e.executeEntry(nil, st, set, "", "005930", 1000, mode, 0); !strings.Contains(got, "차단") || len(st.positions()) > 0 || st.Unknown != nil {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestKRXOpeningAndClosing(t *testing.T) {
	set := defaultTrading()
	for _, tc := range []struct {
		day, open, close string
		minutes          int
	}{
		{"2026-12-30", "09:00", "15:30", 390},
		{"2027-01-04", "10:00", "15:30", 330},
		{"2027-01-05", "09:00", "15:30", 390},
		{"2026-11-19", "10:00", "16:30", 390},
	} {
		t.Run(tc.day, func(t *testing.T) {
			open := krxTime(t, tc.day+" "+tc.open)
			close := krxTime(t, tc.day+" "+tc.close)
			d := krxDay(open.UTC())
			if !d.open.Equal(open) || !d.close.Equal(close) || d.minutes() != tc.minutes || d.lastRotation() != tc.minutes-90 {
				t.Fatal(d)
			}
			for offset, want := range map[int]int{-11: -1, -10: 0, 0: 0, 29: 0, 30: 30, tc.minutes: tc.minutes, tc.minutes + 59: tc.minutes, tc.minutes + 60: -1} {
				if start, slot := universeSlot(open.Add(time.Duration(offset) * time.Minute).UTC()); !start.Equal(open) || slot != want {
					t.Fatal(offset, start, slot)
				}
			}
			if set.entryWindow(open.Add(14*time.Minute), 0) || !set.entryWindow(open.Add(15*time.Minute).UTC(), 0) || set.entryWindow(krxTime(t, tc.day+" 14:31"), 0) {
				t.Fatal("entry window")
			}
			if !d.basketWindow(open.Add(10*time.Minute)) || !d.basketWindow(close.Add(-15*time.Minute)) || d.basketWindow(open.Add(12*time.Minute)) {
				t.Fatal("basket window")
			}
			if !set.entryWindow(close.Add(-16*time.Minute), close.Unix()) || set.entryWindow(close.Add(-15*time.Minute), close.Unix()) || d.active(close) {
				t.Fatal("liquidation deadline")
			}
			early := set
			early.EntryStart = "09:00"
			if early.entryWindow(open.Add(-time.Second), 0) || !early.entryWindow(open, 0) {
				t.Fatal("configured entry start")
			}
		})
	}
}

func TestKRXHolidayReconciliationAndDelayedExit(t *testing.T) {
	now := krxTime(t, "2026-12-31 10:15")
	e, s, m := liveExitEngine(t, now)
	e.clock = func() time.Time { return now }
	m.holdings = map[string]int{"005930": 2}
	st := heldState(now.AddDate(0, 0, -1), 100000, "005930")
	st.ForceClose = true
	st.Pending = &PendingOrder{Symbol: "000660", Mode: "live", OrderID: "prev", Side: "BUY", PlacedAt: time.Now().Unix()}
	if err := s.saveState(st); err != nil {
		t.Fatal(err)
	}
	for i, when := range []string{"2026-12-31 10:15", "2027-01-02 10:15", "2027-01-04 09:30"} {
		now = krxTime(t, when)
		msg := e.tickLocked("test")
		state := s.loadState()
		if !state.ForceClose || state.findPosition("005930") == nil || state.Pending == nil || m.lookedUp != i+1 || len(m.sells) != 0 || m.unexpectedTo != "" {
			t.Fatalf("%s %s, broker=%+v", when, msg, m)
		}
	}
	now = krxTime(t, "2027-01-04 10:00")
	m.now = now
	msg := e.tickLocked("test")
	if len(m.sells) != 1 || m.sells[0] != "SELL 005930 2" || len(s.loadState().Parked) != 1 {
		t.Fatal(msg, m.sells)
	}
}

func TestKRXTemporaryChanges(t *testing.T) {
	previous, path := krxExtra.Load(), krxFile
	t.Cleanup(func() { krxFile = path; krxExtra.Store(previous) })
	krxFile = filepath.Join(t.TempDir(), "krx-calendar.json")
	write := func(v string) {
		t.Helper()
		if err := os.WriteFile(krxFile, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		reloadKRX()
	}
	day := krxTime(t, "2027-01-05 10:30")
	next := day.AddDate(0, 0, 1)
	write(`{"2027-01-05":"closed","2027-01-06":"11:00-16:30","2026-12-31":"09:00-15:30"}`)
	if krxDay(day).closed != "임시 휴장" || krxDay(next).active(next) || !krxDay(next).active(next.Add(time.Hour)) || krxDay(krxTime(t, "2026-12-31 10:00")).closed == "" {
		t.Fatal("override")
	}
	if _, slot := universeSlot(day); slot != -1 {
		t.Fatal(slot)
	}
	for _, bad := range []string{`null`, `{"2027-01-05":"invalid"}`, `{"2027-02-30":"closed"}`, `{"2027-01-05":"12:00-09:00"}`} {
		if err := os.WriteFile(krxFile, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readKRXFile(krxFile); err == nil {
			t.Fatal(bad)
		}
		reloadKRX()
		if krxDay(day).closed == "" || krxDay(next).issue == "" || defaultTrading().entryWindow(next.Add(time.Hour), 0) {
			t.Fatal("parse error failed open")
		}
	}
	write("{}")
	if !krxDay(day).active(day) {
		t.Fatal("did not recover")
	}
}
