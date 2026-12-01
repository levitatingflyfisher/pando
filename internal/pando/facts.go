package pando

// KeptFacts is the ids, dates and numbers a text names, as the trial's
// kept counts read them, each with its kind: "id:", "date:" or "num:".
// The improver scores a prose answer with it.
func KeptFacts(text string) map[string]bool {
	out := map[string]bool{}
	for s := range idsOf(text) {
		out["id:"+s] = true
	}
	for s := range datesOf(text) {
		out["date:"+s] = true
	}
	for s := range numbersOf(text) {
		out["num:"+s] = true
	}
	return out
}
