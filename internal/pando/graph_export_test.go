package pando

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type graphTestSumm struct{}

func (graphTestSumm) Compress(_ context.Context, m Message, limit int) (string, error) {
	return clip(flat(m.Text), limit), nil
}

func (graphTestSumm) Merge(_ context.Context, id NodeID, left, right string, limit int) (string, error) {
	return clip(id.Name()+": "+flat(left)+" / "+flat(right), limit), nil
}

func TestExportGraphReversibleStructure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "demo")
	base := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	now := base
	clock := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}

	ctx := context.Background()
	c, err := Open(ctx, Config{Dir: dir, Now: clock, NodeBytes: 80})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, txt := range []string{
		"Started extracting standalone Pando module with #reversible-memory and [[OptMem]] lineage.",
		"Verified commit deadb33f and board-0101 in the append-only store.",
		"[obsidian:notes/Graph Design.md] # Graph Design\n\nConnect [[OptMem]] to #obsidian-graph.",
		"Confirmed binary tree merges unfold down to exact verbatim messages.",
	} {
		if _, err := c.Append(ctx, KindUser, txt); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := c.Drain(ctx, graphTestSumm{}, nil); err != nil {
		t.Fatalf("drain: %v", err)
	}
	_ = c.Close()

	outPath := filepath.Join(t.TempDir(), "graph.json")
	g, err := WriteGraphJSON(dir, outPath, GraphExportOpts{StoreName: "demo"})
	if err != nil {
		t.Fatalf("WriteGraphJSON: %v", err)
	}
	if g.Stats.Branches != 1 {
		t.Fatalf("branches = %d, want 1", g.Stats.Branches)
	}
	if g.Stats.SummaryNodes < 3 {
		t.Fatalf("summary_nodes = %d, want >= 3", g.Stats.SummaryNodes)
	}
	if g.Stats.VerbatimLeafs != 3 || g.Stats.ObsidianNotes != 1 {
		t.Fatalf("leaves=%d obsidian=%d, want 3 and 1", g.Stats.VerbatimLeafs, g.Stats.ObsidianNotes)
	}
	if g.Stats.Entities == 0 || g.Stats.Edges == 0 {
		t.Fatalf("expected non-zero entities (%d) and edges (%d)", g.Stats.Entities, g.Stats.Edges)
	}

	// Verify top summary node 0+4 carries all 4 verbatim unfolded messages and Markdown preview.
	foundTop := false
	for _, n := range g.Nodes {
		if n.ID == "node:root:0+4" {
			foundTop = true
			if len(n.Messages) != 4 {
				t.Fatalf("0+4 unfolded messages = %d, want 4", len(n.Messages))
			}
			if n.Markdown == "" {
				t.Fatalf("0+4 missing Markdown export preview")
			}
		}
	}
	if !foundTop {
		t.Fatalf("node:root:0+4 not found in exported graph")
	}

	// Verify file written is valid JSON.
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read graph.json: %v", err)
	}
	var decoded GraphData
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode graph.json: %v", err)
	}
	if len(decoded.Nodes) != len(g.Nodes) {
		t.Fatalf("decoded nodes = %d, want %d", len(decoded.Nodes), len(g.Nodes))
	}
}
