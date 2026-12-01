package pando

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// longStore is a store with n long messages (each needs the model) and a
// branch with one.
func longStore(t *testing.T, n int) (data, store string) {
	t.Helper()
	data = t.TempDir()
	var lines []string
	for i := 0; i < n; i++ {
		lines = append(lines, "message "+string(rune('a'+i))+" "+bigText(300))
	}
	store = seedStore(t, data, "work", lines...)
	d, err := EnsureBranch(store, "trefoil", newClock().now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, Config{Dir: d, Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Append(ctx, KindUser, "echo "+bigText(300)); err != nil {
		t.Fatal(err)
	}
	b.Close()
	return data, store
}

// The long run builds the pending nodes of the store and its branches,
// and holds no lock while the model runs: a hook can save the chat.
func TestTendLongBuildsTheStoreAndItsBranchesAndHoldsNoLockDuringACall(t *testing.T) {
	_, store := longStore(t, 4)
	p := &lockProbe{dir: store}
	var kept []string
	res, err := TendLong(ctx, LongOpts{Dir: store, S: p, Now: newClock().now,
		Keep: func(rel string, j Job, line string) { kept = append(kept, rel+j.ID.Name()) }})
	if err != nil || res.Stopped != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Pending != 0 || res.Built == 0 || res.Calls != int(p.calls.Load()) {
		t.Fatalf("%+v, calls %d", res, p.calls.Load())
	}
	if n := p.blocked.Load(); n != 0 {
		t.Fatalf("a hook was locked out during %d model calls", n)
	}
	if len(kept) != res.Calls || !strings.HasPrefix(kept[len(kept)-1], "branches/trefoil/") {
		t.Fatalf("kept %v for %d calls", kept, res.Calls)
	}
}

// The cap ends the run; the rest waits for the next run.
func TestTendLongStopsAtItsCap(t *testing.T) {
	_, store := longStore(t, 4)
	fs := &fakeSummarizer{}
	res, err := TendLong(ctx, LongOpts{Dir: store, S: fs, Now: newClock().now, MaxCalls: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || fs.compress+fs.merge != 2 || res.Pending == 0 || !strings.Contains(res.Stopped, "cap of 2 model calls") {
		t.Fatalf("%+v", res)
	}
}

// timeoutSummarizer times out on its first call and answers after.
type timeoutSummarizer struct {
	fakeSummarizer
	n atomic.Int32
}

func (s *timeoutSummarizer) Compress(c context.Context, m Message, limit int) (string, error) {
	if s.n.Add(1) == 1 {
		return "", ErrTimedOut
	}
	return s.fakeSummarizer.Compress(c, m, limit)
}

// A call past its wall time delays its node, never clips it; the run goes
// on with the next store.
func TestTendLongTimeoutDelaysTheNodeAndGoesOn(t *testing.T) {
	_, store := longStore(t, 2)
	s := &timeoutSummarizer{}
	res, err := TendLong(ctx, LongOpts{Dir: store, S: s, Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	c, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	// The run says a node failed, so a drain under Restart=on-failure starts
	// again and the node is not left until the next night.
	if res.Failed != 1 || c.Pending() == 0 || c.ClippedCount() != 0 || !strings.Contains(res.Stopped, "1 model call failed") {
		t.Fatalf("%+v pending %d clipped %d", res, c.Pending(), c.ClippedCount())
	}
	b, _ := OpenReadOnly(SubStores(store)[0].Dir)
	if b == nil || b.Pending() != 0 {
		t.Fatal("the run did not go on to the branch")
	}
}

// A store another writer keeps past the lock wait is skipped, and the run
// says so: it does not end as if the backlog were built. A drain under
// Restart=on-failure ended with exit 0 here and was not started again.
func TestTendLongSaysWhenAnotherWriterKeptAStore(t *testing.T) {
	_, store := longStore(t, 2)
	defer holdLock(t, store)()
	res, err := TendLong(ctx, LongOpts{Dir: store, S: &fakeSummarizer{}, Now: newClock().now, LockWait: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending == 0 || !strings.Contains(res.Stopped, "another process kept a store open") {
		t.Fatalf("%+v", res)
	}
	b, _ := OpenReadOnly(SubStores(store)[0].Dir)
	if b == nil || b.Pending() != 0 {
		t.Fatal("the run did not go on to the branch")
	}
}

// waitingSummarizer has an admission that waits; it never admits.
type waitingSummarizer struct {
	fakeSummarizer
	waited time.Duration
}

func (w *waitingSummarizer) Proceed(context.Context) bool { return false }
func (w *waitingSummarizer) ProceedWait(_ context.Context, d time.Duration) bool {
	w.waited = d
	return false
}

// The long run waits in the queue for the card, and past the wait it ends
// with a plain reason; nothing is clipped.
func TestTendLongWaitsForTheCardAndSaysWhenItGivesUp(t *testing.T) {
	_, store := longStore(t, 2)
	w := &waitingSummarizer{}
	res, err := TendLong(ctx, LongOpts{Dir: store, S: w, Now: newClock().now, CardWait: 7 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if w.waited != 7*time.Minute || res.Stopped != "the card stayed busy for 7m0s" || res.Calls != 0 {
		t.Fatalf("%+v waited %s", res, w.waited)
	}
}

// `tend --wait --keep-pairs` builds everything, keeps each (source, line)
// pair in a file under the data home, readable by the owner only, and
// prints counts, never chat text.
func TestTendWaitKeepsPairsUnderTheDataHomeAndPrintsCountsOnly(t *testing.T) {
	data, store := longStore(t, 2)
	var out, errs strings.Builder
	env := CLIEnv{Out: &out, Err: &errs, Now: newClock().now, Getenv: func(string) string { return "" },
		NewSummarizer: func(string) (Summarizer, error) { return &fakeSummarizer{}, nil }}
	code := Run([]string{"--data-dir", data, "tend", "--profile", "g", "--wait", "--keep-pairs"}, env)
	if code != 0 || !strings.Contains(out.String(), "pending: 0") {
		t.Fatalf("%d %q %q", code, out.String(), errs.String())
	}
	if strings.Contains(out.String()+errs.String(), "word word") {
		t.Fatalf("chat text was printed: %q %q", out.String(), errs.String())
	}
	path := filepath.Join(data, "pando", "pairs", "work.jsonl")
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st, err)
	}
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var first struct{ Store, Branch, Node, Op, Source, Line string }
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first.Store != "work" || first.Op != "compress" ||
		!strings.HasPrefix(first.Source, "message a word") || !strings.HasPrefix(first.Line, "c message a") {
		t.Fatalf("%v %+v", err, first)
	}
	if !strings.Contains(string(b), `"branch":"trefoil"`) {
		t.Fatalf("no branch pair: %s", b)
	}
	_ = store
	code = Run([]string{"--data-dir", data, "tend", "--profile", "g", "--keep-pairs"}, env)
	if code != 2 {
		t.Fatalf("--keep-pairs without --wait: %d", code)
	}
}

// multiBranchStore seeds a root store and named branches, each with n long
// messages tagged with the store name so tests can tell which store a call
// belongs to.
func multiBranchStore(t *testing.T, branches []string, n int) (data, store string) {
	t.Helper()
	data = t.TempDir()
	clk := newClock()
	var rootLines []string
	for i := 0; i < n; i++ {
		rootLines = append(rootLines, fmt.Sprintf("store:root msg-%d %s", i, bigText(300)))
	}
	store = seedStore(t, data, "work", rootLines...)
	for _, br := range branches {
		d, err := EnsureBranch(store, br, clk.now)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Open(ctx, Config{Dir: d, Now: clk.now})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if _, err := b.Append(ctx, KindUser, fmt.Sprintf("store:%s msg-%d %s", br, i, bigText(300))); err != nil {
				t.Fatal(err)
			}
		}
		b.Close()
	}
	return data, store
}

// TendLong with Workers > 1 drains independent SubStores concurrently while
// keeping strict single-writer sequential order inside every Chat so cutNodes
// is always empty and view.json stays intact.
func TestTendLongWorkersShardsAcrossSubStoresConcurrentlyAndPreservesPerChatOrder(t *testing.T) {
	_, store := multiBranchStore(t, []string{"alpha", "beta", "gamma"}, 4)

	var (
		mu             sync.Mutex
		inflight       int
		maxInflight    int
		activePerStore = map[string]int{}
		overlapPerChat bool
		leafSeq        = map[string][]int64{}
	)
	storeOf := func(text string) string {
		if i := strings.Index(text, "store:"); i >= 0 {
			rest := text[i+len("store:"):]
			if sp := strings.IndexByte(rest, ' '); sp > 0 {
				return rest[:sp]
			}
		}
		return "unknown"
	}

	ms := &ModelSummarizer{
		Call: func(_ context.Context, system, prompt string) (string, CallUsage, error) {
			st := storeOf(prompt)
			mu.Lock()
			inflight++
			if inflight > maxInflight {
				maxInflight = inflight
			}
			activePerStore[st]++
			if activePerStore[st] > 1 {
				overlapPerChat = true
			}
			mu.Unlock()

			time.Sleep(15 * time.Millisecond)

			mu.Lock()
			activePerStore[st]--
			inflight--
			mu.Unlock()
			return fmt.Sprintf("summary for %s", st), CallUsage{Stop: "stop"}, nil
		},
	}

	var kept []string
	var progCount int
	res, err := TendLong(ctx, LongOpts{
		Dir:     store,
		S:       ms,
		Workers: 4,
		Now:     newClock().now,
		Progress: func(_ NodeID, _ time.Duration, _ int) {
			progCount++
		},
		Keep: func(rel string, j Job, _ string) {
			kept = append(kept, rel+j.ID.Name())
			if j.ID.L == 0 {
				leafSeq[rel] = append(leafSeq[rel], j.ID.I)
			}
		},
	})
	if err != nil || res.Stopped != "" {
		t.Fatalf("TendLong workers: %+v err=%v", res, err)
	}
	if res.Pending != 0 || res.Built == 0 || res.Calls != ms.CallsMade() {
		t.Fatalf("counts mismatch: res=%+v callsMade=%d", res, ms.CallsMade())
	}
	if maxInflight < 2 {
		t.Fatalf("expected concurrent SubStore draining, maxInflight=%d", maxInflight)
	}
	if overlapPerChat {
		t.Fatal("two workers processed the same SubStore concurrently")
	}
	// Verify every SubStore processed leaves strictly in ascending index order
	// and has zero cutNodes and a complete view.json.
	allStores := append([]SubStore{{Rel: "", Dir: store}}, SubStores(store)...)
	for _, ss := range allStores {
		seq := leafSeq[ss.Rel]
		if len(seq) != 4 {
			t.Fatalf("store %q leaf count %d (%v)", ss.Rel, len(seq), seq)
		}
		for i, got := range seq {
			if got != int64(i) {
				t.Fatalf("store %q built leaves out of order: %v", ss.Rel, seq)
			}
		}
		c, err := OpenReadOnly(ss.Dir)
		if err != nil {
			t.Fatalf("OpenReadOnly(%s): %v", ss.Dir, err)
		}
		if c.Pending() != 0 || c.NotInView() != 0 || len(c.cutNodes()) != 0 {
			t.Fatalf("store %q inconsistent: pending=%d notInView=%d cut=%v",
				ss.Rel, c.Pending(), c.NotInView(), c.cutNodes())
		}
		c.Close()
	}
	if len(kept) != res.Calls || progCount != res.Calls {
		t.Fatalf("callbacks mismatch: kept=%d prog=%d calls=%d", len(kept), progCount, res.Calls)
	}
}

// MaxCalls is respected under Workers > 1 without double-counting CallsMade().
func TestTendLongWorkersRespectsMaxCallsAndStopsCleanly(t *testing.T) {
	_, store := multiBranchStore(t, []string{"alpha", "beta", "gamma"}, 3)
	ms := &ModelSummarizer{
		Call: func(context.Context, string, string) (string, CallUsage, error) {
			time.Sleep(10 * time.Millisecond)
			return "concise summary line", CallUsage{Stop: "stop"}, nil
		},
	}
	res, err := TendLong(ctx, LongOpts{
		Dir:      store,
		S:        ms,
		Workers:  4,
		MaxCalls: 3,
		Now:      newClock().now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 3 || ms.CallsMade() != 3 {
		t.Fatalf("want exactly 3 calls, got res.Calls=%d CallsMade=%d (%+v)", res.Calls, ms.CallsMade(), res)
	}
	if res.Pending == 0 || !strings.Contains(res.Stopped, "cap of 3 model calls") {
		t.Fatalf("unexpected stop: %+v", res)
	}
}

// Two consecutive failures stop a multi-worker TendLong cleanly.
func TestTendLongWorkersStopsOnTwoConsecutiveFailures(t *testing.T) {
	_, store := multiBranchStore(t, []string{"alpha", "beta", "gamma"}, 2)
	ms := &ModelSummarizer{
		Call: func(context.Context, string, string) (string, CallUsage, error) {
			return "", CallUsage{}, errors.New("provider unavailable")
		},
	}
	res, err := TendLong(ctx, LongOpts{
		Dir:     store,
		S:       ms,
		Workers: 3,
		Now:     newClock().now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed < longFailStop || !strings.Contains(res.Stopped, "failed") {
		t.Fatalf("expected failure stop: %+v", res)
	}
}

// CLI flag validation and execution for --workers on tend and tend --wait.
func TestTendWorkersCLIFlagValidationAndExecution(t *testing.T) {
	data, _ := multiBranchStore(t, []string{"alpha", "beta"}, 2)
	runWith := func(args ...string) (int, string, string) {
		var out, errs strings.Builder
		env := CLIEnv{
			Out: &out, Err: &errs, Now: newClock().now,
			Getenv: func(string) string { return "" },
			NewSummarizer: func(string) (Summarizer, error) {
				return &ModelSummarizer{
					Call: func(context.Context, string, string) (string, CallUsage, error) {
						return "ok line", CallUsage{Stop: "stop"}, nil
					},
				}, nil
			},
		}
		code := Run(append([]string{"--data-dir", data}, args...), env)
		return code, out.String(), errs.String()
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tend", "--profile", "p", "--workers", "0"}, "--workers needs a number above 0"},
		{[]string{"status", "--workers", "2"}, "--workers goes with tend"},
		{[]string{"tend", "--profile", "p", "--redo-clipped", "--workers", "2"}, "--workers goes with tend"},
	} {
		code, _, errs := runWith(tc.args...)
		if code != 2 || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: code=%d errs=%q", tc.args, code, errs)
		}
	}

	code, out, errs := runWith("tend", "--profile", "p", "--wait", "--workers", "3", "--keep-pairs")
	if code != 0 || !strings.Contains(out, "pending: 0") {
		t.Fatalf("tend --wait --workers 3: code=%d out=%q errs=%q", code, out, errs)
	}

	// Also verify plain `tend --workers 2` (without --wait) on a fresh store.
	data2, _ := multiBranchStore(t, []string{"alpha", "beta"}, 2)
	var out2, errs2 strings.Builder
	env2 := CLIEnv{
		Out: &out2, Err: &errs2, Now: newClock().now,
		Getenv: func(string) string { return "" },
		NewSummarizer: func(string) (Summarizer, error) {
			return &ModelSummarizer{
				Call: func(context.Context, string, string) (string, CallUsage, error) {
					return "ok line", CallUsage{Stop: "stop"}, nil
				},
			}, nil
		},
	}
	code2 := Run([]string{"--data-dir", data2, "tend", "--profile", "p", "--workers", "2"}, env2)
	if code2 != 0 || !strings.Contains(out2.String(), "pending: 0") {
		t.Fatalf("tend --workers 2: code=%d out=%q errs=%q", code2, out2.String(), errs2.String())
	}
}
