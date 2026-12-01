package pando

import "testing"

func TestKeptFactsNamesIDsDatesAndNumbersByKind(t *testing.T) {
	got := KeptFacts("cmd-1a2b board-0042 at 3f9c2e1 on 2026-11-03 and 4 Nov: 17 rows")
	for _, want := range []string{"id:cmd-1a2b", "id:board-0042", "id:3f9c2e1", "date:2026-11-03", "date:4 nov", "num:17"} {
		if !got[want] {
			t.Errorf("no %q in %v", want, got)
		}
	}
	if len(got) != 6 {
		t.Fatalf("got %v", got)
	}
}
