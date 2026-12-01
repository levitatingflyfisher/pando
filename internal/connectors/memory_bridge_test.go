package connectors

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pando"
)

func TestObsidianAndJSONLMemoryConnectors(t *testing.T) {
	tmp := t.TempDir()
	storeA := filepath.Join(tmp, "store-a", "work")
	storeB := filepath.Join(tmp, "store-b", "work")
	vaultDir := filepath.Join(tmp, "vault")
	jsonlPath := filepath.Join(tmp, "interchange", "memories.jsonl")

	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	c, err := pando.Open(ctx, pando.Config{Dir: storeA, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatalf("open storeA: %v", err)
	}
	if _, err := c.AppendAt(ctx, pando.KindUser, "SQLite WAL mode enabled for local-first reads #storage [[WAL]]", t0); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if _, err := c.AppendAt(ctx, pando.KindNote, "Keep summary lines under 512 bytes for bounded views #pando", t0.Add(time.Hour)); err != nil {
		t.Fatalf("append 2: %v", err)
	}
	_ = c.Close()

	// Test JSONLMemoryConnector push -> idempotent re-push -> pull into storeB.
	jc := &JSONLMemoryConnector{Path: jsonlPath}
	rep1, err := BridgePushFromStore(ctx, storeA, jc)
	if err != nil {
		t.Fatalf("jsonl push 1: %v", err)
	}
	if rep1.Pushed != 2 || rep1.Skipped != 0 {
		t.Fatalf("jsonl push 1 got pushed=%d skipped=%d, want 2/0", rep1.Pushed, rep1.Skipped)
	}
	rep2, err := BridgePushFromStore(ctx, storeA, jc)
	if err != nil {
		t.Fatalf("jsonl push 2: %v", err)
	}
	if rep2.Pushed != 0 || rep2.Skipped != 2 {
		t.Fatalf("jsonl push 2 got pushed=%d skipped=%d, want 0/2", rep2.Pushed, rep2.Skipped)
	}

	// Pull with `since` filtering.
	recent, err := jc.Pull(ctx, t0.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("jsonl pull since: %v", err)
	}
	if len(recent) != 1 || !strings.Contains(recent[0].Text, "512 bytes") {
		t.Fatalf("jsonl pull since got %+v", recent)
	}

	// BridgePullToStore into fresh storeB + verify idempotent second pull.
	pull1, err := BridgePullToStore(ctx, jc, storeB, time.Time{})
	if err != nil {
		t.Fatalf("bridge pull 1: %v", err)
	}
	if pull1.Pulled != 2 || pull1.Skipped != 0 {
		t.Fatalf("bridge pull 1 got pulled=%d skipped=%d, want 2/0", pull1.Pulled, pull1.Skipped)
	}
	pull2, err := BridgePullToStore(ctx, jc, storeB, time.Time{})
	if err != nil {
		t.Fatalf("bridge pull 2: %v", err)
	}
	if pull2.Pulled != 0 || pull2.Skipped != 2 {
		t.Fatalf("bridge pull 2 got pulled=%d skipped=%d, want 0/2", pull2.Pulled, pull2.Skipped)
	}

	// Test ObsidianVaultConnector via MemoryConnector interface.
	oc := &ObsidianVaultConnector{VaultDir: vaultDir}
	orep, err := BridgePushFromStore(ctx, storeA, oc)
	if err != nil {
		t.Fatalf("obsidian push: %v", err)
	}
	if orep.Pushed != 2 {
		t.Fatalf("obsidian push = %d, want 2", orep.Pushed)
	}
	opulled, err := oc.Pull(ctx, time.Time{})
	if err != nil {
		t.Fatalf("obsidian pull: %v", err)
	}
	if len(opulled) != 2 {
		t.Fatalf("obsidian pull len = %d, want 2", len(opulled))
	}
}

// runMockMCPMemoryServer serves a vendor-neutral stdio JSON-RPC 2.0 MCP memory
// server over pipes for race-checked testing of MCPMemoryBridge.
func runMockMCPMemoryServer(in io.Reader, out io.Writer) {
	var mu sync.Mutex
	var stored []MemoryRecord

	br := bufio.NewReader(in)
	for {
		line, err := br.ReadBytes('\n')
		msg := bytes.TrimSpace(line)
		if len(msg) > 0 {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(msg, &req) == nil {
				writeResp := func(res any) {
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
					_, _ = out.Write(append(b, '\n'))
				}
				switch req.Method {
				case "notifications/initialized":
				case "initialize":
					writeResp(map[string]any{
						"protocolVersion": "2024-11-05",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "mock-semantic-memory", "version": "1"},
					})
				case "tools/list":
					writeResp(map[string]any{
						"tools": []any{
							map[string]any{"name": "store_memory"},
							map[string]any{"name": "list_memories"},
						},
					})
				case "tools/call":
					var p struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(req.Params, &p)
					switch p.Name {
					case "store_memory":
						ts, _ := time.Parse(time.RFC3339, strVal(p.Arguments["timestamp"]))
						rec := MemoryRecord{
							ID:        strVal(p.Arguments["id"]),
							Kind:      strVal(p.Arguments["kind"]),
							Text:      strVal(p.Arguments["text"]),
							Branch:    strVal(p.Arguments["branch"]),
							Hash:      strVal(p.Arguments["hash"]),
							Timestamp: ts,
						}
						mu.Lock()
						stored = append(stored, rec)
						mu.Unlock()
						writeResp(map[string]any{
							"content": []any{map[string]any{"type": "text", "text": "ok"}},
							"isError": false,
						})
					case "list_memories":
						mu.Lock()
						b, _ := json.Marshal(stored)
						mu.Unlock()
						writeResp(map[string]any{
							"content": []any{map[string]any{"type": "text", "text": string(b)}},
							"isError": false,
						})
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func TestMCPMemoryBridgeRoundTrip(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMockMCPMemoryServer(c2sR, s2cW)
	}()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		<-done
	}()

	ctx := context.Background()
	bridge := NewMCPMemoryBridgeIO(MCPBridgeConfig{ServerName: "mock-mcp"}, s2cR, c2sW)

	t0 := time.Date(2026, 11, 21, 15, 30, 0, 0, time.UTC)
	records := []MemoryRecord{
		{ID: "mem-1", Kind: "semantic", Text: "Use binary summary trees for bounded context.", Timestamp: t0, Tags: []string{"architecture"}},
		{ID: "mem-2", Kind: "episodic", Text: "Deployed visual graph UI to local preview.", Timestamp: t0.Add(10 * time.Minute)},
	}

	rep, err := bridge.Push(ctx, records)
	if err != nil {
		t.Fatalf("mcp push: %v", err)
	}
	if rep.Pushed != 2 {
		t.Fatalf("mcp pushed = %d, want 2", rep.Pushed)
	}

	pulled, err := bridge.Pull(ctx, time.Time{})
	if err != nil {
		t.Fatalf("mcp pull: %v", err)
	}
	if len(pulled) != 2 {
		t.Fatalf("mcp pulled len = %d, want 2", len(pulled))
	}
	if pulled[0].Text != records[0].Text || pulled[1].Text != records[1].Text {
		t.Fatalf("mcp round-trip mismatch: got %+v", pulled)
	}

	// Pull into a real Pando store via BridgePullToStore.
	storeDir := filepath.Join(t.TempDir(), "pando", "work")
	pullRep, err := BridgePullToStore(ctx, bridge, storeDir, time.Time{})
	if err != nil {
		t.Fatalf("BridgePullToStore: %v", err)
	}
	if pullRep.Pulled != 2 {
		t.Fatalf("BridgePullToStore pulled = %d, want 2", pullRep.Pulled)
	}
	ro, err := pando.OpenReadOnly(storeDir)
	if err != nil {
		t.Fatalf("open pulled store: %v", err)
	}
	if ro.Count() != 2 {
		t.Fatalf("pulled store count = %d, want 2", ro.Count())
	}
}
