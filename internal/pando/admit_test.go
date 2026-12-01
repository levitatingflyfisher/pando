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

// admitSummarizer is a fake whose admission says yes for a set number of
// asks.
type admitSummarizer struct {
	fakeSummarizer
	open  int
	asked atomic.Int32
}

func (g *admitSummarizer) Proceed(context.Context) bool {
	return int(g.asked.Add(1)) <= g.open
}

func admitChat(t *testing.T, messages int) *Chat {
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

func TestTendStopsBeforeACallWhenAdmissionSaysNo(t *testing.T) {
	c := admitChat(t, 4)
	before := c.Pending()
	g := &admitSummarizer{}
	run := &tendRun{}
	if err := tendCalls(ctx, c, g, 0, run); err != nil {
		t.Fatalf("a refused admission is not an error: %v", err)
	}
	if g.compress+g.merge != 0 || c.Pending() != before || !run.held {
		t.Fatalf("calls %d, pending %d of %d, held %v", g.compress+g.merge, c.Pending(), before, run.held)
	}
}

func TestAdmissionIsAskedBeforeEveryCall(t *testing.T) {
	c := admitChat(t, 4)
	g := &admitSummarizer{open: 2}
	if err := tendCalls(ctx, c, g, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	if g.compress+g.merge != 2 || g.asked.Load() != 3 {
		t.Fatalf("calls %d, asked %d", g.compress+g.merge, g.asked.Load())
	}
}

func TestTendRunsAsBeforeWithNoAdmission(t *testing.T) {
	c := admitChat(t, 2)
	if _, err := Tend(ctx, c, &fakeSummarizer{}, 0); err != nil || c.Pending() != 0 {
		t.Fatalf("err %v, pending %d", err, c.Pending())
	}
	m := &ModelSummarizer{}
	if !m.Proceed(ctx) {
		t.Fatal("a summarizer with no Admit must proceed")
	}
}

// The follow loop goes again at once when nodes are due. A refused admission
// must send it to its normal interval, or it spins.
func TestFollowDoesNotSpinWhenHeld(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	writeTranscript(t, filepath.Join(proj, "s.jsonl"), liveLine("user", "u1", ts, bigText(300)))
	var log bytes.Buffer
	g := &admitSummarizer{}
	o := &FollowOpts{Dir: dir, Log: &log, Summarizer: g, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	for i := 0; i < 2; i++ {
		_, built, more, err := FollowOnce(context.Background(), o)
		if err != nil || built || more {
			t.Fatalf("round %d: built %v, more %v, err %v", i, built, more, err)
		}
	}
	if g.asked.Load() == 0 {
		t.Fatal("the follow loop never asked for admission")
	}
	if strings.Contains(log.String(), "failed") {
		t.Fatalf("a refused admission was logged as a failure: %s", log.String())
	}
}
