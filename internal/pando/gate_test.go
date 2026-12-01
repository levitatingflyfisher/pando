package pando

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gatedSummarizer is a fake with a gate that opens for a set number of
// asks.
type gatedSummarizer struct {
	fakeSummarizer
	open  int
	asked atomic.Int32
}

func (g *gatedSummarizer) Proceed(context.Context) bool {
	return int(g.asked.Add(1)) <= g.open
}

func gateChat(t *testing.T, messages int) *Chat {
	t.Helper()
	c, err := Open(ctx, Config{Dir: filepath.Join(t.TempDir(), "work"), Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	long := strings.Repeat("word ", 300)
	for i := 0; i < messages; i++ {
		if _, err := c.Append(ctx, KindUser, long); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestTendStopsBeforeACallWhenTheGateSaysNo(t *testing.T) {
	c := gateChat(t, 4)
	before := c.Pending()
	g := &gatedSummarizer{}
	run := &tendRun{}
	if err := tendCalls(ctx, c, g, 0, run); err != nil {
		t.Fatalf("a closed gate is not an error: %v", err)
	}
	if g.compress+g.merge != 0 || c.Pending() != before || !run.gated {
		t.Fatalf("calls %d, pending %d of %d, gated %v", g.compress+g.merge, c.Pending(), before, run.gated)
	}
}

func TestTheGateIsAskedBeforeEveryCall(t *testing.T) {
	c := gateChat(t, 4)
	g := &gatedSummarizer{open: 2}
	if err := tendCalls(ctx, c, g, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	if g.compress+g.merge != 2 || g.asked.Load() != 3 {
		t.Fatalf("calls %d, asked %d", g.compress+g.merge, g.asked.Load())
	}
}

func TestTendRunsAsBeforeWithNoGate(t *testing.T) {
	c := gateChat(t, 2)
	if _, err := Tend(ctx, c, &fakeSummarizer{}, 0); err != nil || c.Pending() != 0 {
		t.Fatalf("err %v, pending %d", err, c.Pending())
	}
	m := &ModelSummarizer{}
	if !m.Proceed(ctx) {
		t.Fatal("a summarizer with no gate must proceed")
	}
}

// The follow loop goes again at once when nodes are due. A closed gate
// must send it to its normal interval, or it spins.
func TestFollowDoesNotSpinOnAClosedGate(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	writeTranscript(t, filepath.Join(proj, "s.jsonl"), liveLine("user", "u1", ts, bigText(300)))
	var log bytes.Buffer
	g := &gatedSummarizer{}
	o := &FollowOpts{Dir: dir, Log: &log, Summarizer: g, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	for i := 0; i < 2; i++ {
		_, built, more, err := FollowOnce(context.Background(), o)
		if err != nil || built || more {
			t.Fatalf("round %d: built %v, more %v, err %v", i, built, more, err)
		}
	}
	if g.asked.Load() == 0 {
		t.Fatal("the follow loop never asked the gate")
	}
	if strings.Contains(log.String(), "failed") {
		t.Fatalf("a closed gate was logged as a failure: %s", log.String())
	}
}
