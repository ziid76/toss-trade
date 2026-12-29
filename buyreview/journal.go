package buyreview

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var ErrDuplicate = errors.New("이미 저장된 판정")

type Journal struct {
	Dir string
	mu  sync.Mutex
}

func key(s Signal) string { return fmt.Sprintf("%s-%d-%x.json", s.Symbol, s.At, s.ID) }
func (j *Journal) path(s Signal) (string, error) {
	if j.Dir == "" || !code.MatchString(s.Symbol) || len(s.ID) < 1 || len(s.ID) > 90 || s.At <= 0 {
		return "", errors.New("판정 키 오류")
	}
	return filepath.Join(j.Dir, day(s.At), key(s)), nil
}
func write(path string, p Pair, replace bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".entry-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(p)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if replace {
		return os.Rename(f.Name(), path)
	}
	err = os.Link(f.Name(), path)
	if errors.Is(err, os.ErrExist) {
		return ErrDuplicate
	}
	return err
}
func (j *Journal) Save(p Pair) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.path(p.Data.Signal)
	if err != nil {
		return err
	}
	return write(path, p, false)
}
func read(path string) (Pair, error) {
	var p Pair
	b, e := os.ReadFile(path)
	if e == nil {
		e = json.Unmarshal(b, &p)
	}
	return p, e
}

// Attach accepts only a verdict for the exact same immutable snapshot, never an order.
// Use a single writer per journal. Can run after the real decision is recorded.
func (j *Journal) Attach(s Signal, d Decision) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.path(s)
	if err != nil {
		return err
	}
	p, err := read(path)
	if err != nil {
		return err
	}
	if p.Data.Signal != s || d.Reason == "" || (d.Action != Buy && d.Action != Wait && d.Action != Reject && d.Action != Recheck) {
		return errors.New("신호 또는 기존 판정 불일치")
	}
	if p.Shadow.Action != Missing {
		return ErrDuplicate
	}
	p.Shadow = d
	return write(path, p, true)
}
func (j *Journal) Day(date string) ([]Pair, error) {
	if _, err := time.Parse(time.DateOnly, date); err != nil || j.Dir == "" {
		return nil, errors.New("날짜 또는 저장 경로 오류")
	}
	dir := filepath.Join(j.Dir, date)
	files, err := os.ReadDir(dir)
	rows := []Pair{}
	if errors.Is(err, os.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !f.Type().IsRegular() || filepath.Ext(f.Name()) != ".json" {
			continue
		}
		p, e := read(filepath.Join(dir, f.Name()))
		if e != nil {
			return nil, e
		}
		if key(p.Data.Signal) != f.Name() || day(p.Data.Signal.At) != date {
			return nil, errors.New("판정 키 불일치")
		}
		rows = append(rows, p)
	}
	sort.SliceStable(rows, func(i, k int) bool { return rows[i].Data.Signal.At > rows[k].Data.Signal.At })
	return rows, nil
}

// Update serializes asynchronous votes and the single dispatch claim.
func (j *Journal) Update(key Signal, change func(*Pair) error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	path, err := j.path(key)
	if err != nil {
		return err
	}
	p, err := j.lookup(key)
	if err != nil {
		return err
	}
	if err = change(&p); err != nil {
		return err
	}
	return write(path, p, true)
}

func (j *Journal) Lookup(key Signal) (Pair, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.lookup(key)
}
func (j *Journal) lookup(key Signal) (Pair, error) {
	path, err := j.path(key)
	if err != nil {
		return Pair{}, err
	}
	p, err := read(path)
	if err != nil {
		return Pair{}, err
	}
	s := p.Data.Signal
	if key.ID != s.ID || key.At != s.At || key.Symbol != s.Symbol || key.Mode != s.Mode || key.Price != s.Price {
		return Pair{}, errors.New("신호 불일치")
	}
	return p, nil
}
