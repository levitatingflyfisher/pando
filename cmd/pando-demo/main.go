package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/levitatingflyfisher/pando/internal/connectors"
	"github.com/levitatingflyfisher/pando/internal/pando"
)

type demoSummarizer struct{}

func (demoSummarizer) Compress(_ context.Context, m pando.Message, limit int) (string, error) {
	return pando.Clip(pando.Flat(m.Text), limit), nil
}

func (demoSummarizer) Merge(_ context.Context, id pando.NodeID, left, right string, limit int) (string, error) {
	summaries := map[string]string{
		// Root chat summaries
		"0+2": "Adopted append-only JSONL reversible memory following Victor Taelin's OptMem lineage and selected 4096-dim BLAKE2b lexical recall (commit a1b2c3d4, board-0201).",
		"2+2": "Engineered the 64-128 KiB sawtooth view frontier with deterministic rule headers outside the 512-byte summary cap so IDs and dates are never dropped.",
		"4+2": "Separated chat and corpus store modes and added SubStore-sharded worker pools (--workers N) plus --trial-stratified evaluation (board-0244).",
		"6+2": "Shipped bidirectional Obsidian vault sync with YAML frontmatter/wikilinks and the zero-CDN interactive memory graph UI (commit 9f8e7d6c).",
		"0+4": "Core reversible architecture locked: append-only JSONL log, BLAKE2b lexical recall, sawtooth 64-128 KiB view, and rule-generated summary headers.",
		"4+4": "Scale and interoperability complete: chat/corpus modes, SubStore parallel workers, stratified model trials, Obsidian vault sync, and visual graph UI.",
		"0+8": "End-to-end standalone Pando milestone: OptMem-lineage reversible tree, deterministic headers, parallel corpus/chat tending, Obsidian sync, and graph UI.",
		// Corpus & systems branch summaries
		"c:0+2": "OptMem and binary summary trees guarantee logarithmic zoom from coarse eras to exact verbatim leaves without lossy overwrite.",
		"c:2+2": "Local-first storage and the sawtooth view keep the primary copy on disk inside a bounded 64-128 KiB active working frontier.",
		"c:4+2": "Obsidian vault sync and the vendor-neutral MCP memory bridge connect Pando trees to Markdown wikilinks and external memory stores.",
		"c:0+4": "Foundational corpus notes linking OptMem reversible trees, local-first JSONL durability, and bounded sawtooth context management.",
		"s:0+2": "SubStore worker sharding eliminates cross-branch lock contention while stratified trials benchmark candidate models apples-to-apples.",
		"s:2+2": "Zero third-party Go dependencies guarantee offline reproducible builds and race-free stdio MCP serving (board-0310, commit 5c4d3e2f).",
		"s:0+4": "Systems verification summary: parallel SubStore tending, stratified evaluation, offline stdlib builds, and race-checked stdio MCP.",
	}
	// Detect branch/context by content keywords for realistic branch summaries.
	key := id.Name()
	if containsAny(left+right, "OptMem Lineage", "Binary Summary Trees", "Local-First Storage", "Bounded View Sawtooth", "Obsidian Vault Sync", "MCP Memory Bridge") {
		if s, ok := summaries["c:"+key]; ok {
			return pando.Clip(s, limit), nil
		}
	}
	if containsAny(left+right, "SubStore", "stratified", "stdlib", "stdio MCP") && !containsAny(left+right, "OptMem") {
		if s, ok := summaries["s:"+key]; ok {
			return pando.Clip(s, limit), nil
		}
	}
	if s, ok := summaries[key]; ok {
		return pando.Clip(s, limit), nil
	}
	return pando.Clip(pando.Flat(left)+" | "+pando.Flat(right), limit), nil
}

func containsAny(hay string, needles ...string) bool {
	for _, n := range needles {
		for i := 0; i+len(n) <= len(hay); i++ {
			if hay[i:i+len(n)] == n {
				return true
			}
		}
	}
	return false
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gen_demo <output-graph.json>")
		os.Exit(2)
	}
	outPath := os.Args[1]
	tmp, err := os.MkdirTemp("", "pando-demo-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)

	storeDir := filepath.Join(tmp, "pando", "demo-garden")
	vaultDir := filepath.Join(tmp, "vault")
	ctx := context.Background()

	// 1. Root branch (mode: chat): 8 realistic engineering chat turns over 6 days.
	chatTurns := []struct {
		day  string
		kind string
		who  string
		text string
	}{
		{"2026-11-16T09:15:00Z", pando.KindUser, "architect", "Starting the standalone Pando repository. Let us preserve Victor Taelin's [[OptMem Lineage]] invariant: every original message stays verbatim in append-only JSONL logs under main/ so nothing is ever lost during compression. #reversible-memory #architecture"},
		{"2026-11-16T14:40:00Z", pando.KindSteward, "engineer", "Agreed. Implemented zero-model lexical recall using 4096-dimension BLAKE2b signed feature hashing in commit a1b2c3d4 for board-0201. Recall scans both summary frontiers and raw leaves with zero network calls. #lexical-search #local-first"},
		{"2026-11-17T11:05:00Z", pando.KindUser, "architect", "How should we keep the active context window bounded as conversations grow past thousands of turns without dropping recent precision? Check [[Bounded View Sawtooth]]. #context-budget"},
		{"2026-11-17T16:20:00Z", pando.KindSteward, "engineer", "The sawtooth planner merges the most-due sibling pairs whenever view.json exceeds 128 KiB down to 64 KiB, while rule-generated headers carry UTC spans, speakers, commits, and dates outside the 512-byte summary cap. #sawtooth #reversible-memory"},
		{"2026-11-19T10:30:00Z", pando.KindUser, "architect", "We also want Pando to index dated essays, technical notes, and Obsidian vaults cleanly. Let us keep mode: chat distinct from mode: corpus so written corpora keep theses and named distinctions intact. #corpus-mode"},
		{"2026-11-19T18:10:00Z", pando.KindSteward, "engineer", "Merged SubStore-sharded worker pools (--workers N) and --trial-stratified N for board-0244. Independent branches now tend concurrently while each store maintains strict sequential binary tree order. #parallel-tend #corpus-mode"},
		{"2026-11-21T13:25:00Z", pando.KindUser, "architect", "Next milestone: bidirectional [[Obsidian Vault Sync]] with YAML frontmatter and [[wikilinks]], plus a vendor-neutral [[MCP Memory Bridge]] so external memory graphs interoperate cleanly. #obsidian #interoperability"},
		{"2026-11-22T15:50:00Z", pando.KindSteward, "engineer", "Completed ObsidianVaultConnector, JSONLMemoryConnector, and stdio MCPMemoryBridge in commit 9f8e7d6c. Exported the interactive force-directed memory graph UI with zero external CDNs. #obsidian #graph-ui"},
	}

	c, err := pando.Open(ctx, pando.Config{Dir: storeDir, NodeBytes: 90, ViewMax: 900, ViewMin: 450})
	if err != nil {
		panic(err)
	}
	for _, turn := range chatTurns {
		ts, _ := time.Parse(time.RFC3339, turn.day)
		if _, err := c.AppendAt(ctx, turn.kind, turn.text, ts); err != nil {
			panic(err)
		}
	}
	if err := c.Drain(ctx, demoSummarizer{}, nil); err != nil {
		panic(err)
	}
	_ = c.Close()

	// 2. Branch "obsidian-vault" (mode: corpus): 6 realistic interconnected Obsidian notes imported via ImportFromVault!
	if err := os.MkdirAll(filepath.Join(vaultDir, "notes"), 0o755); err != nil {
		panic(err)
	}
	vaultNotes := map[string]string{
		"notes/OptMem Lineage.md": `---
title: OptMem Lineage
date: 2026-11-16
branch: obsidian-vault
tags: [reversible-memory, optmem]
---

# OptMem Lineage

Pando inherits its reversible memory structure from Victor Taelin's OptMem and OptChat architecture. Rather than replacing old messages with lossy embeddings alone, every message remains addressable verbatim while [[Binary Summary Trees]] compress history hierarchically.
`,
		"notes/Binary Summary Trees.md": `---
title: Binary Summary Trees
date: 2026-11-17
branch: obsidian-vault
tags: [reversible-memory, data-structures]
---

# Binary Summary Trees

A power-of-two binary tree over message indices pairs adjacent spans (0+2, 2+2, 0+4, 0+8). Expanding any internal summary node unfolds its two child summaries or exact verbatim leaves in O(log N) steps. Connects [[OptMem Lineage]] and [[Bounded View Sawtooth]].
`,
		"notes/Local-First Storage.md": `---
title: Local-First Storage
date: 2026-11-18
branch: obsidian-vault
tags: [local-first, storage]
---

# Local-First Storage

The primary copy lives on disk in human-inspectable daily JSONL files under main/ and tree/. Readers take no lock and never block writers. Atomic temp-file renames keep view.json consistent even across power loss. See [[Obsidian Vault Sync]].
`,
		"notes/Bounded View Sawtooth.md": `---
title: Bounded View Sawtooth
date: 2026-11-19
branch: obsidian-vault
tags: [context-budget, sawtooth]
---

# Bounded View Sawtooth

When the active view grows past 128 KiB, a heap-backed planner merges the most-due older sibling pairs until the view drops to 64 KiB. Recent messages stay fine-grained while distant eras fold cleanly into [[Binary Summary Trees]].
`,
		"notes/Obsidian Vault Sync.md": `---
title: Obsidian Vault Sync
date: 2026-11-20
branch: obsidian-vault
tags: [obsidian, corpus-mode]
---

# Obsidian Vault Sync

ExportToVault writes branches, summary nodes, verbatim leaves, extracted entities, and an Index.md Map of Content with YAML frontmatter. ImportFromVault hashes note content so unchanged files skip idempotently while edits append cleanly to [[Local-First Storage]].
`,
		"notes/MCP Memory Bridge.md": `---
title: MCP Memory Bridge
date: 2026-11-22
branch: obsidian-vault
tags: [interoperability, mcp]
---

# MCP Memory Bridge

The pluggable MemoryConnector interface bridges Pando to [[Obsidian Vault Sync]], portable JSONL adapters (Mem0, Graphiti, Zep, SQLite), and any external stdio JSON-RPC 2.0 MCP semantic-memory server without vendor lock-in.
`,
	}
	for rel, content := range vaultNotes {
		full := filepath.Join(vaultDir, rel)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			panic(err)
		}
	}
	if _, err := connectors.ImportFromVault(vaultDir, storeDir); err != nil {
		panic(err)
	}
	// Restore root store mode back to chat so the demo clearly showcases BOTH chat (root) AND corpus (obsidian-vault)!
	if err := pando.SetStoreMode(storeDir, pando.ModeChat); err != nil {
		panic(err)
	}
	obsDir, err := pando.ExistingBranch(storeDir, "obsidian-vault")
	if err != nil {
		panic(err)
	}
	oc, err := pando.Open(ctx, pando.Config{Dir: obsDir, NodeBytes: 90, ViewMax: 700, ViewMin: 350})
	if err != nil {
		panic(err)
	}
	if err := oc.Drain(ctx, demoSummarizer{}, nil); err != nil {
		panic(err)
	}
	_ = oc.Close()

	// 3. Branch "systems-lab" (mode: chat): 4 systems engineering turns.
	sysDir, err := pando.EnsureBranch(storeDir, "systems-lab", nil)
	if err != nil {
		panic(err)
	}
	sc, err := pando.Open(ctx, pando.Config{Dir: sysDir, NodeBytes: 90, ViewMax: 700, ViewMin: 350})
	if err != nil {
		panic(err)
	}
	sysTurns := []struct {
		day  string
		kind string
		text string
	}{
		{"2026-11-18T08:00:00Z", pando.KindUser, "Profiled SubStore worker sharding across 6 branches: throughput scales linearly with --workers 4 while intra-branch tree ordering remains strictly deterministic. #parallel-tend"},
		{"2026-11-19T12:15:00Z", pando.KindSteward, "Stratified trials (--trial-stratified 12) sample root, branches, level-0 compressions, and multi-level merges deterministically for model-agnostic comparisons. #benchmarks"},
		{"2026-11-20T17:45:00Z", pando.KindUser, "Verified zero third-party Go modules in go.mod for board-0310: offline compilation succeeds in under 2 seconds with pure Go stdlib. #local-first"},
		{"2026-11-22T09:30:00Z", pando.KindSteward, "All race-detector suites pass across core tree, lexical search, Obsidian round-trip sync, and stdio MCP bridge in commit 5c4d3e2f. #mcp #reversible-memory"},
	}
	for _, st := range sysTurns {
		ts, _ := time.Parse(time.RFC3339, st.day)
		if _, err := sc.AppendAt(ctx, st.kind, st.text, ts); err != nil {
			panic(err)
		}
	}
	if err := sc.Drain(ctx, demoSummarizer{}, nil); err != nil {
		panic(err)
	}
	_ = sc.Close()

	// Export final graph via WriteGraphJSON.
	g, err := pando.WriteGraphJSON(storeDir, outPath, pando.GraphExportOpts{StoreName: "pando-demo"})
	if err != nil {
		panic(err)
	}
	fmt.Printf("Generated %s: %d nodes, %d edges (%d branches, %d summaries, %d leaves, %d obsidian notes, %d entities)\n",
		outPath, len(g.Nodes), len(g.Edges), g.Stats.Branches, g.Stats.SummaryNodes, g.Stats.VerbatimLeafs, g.Stats.ObsidianNotes, g.Stats.Entities)
}
