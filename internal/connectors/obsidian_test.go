package connectors

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pando"
)

type fixedSumm struct{}

func (fixedSumm) Compress(_ context.Context, m pando.Message, _ int) (string, error) {
	return "Summary of msg: " + pando.Clip(pando.Flat(m.Text), 120), nil
}

func (fixedSumm) Merge(_ context.Context, id pando.NodeID, left, right string, _ int) (string, error) {
	return "Merged " + id.Name() + ": " + pando.Clip(pando.Flat(left)+" / "+pando.Flat(right), 180), nil
}

func TestObsidianExportAndRoundTripFidelity(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store", "work")
	vaultDir := filepath.Join(tmp, "vault")

	baseTime := time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	now := baseTime
	clock := func() time.Time {
		now = now.Add(5 * time.Minute)
		return now
	}

	ctx := context.Background()
	c, err := pando.Open(ctx, pando.Config{Dir: storeDir, Now: clock, NodeBytes: 90})
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	msgs := []string{
		"Decided to keep Pando stores append-only in JSONL with #reversible-memory and [[OptMem]] lineage.",
		"Benchmarked lexical BLAKE2b hashing on 4096 dimensions for commit a1b2c3d4 and board-0412.",
		"Added SubStore-sharded worker pools so independent branches tend in parallel without lock contention.",
		"Confirmed zero external dependencies in Go stdlib build for offline compilation and reproducible releases.",
	}
	for _, txt := range msgs {
		if _, err := c.Append(ctx, pando.KindUser, txt); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := c.Drain(ctx, fixedSumm{}, nil); err != nil {
		t.Fatalf("drain root: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close root: %v", err)
	}

	// Add a branch with corpus notes.
	bDir, err := pando.EnsureBranch(storeDir, "research", clock)
	if err != nil {
		t.Fatalf("ensure branch: %v", err)
	}
	if err := pando.SetStoreMode(bDir, pando.ModeCorpus); err != nil {
		t.Fatalf("set branch mode: %v", err)
	}
	bc, err := pando.Open(ctx, pando.Config{Dir: bDir, Now: clock, NodeBytes: 90})
	if err != nil {
		t.Fatalf("open branch: %v", err)
	}
	if _, err := bc.Append(ctx, pando.KindNote, "Local-first architecture keeps the primary copy on disk and links [[OptMem]] with #local-first."); err != nil {
		t.Fatalf("append branch 1: %v", err)
	}
	if _, err := bc.Append(ctx, pando.KindNote, "Binary summary trees give logarithmic zoom from coarse eras down to verbatim leaves."); err != nil {
		t.Fatalf("append branch 2: %v", err)
	}
	if err := bc.Drain(ctx, fixedSumm{}, nil); err != nil {
		t.Fatalf("drain branch: %v", err)
	}
	_ = bc.Close()

	// 1. Export store -> Obsidian vault.
	exp, err := ExportToVault(storeDir, vaultDir)
	if err != nil {
		t.Fatalf("ExportToVault: %v", err)
	}
	if !exp.IndexWritten {
		t.Fatalf("expected Index.md written")
	}
	if exp.Branches != 2 {
		t.Fatalf("branches = %d, want 2", exp.Branches)
	}
	if exp.LeafNotes != 6 {
		t.Fatalf("leaf notes = %d, want 6", exp.LeafNotes)
	}
	if exp.SummaryNodes < 3 {
		t.Fatalf("summary nodes = %d, want >= 3", exp.SummaryNodes)
	}
	if exp.Entities == 0 {
		t.Fatalf("expected extracted entities")
	}

	// Verify Index.md MOC and summary node frontmatter/wikilinks.
	indexBytes, err := os.ReadFile(filepath.Join(vaultDir, "Index.md"))
	if err != nil {
		t.Fatalf("read Index.md: %v", err)
	}
	indexStr := string(indexBytes)
	for _, want := range []string{"# Pando Memory Index", "[[branch-root|root]]", "[[branch-research|research]]", "reversible: true"} {
		if !strings.Contains(indexStr, want) {
			t.Fatalf("Index.md missing %q:\n%s", want, indexStr)
		}
	}

	sumNodePath := filepath.Join(vaultDir, "nodes", "root-0+4.md")
	sumBytes, err := os.ReadFile(sumNodePath)
	if err != nil {
		t.Fatalf("read summary node %s: %v", sumNodePath, err)
	}
	sumStr := string(sumBytes)
	for _, want := range []string{`pando_id: "0+4"`, "kind: summary", "reversible: true", "[[root-0+2]]", "[[root-2+2]]"} {
		if !strings.Contains(sumStr, want) {
			t.Fatalf("summary node missing %q:\n%s", want, sumStr)
		}
	}

	// 2. Idempotent re-import without edits -> 0 new messages, all 6 leaves skipped.
	imp1, err := ImportFromVault(vaultDir, storeDir)
	if err != nil {
		t.Fatalf("ImportFromVault (unmodified): %v", err)
	}
	if imp1.Imported != 0 || imp1.Skipped != 6 {
		t.Fatalf("unmodified re-import got imported=%d skipped=%d, want 0 and 6", imp1.Imported, imp1.Skipped)
	}
	if gotMode := pando.StoreMode(storeDir); gotMode != pando.ModeCorpus {
		t.Fatalf("store mode after vault import = %q, want %q", gotMode, pando.ModeCorpus)
	}

	// 3. Edit an exported leaf AND create a brand-new Obsidian note with YAML frontmatter, #tags, and [[wikilinks]].
	leafPath := filepath.Join(vaultDir, "leaves", "root-msg-0000.md")
	origLeaf, err := os.ReadFile(leafPath)
	if err != nil {
		t.Fatalf("read leaf: %v", err)
	}
	editedLeaf := strings.Replace(string(origLeaf), "[[OptMem]] lineage.", "[[OptMem]] lineage and [[Obsidian-Sync]] round-trip verification.", 1)
	if err := os.WriteFile(leafPath, []byte(editedLeaf), 0o644); err != nil {
		t.Fatalf("write edited leaf: %v", err)
	}

	newNotePath := filepath.Join(vaultDir, "notes", "Sync Protocol.md")
	if err := os.MkdirAll(filepath.Dir(newNotePath), 0o755); err != nil {
		t.Fatalf("mkdir notes: %v", err)
	}
	newNote := `---
title: Sync Protocol
date: 2026-11-22
branch: research
tags:
  - sync
  - obsidian
---

# Sync Protocol

Bidirectional sync connects [[OptMem]] summary trees with [[Local-First]] notes using #content-hash deduplication.
`
	if err := os.WriteFile(newNotePath, []byte(newNote), 0o644); err != nil {
		t.Fatalf("write new note: %v", err)
	}

	// Re-import: should import exactly the 1 edited leaf (root) + 1 new note (research), skip the 5 unchanged leaves.
	imp2, err := ImportFromVault(vaultDir, storeDir)
	if err != nil {
		t.Fatalf("ImportFromVault (after edit): %v", err)
	}
	if imp2.Imported != 2 || imp2.Skipped != 5 {
		t.Fatalf("edited re-import got imported=%d skipped=%d, want 2 and 5", imp2.Imported, imp2.Skipped)
	}
	if imp2.Links < 3 {
		t.Fatalf("expected preserved wikilinks >= 3, got %d", imp2.Links)
	}

	// Verify zero data loss: original root message 0 is STILL verbatim, and edited revision was appended as message 4.
	roRoot, err := pando.OpenReadOnly(storeDir)
	if err != nil {
		t.Fatalf("reopen root: %v", err)
	}
	if roRoot.Count() != 5 {
		t.Fatalf("root count = %d, want 5", roRoot.Count())
	}
	m0, _ := roRoot.Message(0)
	if !strings.Contains(m0.Text, "[[OptMem]] lineage.") {
		t.Fatalf("original msg 0 lost: %q", m0.Text)
	}
	m4, _ := roRoot.Message(4)
	if !strings.Contains(m4.Text, "[[Obsidian-Sync]]") {
		t.Fatalf("edited msg 4 missing edit: %q", m4.Text)
	}

	// Verify new note routed to research branch with preserved wikilinks and tags.
	roBranch, err := pando.OpenReadOnly(bDir)
	if err != nil {
		t.Fatalf("reopen research branch: %v", err)
	}
	if roBranch.Count() != 3 {
		t.Fatalf("research branch count = %d, want 3", roBranch.Count())
	}
	bm2, _ := roBranch.Message(2)
	for _, want := range []string{"[obsidian:notes/Sync Protocol.md]", "[[OptMem]]", "[[Local-First]]", "#content-hash", "#sync", "#obsidian"} {
		if !strings.Contains(bm2.Text, want) {
			t.Fatalf("imported note missing %q in %q", want, bm2.Text)
		}
	}

	// 4. Third import with no further changes must be 100% no-op.
	imp3, err := ImportFromVault(vaultDir, storeDir)
	if err != nil {
		t.Fatalf("ImportFromVault (third pass): %v", err)
	}
	if imp3.Imported != 0 || imp3.Skipped != 7 {
		t.Fatalf("third import got imported=%d skipped=%d, want 0 and 7", imp3.Imported, imp3.Skipped)
	}
}
