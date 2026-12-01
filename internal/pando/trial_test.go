package pando

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModel is a summary model for the trial: each call returns what reply
// says, and counts.
type fakeModel struct {
	mu    sync.Mutex
	calls int
	reply func(ctx context.Context, n int) (string, CallUsage, error)
}

func (f *fakeModel) summarizer(timeout time.Duration) func(string) (Summarizer, error) {
	return func(profile string) (Summarizer, error) {
		return &ModelSummarizer{Timeout: timeout, Setup: "profile " + profile + ": wire openai, local, max_tokens none sent, thinking unset, wall time " + timeout.String(),
			Call: func(ctx context.Context, system, prompt string) (string, CallUsage, error) {
				f.mu.Lock()
				f.calls++
				n := f.calls
				f.mu.Unlock()
				return f.reply(ctx, n)
			}}, nil
	}
}

func trialRun(t *testing.T, data string, m *fakeModel, timeout time.Duration, args ...string) (int, string, string) {
	t.Helper()
	var out, errs strings.Builder
	env := CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errs, DataHome: data, Now: newClock().now,
		NewSummarizer: m.summarizer(timeout)}
	code := Run(append([]string{"--data-dir", data}, args...), env)
	return code, out.String(), errs.String()
}

type trialFile struct {
	Setup   string `json:"setup"`
	Stopped string `json:"stopped"`
	Nodes   []struct {
		ID      string  `json:"id"`
		Level   int     `json:"level"`
		Seconds float64 `json:"seconds"`
		Calls   int     `json:"calls"`
		Stop    string  `json:"stop"`
		Server  string  `json:"server_stop"`
		Bytes   int     `json:"bytes"`
		Cap     int     `json:"cap"`
		Clipped bool    `json:"clipped"`
		IDs     [2]int  `json:"ids"`
		Dates   [2]int  `json:"dates"`
		Numbers [2]int  `json:"numbers"`
	} `json:"nodes"`
	Totals map[string]any `json:"totals"`
}

func readTrial(t *testing.T, path string) trialFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r trialFile
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// The trial builds nodes in memory with the profile's own summarizer and
// writes nothing to the store: every file is byte-identical after, and no
// file is added. The report holds counts per node; stdout holds numbers.
func TestTrialBuildsInMemoryAndLeavesTheStoreByteIdentical(t *testing.T) {
	data, store := pendingFixture(t)
	before := snapshot(t, store)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) {
		return "short line", CallUsage{Stop: "stop"}, nil
	}}
	rep := filepath.Join(t.TempDir(), "r.json")
	pairs := filepath.Join(t.TempDir(), "p.json")
	code, out, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--trial", "4", "--report", rep, "--pairs", pairs)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	after := snapshot(t, store)
	if len(after) != len(before) {
		t.Fatalf("files before %d, after %d", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Fatalf("%s changed", p)
		}
	}
	r := readTrial(t, rep)
	if len(r.Nodes) != 4 || r.Stopped != "" || !strings.HasPrefix(r.Setup, "profile g:") {
		t.Fatalf("%+v", r)
	}
	for _, n := range r.Nodes {
		if n.Stop != "stop" || n.Server != "stop" || n.Calls != 1 || n.Bytes != len("short line") || n.Clipped || n.Cap == 0 {
			t.Fatalf("%+v", n)
		}
	}
	if r.Nodes[3].Level != 1 {
		t.Fatalf("the last pick is a parent: %+v", r.Nodes)
	}
	if r.Totals["nodes"] != 4.0 || r.Totals["ok"] != 4.0 {
		t.Fatalf("%v", r.Totals)
	}
	for _, word := range []string{"short line", "alpha", "word"} {
		if strings.Contains(out+errs, word) {
			t.Fatalf("stdout and stderr must hold no chat text: %q %q", out, errs)
		}
	}
	pb, err := os.ReadFile(pairs)
	if err != nil || !strings.Contains(string(pb), "short line") {
		t.Fatalf("the pairs file holds the lines: %v %q", err, pb)
	}
}

// Preflight: the first node's reply decides. Empty, cut at the token
// limit, or past the wall time: the trial stops after one node, names the
// resolved setup and the stop reason, and exits 1.
func TestTrialPreflightStopsAfterOneNodeOnABadReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(context.Context, int) (string, CallUsage, error)
	}{
		{"empty", func(context.Context, int) (string, CallUsage, error) { return "", CallUsage{Stop: "stop"}, nil }},
		{"length", func(context.Context, int) (string, CallUsage, error) { return "", CallUsage{Stop: "length"}, nil }},
		{"timeout", func(ctx context.Context, _ int) (string, CallUsage, error) {
			<-ctx.Done() // a real call ends when its context does
			return "", CallUsage{}, ctx.Err()
		}},
	} {
		data, store := pendingFixture(t)
		before := snapshot(t, store)
		m := &fakeModel{reply: tc.reply}
		rep := filepath.Join(t.TempDir(), "r.json")
		code, out, errs := trialRun(t, data, m, 100*time.Millisecond, "tend", "--profile", "g", "--trial", "4", "--report", rep)
		if code != 1 || !strings.Contains(errs, "stop reason "+tc.name) || !strings.Contains(errs, "profile g: wire openai") ||
			!strings.Contains(errs, "max_tokens none sent") {
			t.Fatalf("%s: %d %q %q", tc.name, code, out, errs)
		}
		if m.calls != 1 {
			t.Fatalf("%s: the preflight spends one call, not %d", tc.name, m.calls)
		}
		r := readTrial(t, rep)
		if len(r.Nodes) != 1 || r.Nodes[0].Stop != tc.name || r.Stopped == "" {
			t.Fatalf("%s: %+v", tc.name, r)
		}
		for p, b := range snapshot(t, store) {
			if before[p] != b {
				t.Fatalf("%s: %s changed", tc.name, p)
			}
		}
	}
}

// A line that comes with a length stop is cut mid-sentence: it is the same
// failure, and the preflight stops on it too.
func TestTrialPreflightStopsOnALineCutAtTheTokenLimit(t *testing.T) {
	data, _ := pendingFixture(t)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) {
		return "half a li", CallUsage{Stop: "length"}, nil
	}}
	rep := filepath.Join(t.TempDir(), "r.json")
	code, _, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--trial", "3", "--report", rep)
	if code != 1 || !strings.Contains(errs, "stop reason length") || m.calls != 1 {
		t.Fatalf("%d %q %d", code, errs, m.calls)
	}
}

func TestTrialFlags(t *testing.T) {
	data, _ := pendingFixture(t)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) { return "x", CallUsage{}, nil }}
	rep := filepath.Join(t.TempDir(), "r.json")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tend", "--trial", "2", "--profile", "g"}, "--trial needs --report FILE"},
		{[]string{"tend", "--trial", "2", "--report", rep}, "--trial needs --profile NAME"},
		{[]string{"status", "--trial", "2"}, "--trial goes with tend"},
		{[]string{"tend", "--profile", "g", "--report", rep}, "--report and --pairs go with tend --trial"},
		{[]string{"tend", "--profile", "g", "--trial", "2", "--report", rep, "--dry-run"}, "--trial excludes --dry-run"},
		{[]string{"tend", "--profile", "g", "--trial", "0", "--report", rep}, "--trial needs a number above 0"},
		{[]string{"tend", "--profile", "g", "--trial", "2", "--report", filepath.Join(data, "r.json")}, "inside the data home"},
	} {
		code, _, errs := trialRun(t, data, m, time.Second, tc.args...)
		if code == 0 || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: %d %q", tc.args, code, errs)
		}
	}
}

// --show-profile prints the resolved setup line and calls no model.
func TestShowProfilePrintsTheSetupAndCallsNoModel(t *testing.T) {
	data, _ := pendingFixture(t)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) { return "x", CallUsage{}, nil }}
	code, out, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--show-profile")
	if code != 0 || !strings.HasPrefix(out, "profile g: wire openai") || m.calls != 0 {
		t.Fatalf("%d %q %q %d", code, out, errs, m.calls)
	}
}

// The kept counts: ids (commit hex, cmd-, board-), dates and numbers of the
// source that the line keeps. deadbeef has no digit, so it is a word.
func TestTrialKeptCounts(t *testing.T) {
	src := "commit 3a344256 ran cmd-9f2e and board-0042 on 2026-11-21 and 3 Nov, 42 nodes in 1.5 s; deadbeef words"
	line := "3a344256 ran board-0042 on 3 Nov, 42 nodes"
	k := keptOf(src, line)
	if k.IDs != [2]int{3, 2} || k.Dates != [2]int{2, 1} || k.Numbers != [2]int{2, 1} {
		t.Fatalf("%+v", k)
	}
}

// The trial measures the ids and dates kept on the whole line, header and
// content, as a reader sees it, and on the content part alone.
func TestTrialMeasuresTheWholeLineAndTheContent(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "fixed in ad687e9a for board-0241, due 2026-11-20 "+bigText(300))
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) {
		return "short line", CallUsage{Stop: "stop"}, nil
	}}
	rep := filepath.Join(t.TempDir(), "r.json")
	code, out, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--trial", "1", "--report", rep)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	b, _ := os.ReadFile(rep)
	var r struct {
		Nodes []struct {
			IDs          [2]int `json:"ids"`
			Dates        [2]int `json:"dates"`
			ContentIDs   [2]int `json:"content_ids"`
			ContentDates [2]int `json:"content_dates"`
			HeaderBytes  int    `json:"header_bytes"`
		} `json:"nodes"`
		Totals struct {
			IDs        [2]int `json:"ids"`
			ContentIDs [2]int `json:"content_ids"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(b, &r); err != nil || len(r.Nodes) != 1 {
		t.Fatalf("%v %s", err, b)
	}
	n := r.Nodes[0]
	if n.IDs != [2]int{2, 2} || n.Dates != [2]int{1, 1} || n.ContentIDs != [2]int{2, 0} || n.ContentDates != [2]int{1, 0} || n.HeaderBytes == 0 {
		t.Fatalf("%+v", n)
	}
	if r.Totals.IDs != [2]int{2, 2} || r.Totals.ContentIDs != [2]int{2, 0} {
		t.Fatalf("totals %+v", r.Totals)
	}
	if !strings.Contains(out, "content ids 0/2") {
		t.Fatalf("stdout: %q", out)
	}
}

// Each node of the report says, per step, the bytes of its source before
// and after the code pre-pass; the totals add them up.
func TestTrialReportsTheBytesThePrePassCut(t *testing.T) {
	data := t.TempDir()
	var block []string
	for i := 0; i < 40; i++ {
		block = append(block, fmt.Sprintf("tool output line %d of the build", i))
	}
	src := "the build said:\n```\n" + strings.Join(block, "\n") + "\n```\nit passed"
	seedStore(t, data, "work", src)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) {
		return "short line", CallUsage{Stop: "stop"}, nil
	}}
	rep := filepath.Join(t.TempDir(), "r.json")
	if code, out, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--trial", "1", "--report", rep); code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	b, _ := os.ReadFile(rep)
	var r struct {
		Nodes []struct {
			Op          string `json:"op"`
			SourceBytes int    `json:"source_bytes"`
			ModelBytes  int    `json:"model_bytes"`
		} `json:"nodes"`
		Totals struct {
			SourceBytes int `json:"source_bytes"`
			ModelBytes  int `json:"model_bytes"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(b, &r); err != nil || len(r.Nodes) != 1 {
		t.Fatalf("%v %s", err, b)
	}
	n := r.Nodes[0]
	if n.Op != "compress" || n.SourceBytes != len(src) || n.ModelBytes != len(prePass(src)) || n.ModelBytes >= n.SourceBytes {
		t.Fatalf("%+v (source %d)", n, len(src))
	}
	if r.Totals.SourceBytes != n.SourceBytes || r.Totals.ModelBytes != n.ModelBytes {
		t.Fatalf("totals %+v", r.Totals)
	}
}

// The report counts the re-asks apart: a node whose first try is too long
// and whose re-ask fits has calls 2, reasks 1 and its re-ask seconds; the
// totals and stdout carry the same.
func TestTrialReportShowsTheReAsks(t *testing.T) {
	data, _ := pendingFixture(t)
	m := &fakeModel{reply: func(_ context.Context, n int) (string, CallUsage, error) {
		if n%2 == 1 {
			return strings.Repeat("x", 2000), CallUsage{Stop: "stop"}, nil
		}
		time.Sleep(5 * time.Millisecond)
		return "short line", CallUsage{Stop: "stop"}, nil
	}}
	rep := filepath.Join(t.TempDir(), "r.json")
	code, out, errs := trialRun(t, data, m, time.Second, "tend", "--profile", "g", "--trial", "3", "--report", rep)
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	b, _ := os.ReadFile(rep)
	var r struct {
		Format int `json:"format"`
		Nodes  []struct {
			Calls        int     `json:"calls"`
			Reasks       int     `json:"reasks"`
			Seconds      float64 `json:"seconds"`
			ReaskSeconds float64 `json:"reask_seconds"`
		} `json:"nodes"`
		Totals struct {
			Calls        int     `json:"calls"`
			Reasks       int     `json:"reasks"`
			ReaskSeconds float64 `json:"reask_seconds"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(b, &r); err != nil || len(r.Nodes) != 3 || r.Format != 2 {
		t.Fatalf("%v %s", err, b)
	}
	for _, n := range r.Nodes {
		if n.Calls != 2 || n.Reasks != 1 || n.ReaskSeconds < 0.004 || n.ReaskSeconds > n.Seconds {
			t.Fatalf("%+v", n)
		}
	}
	if r.Totals.Calls != 6 || r.Totals.Reasks != 3 || r.Totals.ReaskSeconds < 0.012 {
		t.Fatalf("totals %+v", r.Totals)
	}
	if !strings.Contains(out, "calls 6 (re-asks 3, ") {
		t.Fatalf("stdout %q", out)
	}
}

// stratifiedFixture builds a store with ready leaves and merges across the
// root store and two branches, including both level-1 and level-2 merges.
func stratifiedFixture(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	clk := newClock()
	// Root: 8 long messages. Tend 6 nodes (leaves 0,1, parent 0+2, leaves 2,3,
	// parent 2+2) so parent 0+4 (level 2) is ready, plus leaves 4..7 waiting.
	var rootLines []string
	for i := 0; i < 8; i++ {
		rootLines = append(rootLines, fmt.Sprintf("root-%d %s", i, bigText(300)))
	}
	store = seedStore(t, data, "work", rootLines...)
	c, err := Open(ctx, Config{Dir: store, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := Tend(ctx, c, fullLines{300}, 6); err != nil || n != 6 {
		t.Fatalf("root tend: built=%d err=%v", n, err)
	}
	c.Close()

	// Two branches: each has 4 long messages with first 2 leaves tended so
	// level-1 merge (0+2) and leaves (2+1, 3+1) are ready.
	for _, br := range []string{"alpha", "beta"} {
		d, err := EnsureBranch(store, br, clk.now)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Open(ctx, Config{Dir: d, Now: clk.now})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 4; i++ {
			if _, err := b.Append(ctx, KindUser, fmt.Sprintf("%s-%d %s", br, i, bigText(300))); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := Tend(ctx, b, fullLines{300}, 2); err != nil || n != 2 {
			t.Fatalf("branch %s tend: built=%d err=%v", br, n, err)
		}
		b.Close()
	}
	return data, store
}

// --trial-stratified samples deterministically across root and every branch,
// covering level-0 leaves and higher-level merges while leaving the store
// byte-identical.
func TestTrialStratifiedCoversRootBranchesAndMergeLevels(t *testing.T) {
	data, store := stratifiedFixture(t)
	before := snapshot(t, store)

	runOnce := func(name string) (trialFile, bool) {
		m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) {
			return "concise summary", CallUsage{Stop: "stop"}, nil
		}}
		rep := filepath.Join(t.TempDir(), name+".json")
		code, out, errs := trialRun(t, data, m, time.Second,
			"tend", "--profile", "p", "--trial-stratified", "9", "--report", rep)
		if code != 0 {
			t.Fatalf("stratified trial %s: %d %q %q", name, code, out, errs)
		}
		b, err := os.ReadFile(rep)
		if err != nil {
			t.Fatal(err)
		}
		var meta struct {
			Stratified bool `json:"stratified"`
		}
		_ = json.Unmarshal(b, &meta)
		return readTrial(t, rep), meta.Stratified
	}

	r1, s1 := runOnce("run1")
	r2, s2 := runOnce("run2")
	if !s1 || !s2 {
		t.Fatal("expected stratified: true in report")
	}
	if len(r1.Nodes) != 9 || len(r2.Nodes) != 9 {
		t.Fatalf("want 9 nodes, got %d and %d", len(r1.Nodes), len(r2.Nodes))
	}
	// Deterministic: two runs pick the exact same node IDs in the exact same order.
	for i := range r1.Nodes {
		if r1.Nodes[i].ID != r2.Nodes[i].ID {
			t.Fatalf("non-deterministic pick at %d: %s vs %s", i, r1.Nodes[i].ID, r2.Nodes[i].ID)
		}
	}
	// First pick is a leaf (preflight).
	if r1.Nodes[0].Level != 0 {
		t.Fatalf("expected leaf first for preflight, got %+v", r1.Nodes[0])
	}
	// Verify coverage of root, branches/alpha/, branches/beta/, level 0, level 1, level 2.
	storesSeen := map[string]bool{}
	levelsSeen := map[int]bool{}
	for _, n := range r1.Nodes {
		levelsSeen[n.Level] = true
		switch {
		case strings.HasPrefix(n.ID, "branches/alpha/"):
			storesSeen["alpha"] = true
		case strings.HasPrefix(n.ID, "branches/beta/"):
			storesSeen["beta"] = true
		default:
			storesSeen["root"] = true
		}
	}
	for _, wantStore := range []string{"root", "alpha", "beta"} {
		if !storesSeen[wantStore] {
			t.Fatalf("stratified sample missed store %q: %+v", wantStore, r1.Nodes)
		}
	}
	for _, wantLevel := range []int{0, 1, 2} {
		if !levelsSeen[wantLevel] {
			t.Fatalf("stratified sample missed level %d: %+v", wantLevel, r1.Nodes)
		}
	}
	// Store must remain byte-identical.
	after := snapshot(t, store)
	if len(after) != len(before) {
		t.Fatalf("files changed: before=%d after=%d", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Fatalf("%s changed during stratified trial", p)
		}
	}
}

func TestTrialStratifiedFlags(t *testing.T) {
	data, _ := pendingFixture(t)
	m := &fakeModel{reply: func(context.Context, int) (string, CallUsage, error) { return "x", CallUsage{}, nil }}
	rep := filepath.Join(t.TempDir(), "r.json")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tend", "--trial-stratified", "0", "--profile", "p", "--report", rep}, "--trial-stratified needs a number above 0"},
		{[]string{"tend", "--trial", "2", "--trial-stratified", "2", "--profile", "p", "--report", rep}, "give --trial or --trial-stratified, not both"},
		{[]string{"tend", "--trial-stratified", "2", "--profile", "p"}, "--trial-stratified needs --report FILE"},
		{[]string{"tend", "--trial-stratified", "2", "--report", rep}, "--trial-stratified needs --profile NAME"},
		{[]string{"status", "--trial-stratified", "2"}, "--trial-stratified goes with tend"},
		{[]string{"tend", "--profile", "p", "--trial-stratified", "2", "--report", rep, "--wait"}, "--wait goes with tend, not with --trial"},
		{[]string{"tend", "--profile", "p", "--trial-stratified", "2", "--report", rep, "--workers", "2"}, "--workers goes with tend, not with --trial"},
	} {
		code, _, errs := trialRun(t, data, m, time.Second, tc.args...)
		if code == 0 || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: code=%d errs=%q (want %q)", tc.args, code, errs, tc.want)
		}
	}
}
