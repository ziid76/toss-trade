package main

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func beFixture(t *testing.T) (*engine, *Position, TradingSettings, gptSettings, int64) {
	t.Helper()
	e, s, c := setupRoles(t)
	c.BackupModel = ""
	c.CompareModels = nil
	if err := writeJSONAtomic(s.path("gpt.json"), c); err != nil {
		t.Fatal(err)
	}
	set := s.tradingSettings()
	set.RequireMuse = true
	now := time.Date(2026, 12, 23, 10, 37, 2, 0, kst)
	p := &Position{Symbol: "001120", Mode: "paper", Qty: 25, EntryPrice: 33100, HighPrice: 33450, Protected: true, StopPrice: 33209, Date: "2026-12-23", EntryTime: now.Unix() - 1200}
	return e, p, set, c, now.Unix()
}

func TestBEObservation(t *testing.T) {
	e, p, set, c, now := beFixture(t)
	if set.BEApply {
		t.Fatal("default should be shadow only")
	}
	set.BEApply = true
	dec, _ := evaluateExit(p, 33200, set)
	if dec.Reason != beReason {
		t.Fatal(dec)
	}
	b := newBETrial(p, set, c, 33200, now)
	if b == nil || b.Until != now+180 || b.Floor != 33100 {
		t.Fatal(b)
	}
	p.BEHold = b
	p.BEUsed = true
	if newBETrial(p, set, c, 33200, now+60) != nil {
		t.Fatal("repeat")
	}
	if d := e.enforceBE(p, set, dec, 33150, now+60, true); d.Qty != 0 {
		t.Fatal(d)
	}
	if d := e.enforceBE(p, set, dec, 33100, now+120, true); d.Reason != beReason || d.Qty != 25 {
		t.Fatal(d)
	}
	if d := e.enforceBE(p, set, exitDecision{}, 33300, now+130, true); d.Reason != beReason {
		t.Fatal("failed order lost", d)
	}
	d, _ := evaluateExit(p, 32000, set)
	if got := e.enforceBE(p, set, d, 32000, now+135, true); got.Reason != "손절" {
		t.Fatal(got)
	}
}

func TestBEPolicies(t *testing.T) {
	e, p, set, c, now := beFixture(t)
	for _, v := range []struct {
		policy string
		floor  float64
		wait   int64
	}{{"entry", 33100, 180}, {"30", 33000.7, 300}, {"50", 32934.5, 300}} {
		set.BEPolicy = v.policy
		set.BEApply = true
		b := newBETrial(p, set, c, 33200, now)
		if math.Abs(b.Floor-v.floor) > 0.001 || b.Until-now != v.wait {
			t.Fatal(b)
		}
		if newBETrial(p, set, c, b.Floor, now) != nil {
			t.Fatal("unsafe entry")
		}
		p.BEHold = b
		if got := e.enforceBE(p, set, exitDecision{}, 33300, b.Until, true); got.Reason != beReason {
			t.Fatal("deadline")
		}
		p.BEHold = nil
	}
	set.StopLossAmount = 1
	if newBETrial(p, set, c, 33200, now).Floor < 33033 {
		t.Fatal("ignored amount stop")
	}
	c.Mode = "paused"
	if newBETrial(p, set, c, 33200, now) != nil {
		t.Fatal("paused")
	}
}

func TestBEPrimary(t *testing.T) {
	for _, action := range []string{"hold", "sell", "abstain", "error"} {
		t.Run(action, func(t *testing.T) {
			e, p, set, c, at := beFixture(t)
			set.BEApply = true
			st := newState()
			st.Positions = []*Position{p}
			b := newBETrial(p, set, c, 33200, at)
			b.Applied = true
			now := time.Now().Unix()
			b.Start = now
			b.Until = now + 180
			old := gptHTTP
			defer func() { gptHTTP = old }()
			gptHTTP = &http.Client{Transport: mockGPT(func(req *http.Request) (*http.Response, error) {
				if action == "error" {
					return nil, fmt.Errorf("mock")
				}
				raw := fmt.Sprintf(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"verdict\":\"%s\",\"reason\":\"mock\"}"}]}]}`, action)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})}
			sell := e.gateExit(st, p, 33200, 25, beReason, "", set, now, b)
			if sell != (action != "hold") || (st.PendingSell != nil) != sell {
				t.Fatal(action, sell, st.PendingSell)
			}
			if !sell {
				restored := e.store.loadState().findPosition(p.Symbol)
				if restored == nil || restored.BEHold == nil || restored.BEHold.Until != now+180 || !restored.BEUsed {
					t.Fatal("lost hold")
				}
				if e.store.loadSignals()[0].FinalDecision != "hold" || !e.store.loadModelJudgments()[0].Applied {
					t.Fatal("audit")
				}
			}
		})
	}
}

func TestBEShadow(t *testing.T) {
	e, p, set, c, now := beFixture(t)
	b := newBETrial(p, set, c, 33200, now)
	sig := &SignalRecord{ID: "x", Side: "SELL", Date: p.Date, BE: b, Symbol: p.Symbol, Mode: p.Mode}
	r := comparison{ID: "x", Side: "SELL", Mode: p.Mode, Symbol: p.Symbol, QtyEst: p.Qty, Created: now, Model: c.Model, Revision: c.Revision, PrimaryAt: now + 2, opinion: opinion{"hold", "mock"}}
	e.store.saveSignals([]*SignalRecord{sig})
	e.store.saveComparisons(comparisons{r})
	for i, price := range []float64{33150, 33300, 33400} {
		at := now + int64(i+1)*60
		e.trackSignalQuotes(map[string]float64{p.Symbol: price}, map[string]string{p.Symbol: time.Unix(at, 0).Format(time.RFC3339)}, p.Date, "10:40", at, false)
	}
	rows := e.store.loadSignals()
	z := compareBE(rows, p.Date, p.Date, p.Mode)
	if z.Better != 1 || z.Holds != 1 || z.Delta <= 0 || rows[0].BE.Exit != 33400 || e.store.loadState().Pending != nil {
		t.Fatal(z, rows[0].BE)
	}
	r.PrimaryAt = now + 6
	b.advance(&r, sig, now+60, 33400, now+60, false)
	if b.Exit != 33200 || b.Verdict != "timeout" {
		t.Fatal(b)
	}
	r.PrimaryAt = now + 2
	missing := newBETrial(p, set, c, 33200, now)
	missing.advance(&r, sig, now+60, 0, 0, false)
	if missing.Exit != 0 || missing.End == 0 {
		t.Fatal(missing)
	}
	forced := newBETrial(p, set, c, 33200, now)
	forced.advance(&r, sig, now+60, 33150, now+60, true)
	if forced.Exit != 33150 || forced.Result != "강제 청산" {
		t.Fatal(forced)
	}
}

func TestBELiveUpgrade(t *testing.T) {
	_, s, c := setupRoles(t)
	cfg := s.loadConfig()
	cfg.Trading.Mode = "live"
	cfg.Trading.RequireMuse = true
	cfg.Trading.StopLossPct = 2.5
	cfg.Trading.BEPolicy = ""
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateLiveBE(); err != nil {
		t.Fatal(err)
	}
	set := s.tradingSettings()
	if !set.BEApply || beMinutes(set) != 5 || beLossPct(set) != 0.5 || set.StopLossPct != 2.5 {
		t.Fatal(set)
	}
	now := time.Date(2026, 12, 23, 10, 37, 2, 0, kst)
	p := &Position{Symbol: "001120", Mode: "live", Qty: 25, EntryPrice: 33100, HighPrice: 33450, Date: "2026-12-23", Protected: true, StopPrice: 33209}
	b := newBETrial(p, set, c, 33200, now.Unix())
	if b == nil || b.Floor != 32934.5 || b.Until != now.Unix()+300 {
		t.Fatal(b)
	}
	if b.stop(b.Start+299, 32935) != "" || b.stop(b.Start+300, 33500) == "" || b.stop(b.Start+1, 32934.5) == "" {
		t.Fatal("boundary")
	}
	cfg = s.loadConfig()
	cfg.Trading.BEApply = false
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateLiveBE(); err != nil || s.tradingSettings().BEApply {
		t.Fatal("override lost", err)
	}
}

func TestBEOrdersWithMockBroker(t *testing.T) {
	for _, tc := range []struct {
		name, price string
		elapsed     int64
		want        string
	}{
		{"observe", "33000", 240, ""},
		{"floor", "32900", 120, beReason},
		{"ordinary", "32000", 60, "손절"},
		{"expiry", "33500", 300, beReason},
		{"expiryWithoutQuote", "", 300, beReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 23, 10, 42, 2, 0, kst)
			e, s, m := liveExitEngine(t, now)
			cfg := s.loadConfig()
			cfg.Trading.BEApply = true
			cfg.Trading.BEPolicy = "50"
			cfg.Trading.RequireMuse = true
			cfg.Trading.StopLossPct = 2.5
			cfg.Trading.DisableShadowReview = true
			cfg.Trading.MaxTrades = 1
			if err := s.saveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			c := gptSettings{Mode: "internal", Model: "mock", Revision: "v1", Key: "mock"}
			if tc.want != "" {
				c.Key = ""
			}
			if err := writeJSONAtomic(s.path("gpt.json"), c); err != nil {
				t.Fatal(err)
			}
			st := heldState(now, 33100, "001120")
			st.TradesToday = 1
			p := st.Positions[0]
			p.HighPrice = 33450
			p.Protected = true
			p.StopPrice = 33209
			p.BEUsed = true
			p.BEHold = &beTrial{Start: now.Unix() - tc.elapsed, Until: now.Unix() - tc.elapsed + 300, Buy: 33100, Qty: 2, Model: "mock", Revision: "v1", Floor: 32934.5, Verdict: "hold"}
			if err := s.saveState(st); err != nil {
				t.Fatal(err)
			}
			m.holdings = map[string]int{"001120": 2}
			if tc.price != "" {
				m.prices = map[string]string{"001120": tc.price}
			}
			msg := e.tickLocked("test")
			pending := s.loadState().Pending
			if tc.want == "" {
				if len(m.sells) != 0 || pending != nil {
					t.Fatal(msg, m.sells)
				}
			} else if len(m.sells) != 1 || m.sells[0] != "SELL 001120 2" || pending == nil || pending.Reason != tc.want {
				t.Fatal(msg, m.sells, pending)
			}
		})
	}
}
