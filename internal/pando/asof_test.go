package pando

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A shadow run replays a message some minutes after the old steward
// answered it, and Pando holds that answer by then. A scope with AsOf
// answers the view and recall only from what was logged before AsOf, so
// a draft cannot read the decision it is meant to make.

var asOfT = time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)

// asOfStore is a synthetic store: a fact at 09:00, fillers to 09:50, a
// lead's question at 10:00 (AsOf), the old steward's decision at 10:05,
// and fillers after, with a small view so merged lines span 10:00. A live
// branch has one line before 10:00 and one after. It returns the store
// dir and the id of the 10:00 message.
func asOfStore(t *testing.T) (string, int64) {
	t.Helper()
	dir, err := StoreDir(t.TempDir(), "work")
	if err != nil {
		t.Fatal(err)
	}
	clk := &testClock{t: asOfT.Add(-time.Hour)}
	c := openT(t, dir, &fakeSummarizer{}, clk, func(cfg *Config) { cfg.ViewMax, cfg.ViewMin = 400, 200 })
	at := func(d time.Duration, kind, text string) int64 {
		clk.t = asOfT.Add(d)
		return mustAppend(t, c, kind, text)[0]
	}
	at(-time.Hour, KindUser, "the backup disk is the blue one in the hall closet")
	for k := 1; k <= 5; k++ {
		at(time.Duration(k*10-60)*time.Minute, KindWork, fmt.Sprintf("filler before %d about the garden beds", k))
	}
	ask := at(0, KindWork, "keeper asks may I claim the card at 03:00")
	at(5*time.Minute, KindSteward, "zanzibar decision: no card claim from 02:00 to 06:00")
	for k := 1; k <= 5; k++ {
		at(time.Duration(5+k)*time.Minute, KindWork, fmt.Sprintf("filler after %d about the zanzibar ruling", k))
	}
	put := func(d time.Duration, text string) {
		b, err := EnsureBranch(dir, "payments", newClock().now)
		if err != nil {
			t.Fatal(err)
		}
		bc, err := Open(ctx, Config{Dir: b, Now: func() time.Time { return asOfT.Add(d) }})
		if err != nil {
			t.Fatal(err)
		}
		defer bc.Close()
		if _, err := bc.Append(ctx, KindUser, text); err != nil {
			t.Fatal(err)
		}
	}
	put(-30*time.Minute, "payments branch line before: the epub parser")
	put(7*time.Minute, "payments branch line after: zanzibar shelf")
	return dir, ask
}

var lineID = regexp.MustCompile(`(?m)^(\d+)\+(\d+)\|`)

func TestAsOfViewShowsNothingLoggedAtOrAfterItsTime(t *testing.T) {
	dir, ask := asOfStore(t)
	full, err := ToolViewScope(Scope{Store: dir, Dir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The test is only worth something if the full view has a merged line
	// that covers messages on both sides of AsOf.
	spans := false
	for _, m := range lineID.FindAllStringSubmatch(full, -1) {
		first, _ := strconv.ParseInt(m[1], 10, 64)
		n, _ := strconv.ParseInt(m[2], 10, 64)
		if n > 1 && first < ask && first+n-1 >= ask {
			spans = true
		}
	}
	if !spans || !strings.Contains(full, "zanzibar") {
		t.Fatalf("the fixture has no merged line across AsOf, or no later words:\n%s", full)
	}
	v, err := ToolViewScope(Scope{Store: dir, Dir: dir, AsOf: asOfT}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"zanzibar", "may I claim", "filler after"} {
		if strings.Contains(v, bad) {
			t.Fatalf("the as-of view holds %q:\n%s", bad, v)
		}
	}
	for _, m := range lineID.FindAllStringSubmatch(v, -1) {
		first, _ := strconv.ParseInt(m[1], 10, 64)
		n, _ := strconv.ParseInt(m[2], 10, 64)
		if first+n-1 >= ask {
			t.Fatalf("the as-of view shows node %s+%s, which reaches message %d:\n%s", m[1], m[2], ask, v)
		}
	}
	// The cut line 0+8 gives way to the built nodes below it that are
	// wholly before AsOf: the view keeps its summaries.
	for _, want := range []string{"\n0+4|", "\n4+2|", "backup disk", "filler before 5", "payments branch line before",
		"2026-11-18T10:00:00Z"} {
		if !strings.Contains(v, want) {
			t.Fatalf("the as-of view lacks %q:\n%s", want, v)
		}
	}
}

func TestAsOfRecallFindsTheEarlierFactAndNotTheLaterDecision(t *testing.T) {
	dir, _ := asOfStore(t)
	full, err := ToolRecallScope(Scope{Store: dir, Dir: dir}, map[string]any{"query": "zanzibar card claim decision"})
	if err != nil || !strings.Contains(full, "zanzibar") {
		t.Fatalf("the full recall must find the decision: %q %v", full, err)
	}
	sc := Scope{Store: dir, Dir: dir, AsOf: asOfT}
	r, err := ToolRecallScope(sc, map[string]any{"query": "zanzibar card claim decision", "k": float64(32)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r, "zanzibar") || strings.Contains(r, "may I claim") {
		t.Fatalf("the as-of recall reaches past its time:\n%s", r)
	}
	r, err = ToolRecallScope(sc, map[string]any{"query": "backup disk blue closet"})
	if err != nil || !strings.Contains(r, "the backup disk is the blue one") {
		t.Fatalf("the as-of recall lost the 09:00 fact: %q %v", r, err)
	}
	if !strings.Contains(r, "searched: the store \"work\" and its 1 branch (7 messages, ") {
		t.Fatalf("the searched line counts what was before AsOf only:\n%s", r)
	}
}

// A message whose stamp is in the same second as AsOf is not before it:
// the stamp is cut to the second, so it may be later than AsOf.
func TestAsOfHidesTheSameSecond(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "work")
	clk := &testClock{t: asOfT}
	c := openT(t, dir, &fakeSummarizer{}, clk, nil)
	mustAppend(t, c, KindUser, "said in the same second")
	sc := Scope{Store: dir, Dir: dir, AsOf: asOfT.Add(900 * time.Millisecond)}
	v, err := ToolViewScope(sc, nil)
	if err != nil || strings.Contains(v, "same second") {
		t.Fatalf("view %q %v", v, err)
	}
	r, err := ToolRecallScope(sc, map[string]any{"query": "same second"})
	if err != nil || strings.Contains(r, "same second") {
		t.Fatalf("recall %q %v", r, err)
	}
	sc.AsOf = asOfT.Add(time.Second)
	if r, _ := ToolRecallScope(sc, map[string]any{"query": "same second"}); !strings.Contains(r, "same second") {
		t.Fatalf("a second later it is before: %q", r)
	}
}
