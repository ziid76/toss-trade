package main

// Keep the legacy single slot readable by older state clients.
func (st *State) sells() []*PendingSell {
	var all []*PendingSell
	if st.PendingSell != nil {
		all = append(all, st.PendingSell)
	}
	for _, p := range st.OtherSells {
		if p != nil {
			all = append(all, p)
		}
	}
	return all
}
func (st *State) sellByID(id string) *PendingSell {
	for _, p := range st.sells() {
		if p.ID == id {
			return p
		}
	}
	return nil
}
func (st *State) focusSell(symbol string) {
	all := st.sells()
	st.PendingSell = nil
	st.OtherSells = nil
	for _, p := range all {
		if p.Symbol == symbol {
			st.PendingSell = p
		} else {
			st.OtherSells = append(st.OtherSells, p)
		}
	}
}
func (st *State) restoreSell() {
	if st.PendingSell == nil && len(st.OtherSells) > 0 {
		st.PendingSell = st.OtherSells[0]
		st.OtherSells = st.OtherSells[1:]
	}
}
