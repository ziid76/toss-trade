package main

import (
	"bytes"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func universeFixture(n int) (*shadowDay, shadowRound) {
	d := &shadowDay{Rules: defaultTrading()}
	r := shadowRound{Slot: -10}
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("%06d", i+1)
		s := shadowStock{Symbol: k, Info: stockInfo{Market: []string{"KOSPI", "KOSDAQ"}[i%2], Type: "STOCK", Active: true, Common: true, Turnover: 4e9, TurnoverSet: true}}
		d.Pool = append(d.Pool, s)
		r.Scores = append(r.Scores, shadowScore{Symbol: k, Points: 55})
	}
	d.rotate(&r, true)
	return d, r
}
func TestUniverseRotation(t *testing.T) {
	d, r := universeFixture(70)
	if len(d.Fixed) != 40 || len(r.Reserve) != 20 {
		t.Fatal("initial size")
	}
	for i := 40; i < 70; i++ {
		r.Scores[i].Points = 65
	}
	run := func(n int) shadowRound {
		x := shadowRound{Slot: n, Effective: n, Scores: slices.Clone(r.Scores)}
		d.rotate(&x, false)
		return x
	}
	if x := run(10); len(x.Added) > 0 {
		t.Fatal("hold")
	}
	x := run(30)
	if len(x.Added) != 10 || len(x.Removed) != 10 || len(x.Dynamic) != 40 || d.Fixed[0] != "000001" {
		t.Fatal("replace cap")
	}
	for i := range r.Scores {
		r.Scores[i].Points = 60
	}
	r.Scores[0].Points = 90
	if x = run(60); slices.Contains(x.Dynamic, "000001") {
		t.Fatal("lockout")
	}
	if x = run(90); !slices.Contains(x.Dynamic, "000001") {
		t.Fatal("lockout expiry")
	}
	for i := range r.Scores {
		r.Scores[i].Reason = "missing"
	}
	if x = run(120); x.Skipped == "" || len(x.Dynamic) != 40 || len(x.Removed) > 0 {
		t.Fatal("incomplete must freeze")
	}
}
func TestUniverseWeaknessAndCaps(t *testing.T) {
	d, r := universeFixture(40)
	r.Scores[0].Points = 49
	r.Scores[1].Reason = "missing"
	for _, n := range []int{30, 60} {
		x := shadowRound{Slot: n, Effective: n, Scores: slices.Clone(r.Scores)}
		d.rotate(&x, false)
		if !slices.Contains(x.Dynamic, "000002") || slices.Contains(x.Dynamic, "000001") != (n == 30) {
			t.Fatal(n, x.Dynamic)
		}
	}
	for i := range d.Pool {
		d.Pool[i].Theme = "one"
	}
	x := shadowRound{Scores: r.Scores}
	d.rotate(&x, true)
	if len(x.Dynamic) != 6 {
		t.Fatal("theme limit")
	}
	for i := range d.Pool {
		d.Pool[i].Theme = ""
		d.Pool[i].Info.Market = "KOSPI"
	}
	x = shadowRound{Scores: r.Scores}
	d.rotate(&x, true)
	if len(x.Dynamic) != 30 {
		t.Fatal("market limit")
	}
	s := d.Pool[0]
	if d.screen(s, positionLimit(d.Rules)) != "price" || d.screen(s, 999) != "price" {
		t.Fatal("price")
	}
	s.Info.Suspended = true
	if d.screen(s, 10000) != "status" {
		t.Fatal("suspended")
	}
}
func TestUniverseWindowAndPath(t *testing.T) {
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, kst)
	for m, want := range map[int]int{-11: -1, -10: 0, 29: 0, 30: 30, 59: 30, 300: 300, 330: 330, 390: 390, 450: -1} {
		if _, n := universeSlot(start.Add(time.Duration(m) * time.Minute).UTC()); n != want {
			t.Fatal(m, n)
		}
	}
	d := shadowDay{Start: start.Unix(), Through: 90}
	b := quantBars{}
	for i := 0; i < 90; i++ {
		b[d.at(i)] = quantBar{101, 98, 100, 500}
	}
	b[d.at(28)] = quantBar{999, 1, 100, 500}
	e := d.event(b, "C", "signal", "000001", 30, nil)
	if len(e.Paths) != 3 || math.Abs(e.Paths[60].NetPct+0.33) > 1e-8 || e.Paths[15].MFEPct > 1.01 || e.Paths[60].MAEPct < -2.01 {
		t.Fatal(e)
	}
	delete(b, d.at(45))
	if len(d.event(b, "C", "signal", "000001", 30, nil).Paths) != 1 {
		t.Fatal("gap")
	}
}

func TestUniverseCaptureAndReplay(t *testing.T) {
	t.Run("normal", func(t *testing.T) { testUniverseCapture(t, krxTime(t, "2026-12-24 09:00"), 390, 11) })
	t.Run("delayed", func(t *testing.T) { testUniverseCapture(t, krxTime(t, "2027-01-04 10:00"), 330, 9) })
}

func testUniverseCapture(t *testing.T, start time.Time, minutes, rounds int) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = st.saveConfig(&Config{ClientID: "test-only", ClientSecret: "never-store-me"}); err != nil {
		t.Fatal(err)
	}
	dir := st.path("universe-shadow")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	size := 2
	if os.Getenv("UNIVERSE_TEST_FULL") == "1" {
		size = 120
	}
	pool := make([]map[string]string, size)
	for i := range pool {
		pool[i] = map[string]string{"Symbol": fmt.Sprintf("%06d", i+1)}
	}
	if err = writeJSONAtomic(filepath.Join(dir, "pool.json"), pool); err != nil {
		t.Fatal(err)
	}
	day := start.Format(time.DateOnly)
	now := start.Add(-10 * time.Minute)
	requests := 0
	f := universeFeed{st: st, dir: dir, now: func() time.Time { return now }}
	f.fetch = func(path string, p url.Values) (any, error) {
		requests++
		if path == "stocks" {
			var rows []any
			for _, k := range strings.Split(p.Get("symbols"), ",") {
				rows = append(rows, map[string]any{"symbol": k, "market": []string{"KOSPI", "KOSDAQ"}[int(k[5])%2], "securityType": "STOCK", "isCommonShare": true, "status": "ACTIVE"})
			}
			return rows, nil
		}
		stamp := func(t time.Time) string { return t.Format(time.RFC3339) }
		if path == "orderbook" {
			return map[string]any{"timestamp": stamp(now), "asks": []any{map[string]any{"price": "10010"}}, "bids": []any{map[string]any{"price": "10000"}}}, nil
		}
		var rows []any
		if p.Get("interval") == "1d" {
			for i := 0; i <= 20; i++ {
				rows = append(rows, map[string]any{"timestamp": stamp(start.AddDate(0, 0, -i)), "closePrice": "10000", "volume": "500000"})
			}
		} else {
			end, err := time.Parse(time.RFC3339, p.Get("before"))
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 200; i++ {
				ts := end.Add(-time.Duration(i+1) * time.Minute).Truncate(time.Minute)
				c := 10000 + float64(ts.Unix()-start.Unix())/60*4
				vol := 5000.
				if ts.Before(start) || strings.HasPrefix(path, "market-indicators/") {
					c = 10000
					vol = 2500
				}
				width := 35.
				if size > 40 && p.Get("symbol") <= "000040" && ts.Before(start.Add(30*time.Minute)) {
					width = 10
				}
				rows = append(rows, map[string]any{"timestamp": stamp(ts.Add(time.Minute)), "closePrice": c, "highPrice": c + width, "lowPrice": c - width, "volume": vol})
			}
		}
		return map[string]any{"result": map[string]any{"candles": rows}}, nil
	}
	if _, err = f.get("orders", nil); err == nil || requests != 0 {
		t.Fatal("write endpoint accepted")
	}
	if err = f.step(); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("{\"t\":%d,\"s\":\"000001\"}\n", start.Unix()+64*60)
	if err = os.WriteFile(st.candLogFile(day), []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	for n := 30; n <= minutes; n += 30 {
		now = start.Add(time.Duration(n)*time.Minute + time.Second)
		if err = f.step(); err != nil {
			t.Fatal(err)
		}
		count := requests
		if err = f.step(); err != nil || requests != count {
			t.Fatal("restart duplicated requests", err)
		}
	}
	d, err := f.state(day)
	if err != nil || len(d.Rounds) != rounds || len(d.Fixed) != min(size, 40) || d.Through != minutes || d.Rounds[1].Effective != 31 {
		t.Fatal("schedule", err)
	}
	if size > 40 && (len(d.Rounds[1].Added) != 10 || len(d.Rounds[1].Removed) != 10 || len(d.Rounds[1].Dynamic) != 40) {
		t.Fatal("rotation at full scale")
	}
	if x := d.Rounds[1].Scores[0]; x.Points < 60 || x.Reason != "" || x.Values["rvol5"] != 2 || x.Values["close"] != 10116 {
		t.Fatal("as of", x)
	}
	server := &server{store: st}
	raw, err := server.llmQuery("universe_shadow", map[string]any{"date": day})
	if err != nil {
		t.Fatal(err)
	}
	report := raw.(universeReport)
	if !strings.Contains(report.Note, start.Format("15:04")) {
		t.Fatal(report.Note)
	}
	if report.Groups["B"].Returns[60].N == 0 || (size == 2 && report.Groups["B"].Counts["signal"] != report.Groups["C"].Counts["signal"]) || report.Groups["A"].Counts["signal"] == 0 {
		t.Fatalf("A=%+v B=%+v C=%+v", report.Groups["A"], report.Groups["B"], report.Groups["C"])
	}
	path := filepath.Join(dir, day+"-report.json")
	before, _ := os.ReadFile(path)
	if err = os.Remove(st.candLogFile(day)); err != nil {
		t.Fatal(err)
	}
	if err = runUniverse(st, day); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("replay changed")
	}
	state, _ := os.ReadFile(filepath.Join(dir, day+".json"))
	if bytes.Contains(state, []byte("never-store-me")) {
		t.Fatal("secret")
	}
	for _, file := range []string{"token.json", "trades.json", "state.json", "signals.json", "engine.log", "decision.json"} {
		if _, err = os.Stat(st.path(file)); !os.IsNotExist(err) {
			t.Fatal(file)
		}
	}
}
