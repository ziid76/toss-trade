package main

import (
	"testing"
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
			if c.pick(&r, at).Verdict != "" {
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
func TestLegacyConsentNotSubmitted(t *testing.T) {
	e, s, c := setupRoles(t)
	r := roleRow(c, "BUY", "live", 100)
	r.Rounds = []entryRound{{At: 100}}
	s.saveComparisons(comparisons{r})
	st := newState()
	st.Rechecks = []*PendingDecision{{ID: r.ID, Mode: r.Mode, Symbol: r.Symbol, QtyEst: r.QtyEst, ConsentOnly: true, CreatedAt: 100, ExpiresAt: 700, ReviewRevision: c.Revision}}
	e.processWatches(st, c, defaultTrading(), []string{r.Symbol}, 200, true)
	if st.PendingDecision != nil || len(st.Rechecks) != 0 {
		t.Fatal("legacy approval reused")
	}
}
