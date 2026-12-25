package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

func (f *universeFeed) state(day string) (*shadowDay, error) {
	path := filepath.Join(f.dir, day+".json")
	var d shadowDay
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	if !readJSON(path, &d) || d.Date != day || len(d.Rounds) == 0 || d.Seats == nil || d.BlockedUntil == nil {
		return nil, errors.New("invalid shadow state")
	}
	for _, s := range d.Pool {
		if !pickCode.MatchString(s.Symbol) {
			return nil, errors.New("invalid symbol")
		}
	}
	return &d, nil
}
func (f *universeFeed) save(d *shadowDay) error {
	return writeJSONAtomic(filepath.Join(f.dir, d.Date+".json"), d)
}

// Use elapsed session minutes. Reserve the last 90 minutes for tracking
// after the final rotation, including on shortened trading days.
func (d krxSession) lastRotation() int { return min(300, d.minutes()-90) }

func universeSlot(now time.Time) (time.Time, int) {
	t := now.In(kst)
	session := krxDay(t)
	start := session.open
	elapsed := int(t.Sub(start) / time.Minute)
	if session.reason() != "" || t.Before(start.Add(-10*time.Minute)) || !t.Before(session.close.Add(time.Hour)) {
		return start, -1
	}
	if !t.Before(session.close) {
		return start, session.minutes()
	}
	return start, max(0, elapsed/30*30)
}
func (f *universeFeed) step() error {
	reloadKRX()
	start, slot := universeSlot(f.now())
	if slot < 0 {
		return nil
	}
	f.sessionStart = start
	day := start.Format(time.DateOnly)
	d, err := f.state(day)
	if err != nil {
		return err
	}
	if d != nil && d.Start != start.Unix() {
		return errors.New("shadow session start changed")
	}
	if d == nil {
		if slot > krxDay(start).lastRotation() {
			return nil
		}
		d, err = f.initial(start)
		if err != nil {
			return err
		}
		if err = f.save(d); err != nil {
			return err
		}
		log.Printf("후보 관측 %s 초기 %d / %d", day, len(d.Fixed), len(d.Pool))
	}
	if !d.Warm {
		for _, s := range d.Pool {
			for _, t := range s.Days {
				if err = f.collect(s.Symbol, t, krxDay(time.Unix(t, 0)).minutes(), true); err != nil {
					return err
				}
			}
		}
		d.Warm = true
		if err = f.save(d); err != nil {
			return err
		}
	}
	reloadKRX()
	current, slot := universeSlot(f.now())
	if slot < 0 || !current.Equal(start) {
		return nil
	}
	if slot > d.Through {
		if err = f.refresh(d, slot); err != nil {
			return err
		}
		if err = f.save(d); err != nil {
			return err
		}
		log.Printf("후보 관측 %s +%d분, 동적 %d종목", day, slot, len(d.Seats))
	}
	var report universeReport
	if !readJSON(filepath.Join(f.dir, day+"-report.json"), &report) || report.Through != d.Through {
		return f.report(d)
	}
	return nil
}
func runUniverse(st *store, replay string) error {
	f := &universeFeed{st: st, dir: st.path("universe-shadow"), now: time.Now}
	if err := os.MkdirAll(f.dir, 0700); err != nil {
		return err
	}
	if replay != "" {
		if _, err := time.Parse(time.DateOnly, replay); err != nil {
			return err
		}
		d, err := f.state(replay)
		if err != nil {
			return err
		}
		if d == nil {
			return fmt.Errorf("no capture for %s", replay)
		}
		return f.report(d)
	}
	for {
		if err := f.step(); err != nil {
			log.Printf("후보 관측 대기: %v", err)
		}
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 5*time.Second)))
	}
}
