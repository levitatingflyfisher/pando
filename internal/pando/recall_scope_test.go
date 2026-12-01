package pando

import (
	"strings"
	"testing"
)

// Board, 13 Nov: Oak's recall answered "no match" eight times, "trefoil" too,
// because a lead's recall searches its own branch only and Oak's was new.
// Nothing in the reply said so. Every recall reply now ends with the line
// that names the store, the scope and how much was searched.

func TestRecallInAnEmptyBranchSaysWhereItLookedAndWhatIsOutOfScope(t *testing.T) {
	data, store := branchFixture(t)
	if _, err := EnsureBranch(store, "oak", newClock().now); err != nil {
		t.Fatal(err)
	}
	sc := ScopeOf(store, envOf(map[string]string{BranchVar: "oak"}))
	text, err := ToolRecallScope(sc, map[string]any{"query": "trefoil"})
	if err != nil {
		t.Fatal(err)
	}
	want := "no match\nsearched: branch \"oak\" of the store \"work\" (0 messages, 0 summary lines). " +
		"The store above this branch is outside this chat's scope."
	if text != want {
		t.Fatalf("got\n%s\nwant\n%s", text, want)
	}
	_ = data
}

func TestRootRecallNamesTheStoreItsBranchesAndTheCounts(t *testing.T) {
	_, store := branchFixture(t)
	sc := ScopeOf(store, envOf(nil))
	text, err := ToolRecallScope(sc, map[string]any{"query": "epub parser"})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(text, "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, `searched: the store "work" and its 3 branches (4 messages, `) ||
		!strings.HasSuffix(last, " summary lines).") {
		t.Fatalf("last line: %q", last)
	}
	if !strings.HasPrefix(lines[0], "trefoil:0+1\t") {
		t.Fatalf("the hits come first, as before: %q", lines[0])
	}
}

func TestBranchRecallSearchesItsBranchOnly(t *testing.T) {
	_, store := branchFixture(t)
	sc := ScopeOf(store, envOf(map[string]string{BranchVar: "trefoil"}))
	text, err := ToolRecallScope(sc, map[string]any{"query": "lattice"})
	if err != nil {
		t.Fatal(err)
	}
	if text != "no match\nsearched: branch \"trefoil\" of the store \"work\" (1 message, 0 summary lines). "+
		"The store above this branch is outside this chat's scope." {
		t.Fatalf("%s", text)
	}
}

func TestCLIRecallWithNoMatchSaysSoAndWhereItLooked(t *testing.T) {
	data, _ := branchFixture(t)
	code, out, errs := cliEnv(t, "", nil, "recall", "zzzzqqqq", "--data-dir", data)
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if !strings.HasPrefix(out, "no match\nsearched: the store \"work\" and its 3 branches (4 messages, ") {
		t.Fatalf("%q", out)
	}
	// --json keeps its shape: a list of hits, empty here.
	code, out, _ = cliEnv(t, "", nil, "recall", "zzzzqqqq", "--json", "--data-dir", data)
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("json: %d %q", code, out)
	}
}
