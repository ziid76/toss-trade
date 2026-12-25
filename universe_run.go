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

// Slot 30 = 09:30. No retrospective replacement for a missed slot.
// Slots 330, 360 and 390 only collect forward paths.
func universeSlot(now time.Time) (time.Time, int) {
	t := now.In(kst)
	start := time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, kst)
	elapsed := int(t.Sub(start) / time.Minute)
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || t.Before(start.Add(-10*time.Minute)) || elapsed >= 450 {
		return start, -1
	}
	return start, min(390, max(0, elapsed/30*30))
}
func (f *universeFeed) step() error {
	start, slot := universeSlot(f.now())
	if slot < 0 {
		return nil
	}
	day := start.Format(time.DateOnly)
	d, err := f.state(day)
	if err != nil {
		return err
	}
	if d == nil {
		if slot > 300 {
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
				if err = f.collect(s.Symbol, t, 390, true); err != nil {
					return err
				}
			}
		}
		d.Warm = true
		if err = f.save(d); err != nil {
			return err
		}
	}
	_, slot = universeSlot(f.now())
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
