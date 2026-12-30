package buyreview

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func fixture() (Signal, Tape) {
	start := time.Date(2026, 12, 29, 9, 0, 0, 0, zone).Unix()
	s := Signal{ID: "test", Symbol: "038290", Name: "마크로젠", Session: start, At: start + 278*60 + 2, Price: 26500, RVOL: 1.43, StopPct: 2.5, HardOK: true, VolumeOK: true, MarketPct: 2.39, Market15Pct: 0.41, History: History{First: Point{start + 28*60 + 2, 23450}, Denied: Point{start + 118*60 + 2, 24750}}}
	// Synthetic candles for a rule test. They are not exchange data.
	b := Tape{}
	for i := 0; i < 278; i++ {
		b[start+int64(i)*60] = [4]float64{26400, 26100, 26300, 100}
	}
	b[start+140*60] = [4]float64{27350, 26100, 27200, 100}
	return s, b
}
func approve(context.Context, [3]string) ([3]Decision, error) {
	b := Decision{Buy, "검토"}
	return [3]Decision{b, b, b}, nil
}
func TestLate(t *testing.T) {
	s, b := fixture()
	b[s.At-2] = [4]float64{30000, 21000, 30000, 10}
	x, d := Prepare(s, b, Defaults())
	if d.Action != Wait || x.High != 27350 || *x.RewardRisk < 1.28 || *x.RewardRisk > 1.29 || *x.FromFirst < 13 || *x.FromDenied < 7 {
		t.Fatal(x, d)
	}
}
func TestMissing(t *testing.T) {
	s, b := fixture()
	delete(b, s.Session)
	if _, d := Prepare(s, b, Defaults()); d.Action != Recheck {
		t.Fatal(d)
	}
	s.History.First.At = s.At + 1
	if _, d := Prepare(s, b, Defaults()); d.Action != Reject {
		t.Fatal(d)
	}
}
func pass() (Signal, Tape) {
	s, b := fixture()
	s.RVOL = 1.8
	s.Price = 27500
	for _, i := range []int64{276, 277} {
		b[s.Session+60*i] = [4]float64{27500, 27350, 27400, 100}
	}
	return s, b
}
func TestControl(t *testing.T) {
	s, b := pass()
	ctx := context.Background()
	clock := func() time.Time { return time.Unix(s.At+4, 0) }
	fresh := func(context.Context) (Point, bool, error) { return Point{s.At + 4, s.Price}, true, nil }
	run := func(a Panel) Pair { return Evaluate(ctx, s, b, Defaults(), a, fresh, clock) }
	p := run(approve)
	if p.Improved.Action != Buy {
		t.Fatal(p)
	}
	for _, v := range []struct {
		q   Point
		now int64
		ok  bool
	}{
		{Point{s.At + 2, 27700}, s.At + 4, true}, {Point{s.At + 2, 27200}, s.At + 4, true}, {Point{s.At + 4, s.Price}, s.At + 4, false}, {Point{s.At + 64, s.Price}, s.At + 64, true}, {Point{s.At, s.Price}, s.At + 11, true},
	} {
		if p.Verify(v.q, v.now, v.ok).Action == Buy {
			t.Fatal(v)
		}
	}
	if run(nil).Improved.Action != Recheck {
		t.Fatal("missing AI")
	}
	p = run(func(ctx context.Context, a [3]string) ([3]Decision, error) {
		v, _ := approve(ctx, a)
		v[1].Action = Reject
		return v, nil
	})
	if p.Improved.Action != Reject || len(Due([]Pair{p}, s.At+180)) != 1 {
		t.Fatal(p)
	}
	s.HardOK = false
	if run(approve).Improved.Action != Reject {
		t.Fatal("risk")
	}
}
func TestStop(t *testing.T) {
	s, b := pass()
	s.History.Stop = Point{s.At - 600, 26000}
	c := Defaults()
	if _, d := Prepare(s, b, c); d.Action != Reject {
		t.Fatal(d)
	}
	c.AllowReentry = true
	if _, d := Prepare(s, b, c); d.Action != Wait {
		t.Fatal(d)
	}
	s.History.Stop.At -= 360
	if _, d := Prepare(s, b, c); d.Action != "" {
		t.Fatal(d)
	}
	s.History.Reentries = 1
	if _, d := Prepare(s, b, c); d.Action != Reject {
		t.Fatal(d)
	}
}
func TestJournal(t *testing.T) {
	j := Journal{Dir: t.TempDir()}
	s, b := fixture()
	ctx := context.Background()
	legacy := func(ctx context.Context, s Signal, b Tape) (Decision, error) {
		if b[s.Session][2] != 26300 {
			t.Fatal("snapshot")
		}
		return Decision{Buy, "</script><b>test"}, nil
	}
	p, w, e := j.Record(ctx, s, b, Defaults(), nil, nil, nil, legacy)
	if e != nil || p.Improved.Action != Wait || p.Shadow.Action != Missing {
		t.Fatal(e, p)
	}
	delete(b, s.Session)
	if e = w.Run(ctx); e != nil {
		t.Fatal(e)
	}
	if !errors.Is(j.Save(p), ErrDuplicate) {
		t.Fatal("duplicate")
	}
	if !errors.Is(w.Run(ctx), ErrDuplicate) {
		t.Fatal("duplicate legacy")
	}
	a, e := j.Day("2026-12-29")
	if e != nil || len(a) != 1 || a[0].Shadow.Action != Buy || a[0].Improved.Action != Wait {
		t.Fatal(e, a)
	}
	html, e := HTML(a, false)
	if e != nil || strings.Contains(html, "</script><b>") {
		t.Fatal("HTML")
	}
	if _, e := j.Day("../"); e == nil {
		t.Fatal("date")
	}
}
func TestPreview(t *testing.T) {
	if os.Getenv("BUILD_BUY_PREVIEW") != "1" {
		t.Skip("optional example")
	}
	s, _ := fixture()
	p := Pair{Version: "화면 기반 예시", Data: Context{Signal: s, High: 27350, Phase: "급등 후 전고점 미돌파", FromFirst: ptr(pct(s.Price, 23450)), FromDenied: ptr(pct(s.Price, 24750)), ToHigh: ptr(pct(27350, s.Price)), RewardRisk: ptr(pct(27350, s.Price) / 2.5)}, Shadow: Decision{Buy, "AI 3명 승인 · 13:39 최종 승인 26,700원"}, Improved: Decision{Wait, "예시 기준 1.50배 미달 · 최초 신호 대비 13% 상승"}}
	html, err := HTML([]Pair{p}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile("buy-comparison.html", []byte(html), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestSessionWarmupAndMissingData(t *testing.T) {
	s, b := fixture()
	s.History = History{First: Point{s.Session, s.Price}}
	s.RVOL = 0
	s.At = s.Session + 15*60 + 4
	p := Evaluate(context.Background(), s, b, Defaults(), nil, nil, nil)
	if p.NextAt != s.Session+960 || p.Improved.Action != Recheck || !strings.Contains(p.Improved.Reason, "09:16") {
		t.Fatal(p)
	}
	s.At += 60
	if _, d := Prepare(s, b, Defaults()); !strings.Contains(d.Reason, "RVOL") {
		t.Fatal(d)
	}
	delete(b, s.Session+120)
	if _, d := Prepare(s, b, Defaults()); !strings.Contains(d.Reason, "09:02") {
		t.Fatal(d)
	}
}
