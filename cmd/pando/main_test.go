package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runTestCLI(args []string, stdin string, envMap map[string]string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runCLI(args, appIO{
		Stdin: strings.NewReader(stdin),
		Out:   &out,
		Err:   &errb,
		Getenv: func(k string) string {
			return envMap[k]
		},
		Home: envMap["HOME"],
	})
	return code, out.String(), errb.String()
}

func TestStandaloneCLIEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	vaultDir := filepath.Join(tmp, "vault")
	graphPath := filepath.Join(tmp, "graph.json")
	jsonlPath := filepath.Join(tmp, "mem.jsonl")
	env := map[string]string{"HOME": tmp}

	// 1. Append messages.
	for _, msg := range []string{
		"Chose local-first reversible memory with #pando and [[OptMem]] lineage.",
		"Added binary summary tree compression with 512-byte target lines.",
		"Built Obsidian vault connector for bidirectional [[wikilinks]] sync.",
		"Verified offline Go build with zero third-party dependencies.",
	} {
		code, _, errOut := runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "append", msg}, "", env)
		if code != 0 {
			t.Fatalf("append failed (%d): %s", code, errOut)
		}
	}

	// 2. Tend with --profile extractive --workers 2.
	code, out, errOut := runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "tend", "--profile", "extractive", "--workers", "2", "-q"}, "", env)
	if code != 0 {
		t.Fatalf("tend failed (%d): out=%s err=%s", code, out, errOut)
	}

	// 3. Search alias (maps to recall).
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "search", "OptMem"}, "", env)
	if code != 0 || !strings.Contains(out, "OptMem") {
		t.Fatalf("search failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 4. Expand alias with shorthand ID+N (`0+4`) and `0 1`.
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "expand", "0+4"}, "", env)
	if code != 0 || !strings.Contains(out, "0+2|") || !strings.Contains(out, "2+2|") {
		t.Fatalf("expand 0+4 failed (%d): out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "expand", "0", "1"}, "", env)
	if code != 0 || !strings.Contains(out, "[[OptMem]]") {
		t.Fatalf("expand 0 1 failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 5. MCP alias (`pando mcp`) stdio JSON-RPC initialize + tools/list.
	mcpIn := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n"
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "mcp"}, mcpIn, env)
	if code != 0 || !strings.Contains(out, `"name":"zoom"`) || !strings.Contains(out, `"name":"recall"`) {
		t.Fatalf("mcp failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 6. Obsidian sync export + add note + sync import.
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "sync", "obsidian", "export", "--vault", vaultDir}, "", env)
	if code != 0 || !strings.Contains(out, "Index.md") {
		t.Fatalf("sync obsidian export failed (%d): out=%q err=%q", code, out, errOut)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "Design.md"), []byte("---\ntitle: Design\ntags: [design]\n---\n\n# Design\n\nLinks [[OptMem]] and #reversible.\n"), 0o644); err != nil {
		t.Fatalf("write note: %v", err)
	}
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "sync", "obsidian", "import", "--vault", vaultDir}, "", env)
	if code != 0 || !strings.Contains(out, "imported 1") {
		t.Fatalf("sync obsidian import failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 7. JSONL sync push.
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "sync", "jsonl", "push", "--file", jsonlPath}, "", env)
	if code != 0 || !strings.Contains(out, "pushed 5") {
		t.Fatalf("sync jsonl push failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 8. Graph export + UI handler check.
	code, out, errOut = runTestCLI([]string{"--data-dir", dataDir, "--store", "work", "graph-export", "--out", graphPath}, "", env)
	if code != 0 {
		t.Fatalf("graph-export failed (%d): out=%q err=%q", code, out, errOut)
	}
	h, err := newUIHandler(filepath.Join(dataDir, "pando", "work"), "work", graphPath)
	if err != nil {
		t.Fatalf("newUIHandler: %v", err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/graph.json", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /graph.json status = %d", rr.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("invalid graph.json: %v", err)
	}
	if payload["store"] != "work" {
		t.Fatalf("graph.json store = %v, want work", payload["store"])
	}
}

func TestWillowCLIEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "rooms-a")
	rootB := filepath.Join(tmp, "rooms-b")
	bareRepo := filepath.Join(tmp, "team.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}
	env := map[string]string{"HOME": tmp, "USER": "alice"}

	// 1. Help check.
	code, out, errOut := runTestCLI([]string{"willow", "--help"}, "", env)
	if code != 0 || !strings.Contains(out, "Usage: pando willow") || !strings.Contains(out, "mcp") {
		t.Fatalf("willow --help failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 2. Init room.
	code, out, errOut = runTestCLI([]string{"willow", "init", "sprint-1", "--root", rootA, "--json"}, "", env)
	if code != 0 || !strings.Contains(out, `"room_id":"sprint-1"`) {
		t.Fatalf("willow init failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 3. Post human message (explicit author) and verify show/view/status/log.
	code, out, errOut = runTestCLI([]string{
		"willow", "post", "sprint-1", "Shipped standalone Pando + Willow binary.",
		"--author", "alice", "--summary", "Shipped combined binary", "--root", rootA, "--json",
	}, "", env)
	if code != 0 {
		t.Fatalf("willow post failed (%d): out=%q err=%q", code, out, errOut)
	}
	var posted map[string]any
	if err := json.Unmarshal([]byte(out), &posted); err != nil {
		t.Fatalf("parse post json: %v (%q)", err, out)
	}
	evID, _ := posted["event_id"].(string)
	if len(evID) != 24 {
		t.Fatalf("unexpected event_id: %q", evID)
	}

	code, out, errOut = runTestCLI([]string{"willow", "view", "sprint-1", "--root", rootA}, "", env)
	if code != 0 || !strings.Contains(out, "Shipped combined binary") {
		t.Fatalf("willow view failed (%d): out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runTestCLI([]string{"willow", "show", "sprint-1", evID[:8], "--root", rootA}, "", env)
	if code != 0 || strings.TrimSpace(out) != "Shipped standalone Pando + Willow binary." {
		t.Fatalf("willow show failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 4. Sync to bare Git repo on a dedicated branch, build invite, and join from peer B.
	code, out, errOut = runTestCLI([]string{"willow", "sync", "sprint-1", "--git", bareRepo, "--branch", "willow", "--root", rootA, "--json"}, "", env)
	if code != 0 || !strings.Contains(out, `"pushed_events":1`) {
		t.Fatalf("willow sync git failed (%d): out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runTestCLI([]string{"willow", "invite", "sprint-1", "--root", rootA, "--json"}, "", env)
	if code != 0 {
		t.Fatalf("willow invite failed (%d): out=%q err=%q", code, out, errOut)
	}
	var inviteDoc map[string]any
	if err := json.Unmarshal([]byte(out), &inviteDoc); err != nil {
		t.Fatalf("parse invite json: %v", err)
	}
	uri, _ := inviteDoc["uri"].(string)
	if !strings.HasPrefix(uri, "willow://git/sprint-1?") {
		t.Fatalf("unexpected invite URI: %q", uri)
	}

	code, out, errOut = runTestCLI([]string{"willow", "join", uri, "--root", rootB, "--json"}, "", env)
	if code != 0 || !strings.Contains(out, `"pulled_events":1`) {
		t.Fatalf("willow join failed (%d): out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runTestCLI([]string{"willow", "status", "sprint-1", "--root", rootB, "--json"}, "", env)
	if code != 0 || !strings.Contains(out, `"events":1`) {
		t.Fatalf("willow status failed (%d): out=%q err=%q", code, out, errOut)
	}

	// 5. Willow 4-tool stdio MCP server handshake + tools/list.
	mcpIn := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"
	code, out, errOut = runTestCLI([]string{"willow", "mcp", "--room", "sprint-1", "--root", rootB}, mcpIn, env)
	if code != 0 ||
		!strings.Contains(out, `"name":"willow_view"`) ||
		!strings.Contains(out, `"name":"willow_post"`) ||
		!strings.Contains(out, `"name":"willow_show"`) ||
		!strings.Contains(out, `"name":"willow_sync"`) {
		t.Fatalf("willow mcp failed (%d): out=%q err=%q", code, out, errOut)
	}
}
