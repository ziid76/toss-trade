package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestEntryShadowMCP(t *testing.T) {
	srv, _ := apiServer(t)
	const day = "2026-12-18"
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, kst).Unix()
	paths := signalPaths{}
	var signals []*SignalRecord
	for _, id := range []string{"up", "down", "gap", "absent", "sell"} {
		sig := &SignalRecord{ID: id, Side: "BUY", Date: day, CreatedAt: at, SignalPrice: 100, Mode: "live", Symbol: "123456"}
		signals = append(signals, sig)
		if id == "sell" {
			sig.Side = "SELL"
		}
		if id == "absent" {
			continue
		}
		for m := 1; m <= 10; m++ {
			if id == "gap" && m == 6 {
				continue
			}
			p := 100 + float64(m)/10
			if id == "down" {
				p = 100 - float64(m)
			}
			if id == "up" && m >= 5 {
				p = 110
			}
			paths[id] = append(paths[id], [2]float64{float64(at) + float64(60*m), p})
		}
	}
	if err := srv.store.saveSignals(signals); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(srv.store.pathFile(day), paths); err != nil {
		t.Fatal(err)
	}
	const token = "analysis-token-secret"
	_, out := mcpCall(srv, token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, name := range []string{"get_signal_paths", "get_entry_shadow"} {
		if !strings.Contains(toolNames(out), name) {
			t.Fatal(name)
		}
	}
	call := func(name string, args string) map[string]any {
		t.Helper()
		_, out := mcpCall(srv, token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_`+name+`","arguments":`+args+`}}`)
		r := out["result"].(map[string]any)
		if r["isError"] == true {
			t.Fatal(r)
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(r["content"].([]any)[0].(map[string]any)["text"].(string)), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	page := call("signal_paths", `{"date":"2026-12-18","limit":1}`)
	row := page["rows"].([]any)[0].(map[string]any)
	if page["nextOffset"] != float64(1) || page["count"] != float64(4) || len(row["points"].([]any)) != 10 || row["signalId"] != "up" {
		t.Fatal(page)
	}
	page = call("entry_shadow", `{"from":"2026-12-18","to":"2026-12-18","horizon":10,"limit":1}`)
	sum := page["summary"].(map[string]any)
	entry := page["rows"].([]any)[0].(map[string]any)["shadow"].(map[string]any)
	if sum["complete"] != float64(2) || sum["excluded"].(map[string]any)["incomplete"] != float64(1) || sum["excluded"].(map[string]any)["noPath"] != float64(1) || sum["skipped"].(map[string]any)["notAboveSignal"] != float64(1) {
		t.Fatal(sum)
	}
	if entry["buy"] != 100.4 || entry["exitMinute"] != float64(5) || entry["reason"] != "TP" {
		t.Fatal(entry)
	}
	if math.Abs(sum["shadowNetPerSignalPct"].(float64)-50*netOfCosts(110.0/100.4-1)) > 1e-8 {
		t.Fatal(sum)
	}
	for _, args := range []map[string]any{{"wait": float64(4)}, {"from": "2026-01-01", "to": "2026-12-31"}, {"filter": "x"}, {"date": "../"}} {
		if _, err := srv.llmQuery("entry_shadow", args); err == nil {
			t.Fatal(args)
		}
	}
}

func TestEntryShadowCausality(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, kst).Unix()
	sig := &SignalRecord{CreatedAt: at, Date: "2026-12-18", SignalPrice: 100}
	a := float64(at)
	points, b := minutePath(sig, [][2]float64{{a + 180, 103}, {a + 60, 101}, {a + 120, 102}, {a + 70, 99}, {a, 999}, {a + 240, 1}, {a + 86400, 1}, {a + 300, 0}})
	if len(points) != 5 || b[1].Price != 101 || entryGate(sig, b, 3, "trend") != "" {
		t.Fatal(points)
	}
	sig.Indicators = &Indicators{At: at + 181, Values: map[string]float64{"vwap": 101, "ema5": 102, "rvol5": 1.3}}
	if entryGate(sig, b, 3, "volume") != "noTimelyIndicators" {
		t.Fatal("future indicator")
	}
	sig.Indicators.At = at
	if entryGate(sig, b, 3, "volume") != "" {
		t.Fatal("unexpected rejection")
	}
	delete(sig.Indicators.Values, "rvol5")
	if entryGate(sig, b, 3, "volume") != "missingVolume" {
		t.Fatal("missing volume")
	}
	if entryGate(sig, b, 3, "reference") != "" {
		t.Fatal("reference should not require volume")
	}
}
