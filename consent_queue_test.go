package main

import (
	"net/url"
	"testing"
	"time"
)

func TestPrimaryAbstentionOverridesEveryBackup(t *testing.T) {
	e, s, c := setupRoles(t)
	set := defaultTrading()
	set.Mode = "live"
	for _, backup := range []string{"approve", "reject", "pending", "error", "abstain"} {
		r := roleRow(c, "BUY", "live", 100)
		r.Verdict = "abstain"
		r.Observers[0].Verdict = backup
		r.Rounds = []entryRound{{At: 100, Price: 100, Votes: r.reviews()}}
		if !s.saveComparisons(comparisons{r}) {
			t.Fatal("save")
		}
		st := newState()
		p := &PendingDecision{ID: r.ID, Symbol: r.Symbol, Mode: r.Mode, QtyEst: r.QtyEst, CreatedAt: 100, ExpiresAt: 1300, ReviewRevision: c.Revision, TwoStage: true}
		st.PendingDecision = p
		for _, at := range []int64{105, 279, 280} {
			if c.reviewable(buyRole(p), &r, at).Model != "" || c.pick(&r, at).Verdict != "" {
				t.Fatal("backup took over", backup)
			}
			jobs := e.processWatches(st, c, set, []string{p.Symbol}, at, false)
			if st.PendingDecision != nil || len(st.Rechecks) != 1 || p.ConsentOnly || p.RetryDue != 280 || p.ExpiresAt != 700 || len(jobs) != map[bool]int{true: 1}[at == 280] {
				t.Fatal(backup, at, p, jobs)
			}
		}
		r.Rounds = append(r.Rounds, entryRound{At: 280}, entryRound{At: 460})
		s.saveComparisons(comparisons{r})
		e.processWatches(st, c, set, []string{p.Symbol}, 461, false)
		if len(st.Rechecks) != 0 || s.comparisons().find(p.ID).FinalDecision != "reject" {
			t.Fatal("last abstention", backup)
		}
	}
}
func TestConcurrentAdminConsentKeepsScanOpen(t *testing.T) {
	e, s, c := setupRoles(t)
	cfg := s.loadConfig()
	cfg.Trading.Mode = "live"
	if err := s.saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	c.Retry = &retryPolicy{Count: 0}
	st := newState()
	symbols := []string{"005930", "000660", "035720"}
	rows := comparisons{}
	for _, sym := range symbols[:2] {
		r := roleRow(c, "BUY", "live", now-10)
		r.ID = sym
		r.Symbol = sym
		rows = append(rows, r)
		s.saveComparisons(rows)
		st.PendingDecision = &PendingDecision{ID: sym, Symbol: sym, Mode: r.Mode, QtyEst: r.QtyEst, CreatedAt: r.Created, ExpiresAt: r.Created + 1200, ReviewRevision: c.Revision, TwoStage: true}
		e.processWatches(st, c, cfg.settings(), symbols, now, true)
		if st.PendingDecision != nil || !st.watching(sym) || st.watching(symbols[2]) {
			t.Fatal("scan blocked", sym)
		}
	}
	if len(liveReviews(st)) != 2 || s.saveState(st) != nil {
		t.Fatal("missing approval")
	}
	s.gptAdmin(url.Values{"gpt_action": {"approve"}, "signal": {symbols[1]}, "revision": {c.Revision}, "leader": {c.Model}})
	st = s.loadState()
	e.processWatches(st, c, cfg.settings(), symbols, now, false)
	if st.PendingDecision != nil {
		t.Fatal("scheduler consumed approval")
	}
	e.processWatches(st, c, cfg.settings(), symbols, now, true)
	if st.PendingDecision == nil || st.PendingDecision.ID != symbols[1] || st.PendingDecision.Round != 0 || len(st.Rechecks) != 1 || st.Rechecks[0].ID != symbols[0] || st.Rechecks[0].ExpiresAt != now+1190 {
		t.Fatal("wrong approval or changed expiry", st)
	}
}
