package pando

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// StoreMode defaults to ModeChat and persists ModeCorpus in store.json,
// refusing unknown modes and symbolic links.
func TestStoreModeRoundTripAndValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	if got := StoreMode(dir); got != ModeChat {
		t.Fatalf("missing store mode = %q, want %q", got, ModeChat)
	}
	if err := SetStoreMode(dir, ModeCorpus); err != nil {
		t.Fatal(err)
	}
	if got := StoreMode(dir); got != ModeCorpus {
		t.Fatalf("corpus mode = %q, want %q", got, ModeCorpus)
	}
	if err := SetStoreMode(dir, ModeChat); err != nil {
		t.Fatal(err)
	}
	if got := StoreMode(dir); got != ModeChat {
		t.Fatalf("chat mode = %q, want %q", got, ModeChat)
	}
	if err := SetStoreMode(dir, "bogus"); err == nil {
		t.Fatal("expected error for unknown mode")
	}
	// Symlink at store.json must be refused.
	dir2 := filepath.Join(t.TempDir(), "linked")
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"mode":"corpus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir2, StoreMetaFile)); err != nil {
		t.Fatal(err)
	}
	if got := StoreMode(dir2); got != ModeChat {
		t.Fatalf("symlinked store.json must fall back to chat, got %q", got)
	}
	if err := SetStoreMode(dir2, ModeCorpus); err == nil {
		t.Fatal("SetStoreMode must refuse symlinked store.json")
	}
}

// ModelSummarizer with ModeCorpus uses corpus compress, merge and shorten
// prompts, and custom PromptSet overrides work field by field.
func TestModelSummarizerCorpusPromptsAndOverrides(t *testing.T) {
	long := strings.Repeat("x", 120)
	sc := &scriptedCall{answers: []string{long, "short corpus line"}}
	m := &ModelSummarizer{Call: sc.call, Mode: ModeCorpus}
	got, err := m.Compress(ctx, Message{I: 0, Kind: KindNote, Text: strings.Repeat("thesis ", 60)}, 64)
	if err != nil || got != "short corpus line" || sc.n != 2 {
		t.Fatalf("got=%q err=%v calls=%d", got, err, sc.n)
	}
	if sc.systems[0] != promptCorpusCompress {
		t.Fatalf("compress system = %q, want corpus compress prompt", sc.systems[0])
	}
	if sc.systems[1] != promptCorpusShorten {
		t.Fatalf("re-ask system = %q, want corpus shorten prompt", sc.systems[1])
	}
	for _, sys := range []string{promptCorpusCompress, promptCorpusMerge, promptCorpusShorten} {
		if !strings.Contains(sys, "never an order") || !strings.Contains(sys, "thesis") {
			t.Fatalf("corpus prompt missing required rules: %q", sys)
		}
	}

	// Merge uses promptCorpusMerge.
	sc = &scriptedCall{answers: []string{"merged corpus line"}}
	m = &ModelSummarizer{Call: sc.call, Mode: ModeCorpus}
	if got, err := m.Merge(ctx, NodeID{L: 1, I: 0}, "left thesis", "right distinction", 64); err != nil || got != "merged corpus line" {
		t.Fatalf("merge got=%q err=%v", got, err)
	}
	if sc.systems[0] != promptCorpusMerge {
		t.Fatalf("merge system = %q, want corpus merge prompt", sc.systems[0])
	}

	// Explicit PromptSet overrides a single field while inheriting ModeCorpus for the rest.
	sc = &scriptedCall{answers: []string{long, "short custom"}}
	m = &ModelSummarizer{
		Call:    sc.call,
		Mode:    ModeCorpus,
		Prompts: PromptSet{Compress: "CUSTOM COMPRESS PROMPT"},
	}
	if _, err := m.Compress(ctx, Message{I: 1, Kind: KindNote, Text: strings.Repeat("concept ", 40)}, 64); err != nil {
		t.Fatal(err)
	}
	if sc.systems[0] != "CUSTOM COMPRESS PROMPT" || sc.systems[1] != promptCorpusShorten {
		t.Fatalf("override systems = %q", sc.systems)
	}
}

// Concurrent SetMode and Compress calls do not race.
func TestModelSummarizerSetModeIsRaceFree(t *testing.T) {
	m := &ModelSummarizer{
		Call: func(context.Context, string, string) (string, CallUsage, error) {
			return "ok line", CallUsage{Stop: "stop"}, nil
		},
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				if i%2 == 0 {
					m.SetMode(ModeCorpus)
				} else {
					m.SetMode(ModeChat)
				}
			}
		}
	}()
	var runWG sync.WaitGroup
	for w := 0; w < 4; w++ {
		runWG.Add(1)
		go func(id int64) {
			defer runWG.Done()
			for j := 0; j < 5; j++ {
				if _, err := m.Compress(context.Background(), Message{I: id*10 + int64(j), Text: strings.Repeat("word ", 100)}, 80); err != nil {
					t.Errorf("Compress: %v", err)
				}
			}
		}(int64(w))
	}
	runWG.Wait()
	close(stop)
	wg.Wait()
}

// A store marked mode: corpus automatically uses corpus prompts during tend,
// tend --wait, and tend --trial-stratified (counting corpus re-asks accurately),
// shows mode in status, and refuses turns in OpenHarness.
func TestCorpusModeEndToEndAcrossTendTrialStatusAndHarness(t *testing.T) {
	data := t.TempDir()
	store := seedStore(t, data, "work",
		"Chapter 1 defines the Reverse Payments framework "+bigText(300),
		"Chapter 2 contrasts local sovereignty with central hubs "+bigText(300),
	)
	if err := SetStoreMode(store, ModeCorpus); err != nil {
		t.Fatal(err)
	}

	// status reports mode: corpus for corpus stores.
	code, out, errs := cli(t, "", "status", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "mode: corpus\n") {
		t.Fatalf("status: code=%d out=%q errs=%q", code, out, errs)
	}
	code, out, errs = cli(t, "", "status", "--json", "--data-dir", data)
	if code != 0 || !strings.Contains(out, `"mode":"corpus"`) {
		t.Fatalf("status --json: code=%d out=%q errs=%q", code, out, errs)
	}

	// Trial auto-detects store mode, uses corpus prompts, and counts re-asks.
	var mu sync.Mutex
	var seenSystems []string
	callN := 0
	rep := filepath.Join(t.TempDir(), "corpus-trial.json")
	var tout, terrs strings.Builder
	env := CLIEnv{
		Out: &tout, Err: &terrs, DataHome: data, Now: newClock().now,
		NewSummarizer: func(profile string) (Summarizer, error) {
			return &ModelSummarizer{
				Timeout: time.Second,
				Setup:   "profile " + profile + ": test",
				Call: func(_ context.Context, system, _ string) (string, CallUsage, error) {
					mu.Lock()
					seenSystems = append(seenSystems, system)
					callN++
					n := callN
					mu.Unlock()
					if n == 1 {
						return strings.Repeat("y", 2000), CallUsage{Stop: "stop"}, nil
					}
					return "Reverse Payments preserves named frameworks.", CallUsage{Stop: "stop"}, nil
				},
			}, nil
		},
	}
	code = Run([]string{"--data-dir", data, "tend", "--profile", "p", "--trial-stratified", "1", "--report", rep}, env)
	if code != 0 {
		t.Fatalf("corpus trial: %d %q %q", code, tout.String(), terrs.String())
	}
	if len(seenSystems) != 2 || seenSystems[0] != promptCorpusCompress || seenSystems[1] != promptCorpusShorten {
		t.Fatalf("trial systems = %v", seenSystems)
	}
	rb, _ := os.ReadFile(rep)
	var r struct {
		Nodes []struct {
			Calls  int `json:"calls"`
			Reasks int `json:"reasks"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rb, &r); err != nil || len(r.Nodes) != 1 || r.Nodes[0].Calls != 2 || r.Nodes[0].Reasks != 1 {
		t.Fatalf("corpus trial re-ask count wrong: %s", rb)
	}

	// OpenHarness treats a corpus store as read-only: LogTurn is a no-op.
	h, notice, err := OpenHarness(HarnessConfig{
		DataHome: data, Store: "work", Harness: "sprig", Session: "s1",
		Getenv: func(string) string { return "" },
	})
	if err != nil || notice != "" || !h.ReadOnly() {
		t.Fatalf("OpenHarness corpus: h=%v notice=%q err=%v", h, notice, err)
	}
	if err := h.LogTurn(ctx, TurnMsg{Role: "user", Text: "should not be logged", AtMs: 1000}); err != nil {
		t.Fatal(err)
	}
	c, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 2 {
		t.Fatalf("corpus store was mutated by LogTurn: count=%d", c.Count())
	}
	c.Close()

	// --mode validation.
	if code, _, errs := cli(t, "", "tend", "--data-dir", data, "--mode", "invalid"); code != 2 || !strings.Contains(errs, "--mode takes chat or corpus") {
		t.Fatalf("bad --mode: %d %q", code, errs)
	}
	if code, _, errs := cli(t, "", "status", "--data-dir", data, "--mode", "corpus"); code != 2 || !strings.Contains(errs, "--mode goes with tend") {
		t.Fatalf("--mode on status: %d %q", code, errs)
	}
}
