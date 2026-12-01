package pando

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A harness that links this package (sprig) uses the memory in process:
// the view in its context, recall, zoom and date as its own tools, and
// each turn logged through the hook path the Claude Code hooks use.

func harnessCfg(data, store string, vars map[string]string) HarnessConfig {
	return HarnessConfig{DataHome: data, Store: store, Harness: "sprig", Session: "s1",
		Cwd: "/work", Getenv: envOf(vars), Now: newClock().now}
}

func TestASprigTurnGoesThroughTheHook(t *testing.T) {
	data, store := flatFixture(t)
	before := msgCount(t, store)
	hookTurn(t, data, turnEv("sprig", "s1", "/work",
		TurnMsg{Role: "user", Text: "what did we decide about the attic", AtMs: 1000},
		TurnMsg{Role: "assistant", Text: "The budget sheet lives there.", AtMs: 2000}), nil)
	if got := msgCount(t, store); got != before+2 {
		t.Fatalf("a sprig turn logged %d messages, want 2", got-before)
	}
	got := lastMessages(t, store, 2)
	if got[0].Who != "sprig user" || got[1].Src != "sprig" {
		t.Fatalf("the turn is stamped %q / %q", got[0].Who, got[1].Src)
	}
}

func TestNoStoreMeansNoMemoryAndOneNotice(t *testing.T) {
	data, store := flatFixture(t)
	before := msgCount(t, store)
	m, notice, err := OpenHarness(harnessCfg(data, "", nil))
	if err != nil || m != nil {
		t.Fatalf("no store gave a memory: %v %v", m, err)
	}
	if !strings.Contains(notice, "logs nowhere") {
		t.Fatalf("notice %q", notice)
	}
	m, notice, err = OpenHarness(harnessCfg(data, "work", map[string]string{SkipVar: "1"}))
	if err != nil || m != nil || !strings.Contains(notice, "logs nowhere") {
		t.Fatalf("a worker got a memory: %v %q %v", m, notice, err)
	}
	if msgCount(t, store) != before {
		t.Fatal("something was logged")
	}
}

func TestABadStoreNameIsAnError(t *testing.T) {
	data, _ := flatFixture(t)
	for _, bad := range []string{"all", "Work", "../x"} {
		if _, _, err := OpenHarness(harnessCfg(data, bad, nil)); err == nil {
			t.Errorf("store %q was taken", bad)
		}
	}
}

func TestARootRunSeesTheStoreAndLogsIntoIt(t *testing.T) {
	data, store := flatFixture(t)
	m, _, err := OpenHarness(harnessCfg(data, "work", nil))
	if err != nil || m == nil {
		t.Fatalf("open: %v", err)
	}
	if err := m.LogTurn(context.Background(), TurnMsg{Role: "user", Text: "where is the budget sheet", AtMs: 1000}); err != nil {
		t.Fatal(err)
	}
	if got := lastMessages(t, store, 1)[0]; !strings.Contains(got.Text, "where is the budget sheet") {
		t.Fatalf("last message %q", got.Text)
	}
	ctx := m.Context()
	if !strings.Contains(ctx, "budget sheet lives in the attic") || !strings.Contains(ctx, "where is the budget sheet") {
		t.Fatalf("the context misses the store: %q", ctx)
	}
	out, err := m.Call("recall", map[string]any{"query": "attic"})
	if err != nil || !strings.Contains(out, "attic") {
		t.Fatalf("recall: %q %v", out, err)
	}
	out, err = m.Call("zoom", map[string]any{"id": float64(0), "n": float64(1)})
	if err != nil || !strings.Contains(out, "attic") {
		t.Fatalf("zoom: %q %v", out, err)
	}
	if out, err = m.Call("date", map[string]any{"id": float64(0)}); err != nil || out == "" {
		t.Fatalf("date: %q %v", out, err)
	}
	if _, err := m.Call("append", map[string]any{"text": "x"}); err == nil {
		t.Fatal("a write tool was answered")
	}
	names := []string{}
	for _, d := range m.Tools() {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "recall,zoom,date" {
		t.Fatalf("tools %v", names)
	}
}

// A child of the tree logs into its own branch of the parent's store and
// sees the view of its branch and of its parent; its tools read what it
// sees.
func TestAChildLogsIntoItsBranchAndSeesItsParent(t *testing.T) {
	data, store := flatFixture(t)
	vars := map[string]string{BranchVar: "sprig.c1", ParentVar: ParentStore}
	m, _, err := OpenHarness(harnessCfg(data, "work", vars))
	if err != nil || m == nil {
		t.Fatalf("open: %v", err)
	}
	before := msgCount(t, store)
	if err := m.LogTurn(context.Background(), TurnMsg{Role: "user", Text: "child task: count the ledgers", AtMs: 1000}); err != nil {
		t.Fatal(err)
	}
	if msgCount(t, store) != before {
		t.Fatal("a child's turn went into the store above it")
	}
	br := filepath.Join(store, BranchesDir, "sprig.c1")
	if got := lastMessages(t, br, 1)[0]; !strings.Contains(got.Text, "count the ledgers") {
		t.Fatalf("branch message %q", got.Text)
	}
	ctx := m.Context()
	if !strings.Contains(ctx, "count the ledgers") || !strings.Contains(ctx, "budget sheet lives in the attic") {
		t.Fatalf("the child does not see its branch and its parent: %q", ctx)
	}
	if out, err := m.Call("recall", map[string]any{"query": "attic"}); err != nil || !strings.Contains(out, "attic") {
		t.Fatalf("recall of the parent: %q %v", out, err)
	}
	// Without a parent marker the child sees only its branch.
	m2, _, err := OpenHarness(harnessCfg(data, "work", map[string]string{BranchVar: "sprig.c1"}))
	if err != nil {
		t.Fatal(err)
	}
	if ctx := m2.Context(); strings.Contains(ctx, "attic") || !strings.Contains(ctx, "count the ledgers") {
		t.Fatalf("a branch saw the store above it: %q", ctx)
	}
}

func TestTheContextIsBounded(t *testing.T) {
	big := "head line\n\n" + strings.Repeat("a view line that is long enough\n", ContextMax/16)
	got := boundContext(big)
	if len(got) > ContextMax {
		t.Fatalf("bounded text is %d bytes, over %d", len(got), ContextMax)
	}
	if !strings.HasPrefix(got, "head line\n") || !strings.HasSuffix(got, "long enough\n") {
		t.Fatalf("the head or the newest end was lost: %q ... %q", got[:40], got[len(got)-40:])
	}
	if s := "short"; boundContext(s) != s {
		t.Fatal("a short text changed")
	}
}
