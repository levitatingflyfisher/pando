package pando

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTendOneDoesNotDiscardOnConcurrentAppend reproduces the P0-3 lock-drop
// race where another writer appends a prioritized live message while tendOne
// holds no lock during a slow model call. The finished summary for the
// originally claimed job must still be committed rather than discarded.
func TestTendOneDoesNotDiscardOnConcurrentAppend(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	clk := newClock()

	// Seed an imported (past) long message so node (0, 0) needs a model call.
	c := openT(t, dir, nil, clk, nil)
	longImported := "imported context: " + strings.Repeat("alpha ", 120)
	if _, err := c.AppendImported(ctx, ImportMsg{
		Tag:  "past user",
		Text: longImported,
		TS:   clk.now(),
		Act:  "imp:test:0",
	}); err != nil {
		t.Fatal(err)
	}
	c.Close()

	// Summarizer injects a live long message from another writer while the
	// model call is in flight, causing prioritize() to put the live node (0, 1)
	// ahead of the imported node (0, 0) when the store reloads.
	var calls int
	sum := &funcSummarizer{
		compress: func(callCtx context.Context, m Message, limit int) (string, error) {
			calls++
			other, err := OpenWait(callCtx, Config{Dir: dir, Now: clk.now}, 5*time.Second)
			if err != nil {
				return "", err
			}
			defer other.Close()
			longLive := "live message: " + strings.Repeat("beta ", 120)
			if _, err := other.Append(callCtx, KindUser, longLive); err != nil {
				return "", err
			}
			return "summary for imported node 0+1", nil
		},
	}

	openFn := func() (*Chat, error) {
		return OpenWait(ctx, Config{Dir: dir, Now: clk.now}, 5*time.Second)
	}
	run := &tendRun{}
	more, err := tendOne(ctx, openFn, sum, run)
	if err != nil {
		t.Fatalf("tendOne: %v", err)
	}
	if calls != 1 {
		t.Fatalf("model calls = %d, want 1", calls)
	}
	if !more {
		t.Fatalf("expected live node (0,1) to remain pending")
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	n, ok := ro.nodes[NodeID{L: 0, I: 0}]
	if !ok {
		t.Fatalf("node (0,0) summary was discarded after concurrent append")
	}
	if !strings.Contains(n.Text, "summary for imported node 0+1") {
		t.Fatalf("unexpected node (0,0) text: %q", n.Text)
	}
}

type funcSummarizer struct {
	compress func(ctx context.Context, m Message, limit int) (string, error)
	merge    func(ctx context.Context, id NodeID, left, right string, limit int) (string, error)
}

func (f *funcSummarizer) Compress(ctx context.Context, m Message, limit int) (string, error) {
	if f.compress != nil {
		return f.compress(ctx, m, limit)
	}
	return "compressed", nil
}

func (f *funcSummarizer) Merge(ctx context.Context, id NodeID, left, right string, limit int) (string, error) {
	if f.merge != nil {
		return f.merge(ctx, id, left, right, limit)
	}
	return "merged", nil
}

// TestZoomUnbuiltProvidesExtractivePreview verifies that zooming an unbuilt
// subtree gives deterministic extractive previews instead of two dead-end
// "(not summarized yet: zoom it)" lines.
func TestZoomUnbuiltProvidesExtractivePreview(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	clk := newClock()
	c := openT(t, dir, nil, clk, nil)
	defer c.Close()

	// Append two long messages without tending so neither (0,0) nor (0,1) nor (1,0) is built.
	if _, err := c.Append(ctx, KindUser, "first topic: sqlite WAL architecture "+strings.Repeat("detail ", 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Append(ctx, KindSteward, "second topic: flock writer leases "+strings.Repeat("notes ", 100)); err != nil {
		t.Fatal(err)
	}

	out, err := c.Zoom(0, 2)
	if err != nil {
		t.Fatalf("Zoom(0, 2): %v", err)
	}
	if strings.Contains(out, Unbuilt) {
		t.Fatalf("Zoom(0, 2) returned dead-end Unbuilt placeholder:\n%s", out)
	}
	if !strings.Contains(out, "0+1|[preview]") || !strings.Contains(out, "sqlite WAL architecture") {
		t.Fatalf("Zoom(0, 2) missing extractive preview for left child:\n%s", out)
	}
	if !strings.Contains(out, "1+1|[preview]") || !strings.Contains(out, "flock writer leases") {
		t.Fatalf("Zoom(0, 2) missing extractive preview for right child:\n%s", out)
	}

	// Simulate an unbuilt node appearing in view.Lines (healthy store, no badTree):
	// Render(), ViewText(), and ViewEntries() must also emit the deterministic
	// extractive preview rather than dead-ending on Unbuilt.
	c.view.Lines = []NodeID{{L: 1, I: 0}}
	c.view.Count = 2
	rendered := c.Render()
	if strings.Contains(rendered, Unbuilt) || !strings.Contains(rendered, "0+2|[preview]") {
		t.Fatalf("Render() on healthy unbuilt view node did not use extractive preview:\n%s", rendered)
	}
	entries := c.ViewEntries()
	if len(entries) != 1 || strings.Contains(entries[0].Text, Unbuilt) || !strings.Contains(entries[0].Text, "[preview]") {
		t.Fatalf("ViewEntries() on healthy unbuilt view node = %+v", entries)
	}
}

// TestCallErrorTypedKindAvoidsRegex verifies that typed CallError.Kind delays
// outage/transient errors without relying on stderr regex matching.
func TestCallErrorTypedKindAvoidsRegex(t *testing.T) {
	calls := 0
	s := &ModelSummarizer{
		Tries: 1,
		Call: func(ctx context.Context, system, prompt string) (string, CallUsage, error) {
			calls++
			// Benign message text that matches neither transientRe nor outageRe,
			// classified strictly via typed Kind.
			return "", CallUsage{}, &CallError{
				Msg:  "provider backend declined",
				Ran:  true,
				Kind: ErrKindOutage,
			}
		},
	}
	msg := Message{I: 0, Kind: KindUser, Text: strings.Repeat("word ", 200)}
	// Even on two consecutive asks for the same node, typed ErrKindOutage must
	// delay (return error) rather than clipping the node.
	for i := 0; i < 2; i++ {
		if _, err := s.Compress(ctx, msg, DefaultNodeBytes); err == nil {
			t.Fatalf("attempt %d: expected outage error, got nil (clipped)", i+1)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

// TestLoadSkipCacheInvalidatesOnAppend verifies LoadSkip caches reads and
// refreshes immediately when skip.sessions grows.
func TestLoadSkipCacheInvalidatesOnAppend(t *testing.T) {
	p := filepath.Join(t.TempDir(), SkipListName)
	if s := LoadSkip(p); len(s) != 0 {
		t.Fatalf("missing file should yield empty set, got %v", s)
	}
	if err := AppendSkip(p, "sess-1"); err != nil {
		t.Fatal(err)
	}
	s1 := LoadSkip(p)
	if !s1.Has("sess-1", "") {
		t.Fatal("sess-1 missing after first append")
	}
	if err := AppendSkip(p, "sess-2"); err != nil {
		t.Fatal(err)
	}
	s2 := LoadSkip(p)
	if !s2.Has("sess-1", "") || !s2.Has("sess-2", "") {
		t.Fatalf("cache did not refresh after append: %v", s2)
	}
}

// TestImportPiecesJSON verifies `pando import --pieces ... --json` emits
// structured machine-readable counts without requiring stdout regex scraping.
func TestImportPiecesJSON(t *testing.T) {
	data := t.TempDir()
	pieces := filepath.Join(t.TempDir(), "pieces.jsonl")
	raw := `{"kind":"owner","ts":"2026-12-01T10:00:00Z","text":"hello world"}` + "\n" +
		`{"kind":"assistant","ts":"2026-12-01T10:01:00Z","text":"hi there"}` + "\n"
	if err := os.WriteFile(pieces, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := cliEnv(t, "", nil, "--data-dir", data, "import", "--pieces", pieces, "--json")
	if code != 0 {
		t.Fatalf("exit %d: out=%q errs=%q", code, out, errs)
	}
	var res struct {
		Pieces  int  `json:"pieces"`
		New     int  `json:"new"`
		Logged  int  `json:"logged"`
		Already int  `json:"already"`
		DryRun  bool `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	if res.Pieces != 2 || res.New != 2 || res.Logged != 2 || res.Already != 0 || res.DryRun {
		t.Fatalf("unexpected first import JSON: %+v", res)
	}
	// Re-importing reports already=2, logged=0.
	code, out, errs = cliEnv(t, "", nil, "--data-dir", data, "import", "--pieces", pieces, "--json")
	if code != 0 {
		t.Fatalf("second exit %d: out=%q errs=%q", code, out, errs)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		t.Fatalf("second invalid JSON %q: %v", out, err)
	}
	if res.Pieces != 2 || res.New != 0 || res.Logged != 0 || res.Already != 2 {
		t.Fatalf("unexpected second import JSON: %+v", res)
	}
}
