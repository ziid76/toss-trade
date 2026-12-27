package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLiveUniverseMorningToRestart(t *testing.T) {
	now := krxTime(t, "2026-12-28 08:55")
	session := krxDay(now)
	day := now.Format(time.DateOnly)
	e, s, broker := liveExitEngine(t, now)
	set := s.tradingSettings()
	save := func(path string, v any) {
		t.Helper()
		if err := writeJSONAtomic(path, v); err != nil {
			t.Fatal(err)
		}
	}
	dir := s.path("universe-shadow")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	syms := []string{}
	pool := []shadowStock{}
	muse := &CandidatesData{Date: day}
	info := stockInfoFile{Day: day, Rows: map[string]stockInfo{}}
	var raw strings.Builder
	for i := 1; i <= 60; i++ {
		k := fmt.Sprintf("%06d", i)
		syms = append(syms, k)
		pool = append(pool, shadowStock{Symbol: k})
		mkt := []string{"KOSPI", "KOSDAQ"}[i%2]
		info.Rows[k] = stockInfo{Name: "종목" + k, Market: mkt, Common: true, Active: true, Type: "STOCK", TurnoverSet: true, Turnover: 4e9}
		if i <= 7 {
			muse.Candidates = append(muse.Candidates, Candidate{Symbol: k, Name: "종목" + k})
		}
		if i >= 6 && i <= 25 {
			fmt.Fprintf(&raw, "PICK|%s|종목%s|%s\n", k, k, mkt)
		}
	}
	save(filepath.Join(dir, "pool.json"), pool)
	save(s.path("stock-info.json"), info)
	if err := s.saveCandidates(muse); err != nil {
		t.Fatal(err)
	}
	gpt := gptSettings{MorningInclude: true, MorningLive: true, Key: "test", MorningModel: "test"}
	save(s.path("gpt.json"), gpt)
	report := morningReport{Date: day, Status: morningDone, Text: raw.String(), Picks: parsePicks(raw.String()), Links: []string{"https://example.org"}}
	save(s.path("morning.json"), report)
	e.tickLocked("test")
	if got := s.effectiveUniverse(day); !slices.Equal(got, syms[:25]) {
		t.Fatal("before collection", got)
	}
	f := universeFeed{st: s, dir: dir, now: func() time.Time { return now }}
	f.fetch = func(path string, q url.Values) (any, error) {
		var rows []any
		if path == "stocks" {
			for _, k := range strings.Split(q.Get("symbols"), ",") {
				x := info.Rows[k]
				rows = append(rows, map[string]any{"symbol": k, "name": x.Name, "market": x.Market, "securityType": "STOCK", "isCommonShare": true, "status": "ACTIVE"})
			}
			return rows, nil
		}
		if path != "candles" || q.Get("interval") != "1d" {
			t.Fatal("unexpected", path)
		}
		v := 500000.0
		if q.Get("symbol") == "000060" {
			v *= 2
		}
		for i := 1; i <= 20; i++ {
			rows = append(rows, map[string]any{"timestamp": now.AddDate(0, 0, -i).Format(time.RFC3339), "closePrice": "10000", "volume": v})
		}
		return map[string]any{"candles": rows}, nil
	}
	d, err := f.initial(session.open)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.save(d); err != nil {
		t.Fatal(err)
	}
	e.tickLocked("test")
	got := s.effectiveUniverse(day)
	want := append(slices.Clone(syms[:25]), "000060")
	want = append(want, syms[25:39]...)
	if !slices.Equal(got, want) || len(broker.sells) != 0 || broker.unexpectedTo != "" {
		t.Fatal("live list", got, broker.unexpectedTo)
	}
	origins := s.origins(day)
	if origins["000006"] != "공동" || origins["000060"] != supplementOrigin || s.liveList(day).Extra[2].Market != "KOSDAQ" {
		t.Fatal(origins)
	}
	rows := s.dashboardRecommendations(day, true, muse, true, report, map[string]string{})
	if len(rows) != 40 || rows[25].Source != supplementOrigin || rows[25].Name != "종목000060" || rows[25].SignalLabel != "" {
		t.Fatal(rows)
	}
	d.Rounds = append(d.Rounds, shadowRound{Slot: 30, Dynamic: syms[20:]})
	d.Pool = nil
	if err = f.save(d); err != nil {
		t.Fatal(err)
	}
	restarted, err := newStore(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	(&engine{store: restarted}).prepareLiveUniverse(session.open.Add(time.Hour), session, set)
	if !slices.Equal(restarted.effectiveUniverse(day), want) {
		t.Fatal("intraday replacement")
	}
	gpt.MorningLive = false
	save(s.path("gpt.json"), gpt)
	if got := s.effectiveUniverse(day); len(got) != 22 || slices.Contains(got, "000025") {
		t.Fatal("opt-out", got)
	}
	cfg := s.loadConfig()
	cfg.Trading.Mode = "paper"
	if err = s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if len(s.effectiveUniverse(day)) != 25 || s.origins(day)["000060"] != "" {
		t.Fatal("paper leak")
	}
	cfg.Trading.Mode = "live"
	if err = s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if len(s.effectiveUniverse("2026-12-29")) > 7 {
		t.Fatal("overnight leak")
	}
	if err = s.saveCandidates(&CandidatesData{Date: day}); err != nil {
		t.Fatal(err)
	}
	if len(s.effectiveUniverse(day)) != 0 {
		t.Fatal("supplements alone")
	}
}

func TestLiveUniverseEligibility(t *testing.T) {
	d, r := universeFixture(12)
	for i := range d.Pool {
		d.Pool[i].Info.Name = "후보"
		d.Pool[i].PrevClose = 10000
	}
	d.Pool[1].Origin = "GPT"
	d.Pool[2].Info.Suspended = true
	d.Pool[3].Info.Turnover = 1e8
	d.Pool[4].PrevClose = 999
	d.Pool[5].Info.Common = false
	d.Pool[6].Info.Liquidation = true
	r.Scores[7].Reason = "missing"
	d.Pool[8].PrevClose = 1e8
	d.Rounds = []shadowRound{r}
	extra := initialSupplements(d, []string{"000001"}, map[string]string{"000010": "GPT"}, d.Rules)
	if len(extra) != 2 || extra[0].Symbol != "000011" {
		t.Fatal(extra)
	}
	for i := range d.Pool {
		d.Pool[i].Theme = "same"
	}
	if got := initialSupplements(d, d.Fixed[:6], nil, d.Rules); len(got) != 0 {
		t.Fatal("base ignored in theme cap", got)
	}
}

func TestLiveUniverseScheduleAndFallback(t *testing.T) {
	e, s := testEngine(t)
	open := krxTime(t, "2027-01-04 10:00")
	session := krxDay(open)
	day := open.Format(time.DateOnly)
	set := defaultTrading()
	set.Mode = "live"
	set.EntryStart = "09:10"
	if err := s.saveConfig(&Config{TradingSet: true, Trading: set}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCandidates(&CandidatesData{Date: day, Candidates: []Candidate{{Symbol: "000001"}}}); err != nil {
		t.Fatal(err)
	}
	f := universeFeed{dir: s.path("universe-shadow")}
	if err := os.Mkdir(f.dir, 0700); err != nil {
		t.Fatal(err)
	}
	d, r := universeFixture(3)
	d.Date = day
	d.Start = open.Unix()
	r.Captured = d.Start - 180
	d.Rounds = []shadowRound{r}
	for i := range d.Pool {
		d.Pool[i].Info.Name = "후보"
		d.Pool[i].PrevClose = 10000
	}
	check := func(offset int, want int) {
		t.Helper()
		e.prepareLiveUniverse(open.Add(time.Duration(offset)*time.Minute), session, set)
		if got := s.effectiveUniverse(day); len(got) != want {
			t.Fatalf("offset %d: %v", offset, got)
		}
	}
	check(-5, 1)
	if err := f.save(d); err != nil {
		t.Fatal(err)
	}
	check(-15, 1)
	check(-4, 1)
	d.Start -= 3600
	if err := f.save(d); err != nil {
		t.Fatal(err)
	}
	check(0, 1)
	d.Start = open.Unix()
	if err := f.save(d); err != nil {
		t.Fatal(err)
	}
	check(11, 1)
	check(5, 3)
	if err := os.WriteFile(s.path("live-universe.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(60, 1)
}
