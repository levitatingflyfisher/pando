package willow

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mcpCallTool(t *testing.T, srv *MCPServer, name string, args map[string]any) map[string]any {
	t.Helper()
	resp := srv.HandleMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if resp == nil {
		t.Fatalf("tools/call %s returned nil response", name)
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call %s missing result: %v", name, resp)
	}
	return res
}

func mcpToolText(t *testing.T, res map[string]any) string {
	t.Helper()
	content, ok := res["content"].([]map[string]any)
	if !ok || len(content) == 0 {
		t.Fatalf("unexpected MCP content: %v", res)
	}
	text, _ := content[0]["text"].(string)
	return text
}

func TestMCPProtocolHandshakeToolsListAndErrors(t *testing.T) {
	root := t.TempDir()
	srv, err := NewMCPServer("", root, nil, "")
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}

	// initialize negotiates supported protocol version and falls back to 2024-11-05.
	initResp := srv.HandleMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "0.1"},
		},
	})
	initRes := initResp["result"].(map[string]any)
	if initRes["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion=%v, want 2025-03-26", initRes["protocolVersion"])
	}
	srvInfo := initRes["serverInfo"].(map[string]any)
	if srvInfo["name"] != MCPServerName || srvInfo["version"] != MCPServerVersion {
		t.Fatalf("unexpected serverInfo: %v", srvInfo)
	}
	if _, ok := initRes["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatalf("missing tools capability: %v", initRes)
	}

	fallbackResp := srv.HandleMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "1999-01-01"},
	})
	if fallbackResp["result"].(map[string]any)["protocolVersion"] != MCPDefaultProtocolVersion {
		t.Fatalf("expected fallback protocolVersion %s, got %v", MCPDefaultProtocolVersion, fallbackResp)
	}

	// Notifications must return nil (no response emitted).
	for _, method := range []string{"notifications/initialized", "notifications/cancelled", "notifications/custom"} {
		if resp := srv.HandleMessage(map[string]any{"jsonrpc": "2.0", "method": method}); resp != nil {
			t.Fatalf("notification %s should return nil, got %v", method, resp)
		}
	}

	// Ping returns empty result object.
	pingResp := srv.HandleMessage(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if pingResp["id"] != 2 || len(pingResp["result"].(map[string]any)) != 0 {
		t.Fatalf("unexpected ping response: %v", pingResp)
	}

	// tools/list exposes exactly the 4 focused tools in canonical order.
	listResp := srv.HandleMessage(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	tools := listResp["result"].(map[string]any)["tools"].([]map[string]any)
	wantNames := []string{"willow_view", "willow_post", "willow_show", "willow_sync"}
	if len(tools) != len(wantNames) {
		t.Fatalf("tools count=%d want %d", len(tools), len(wantNames))
	}
	for i, want := range wantNames {
		if tools[i]["name"] != want {
			t.Fatalf("tool[%d]=%v want %s", i, tools[i]["name"], want)
		}
		req := tools[i]["inputSchema"].(map[string]any)["required"].([]string)
		foundRoom := false
		for _, r := range req {
			if r == "room" {
				foundRoom = true
			}
		}
		if !foundRoom {
			t.Fatalf("unscoped tool %s missing 'room' in required: %v", want, req)
		}
	}

	// Scoped DefaultRoom makes 'room' optional in tool schemas.
	scoped, err := NewMCPServer("sprint-1", root, nil, "")
	if err != nil {
		t.Fatalf("NewMCPServer scoped: %v", err)
	}
	for _, tool := range scoped.ToolDefinitions() {
		req := tool["inputSchema"].(map[string]any)["required"].([]string)
		for _, r := range req {
			if r == "room" {
				t.Fatalf("scoped tool %v should not require 'room': %v", tool["name"], req)
			}
		}
	}

	// Invalid default room fails closed upfront.
	if _, err := NewMCPServer("../escape", root, nil, ""); err == nil {
		t.Fatalf("expected invalid default room to fail")
	}

	// JSON-RPC error codes.
	badMethod := srv.HandleMessage(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "resources/list"})
	if badMethod["error"].(map[string]any)["code"] != JSONRPCMethodNotFound {
		t.Fatalf("expected -32601 for unknown method, got %v", badMethod)
	}

	badTool := srv.HandleMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params":  map[string]any{"name": "nonexistent_tool", "arguments": map[string]any{}},
	})
	if badTool["error"].(map[string]any)["code"] != JSONRPCInvalidParams {
		t.Fatalf("expected -32602 for unknown tool, got %v", badTool)
	}

	badReq := srv.HandleMessage(map[string]any{"jsonrpc": "1.0", "id": 6, "method": "ping"})
	if badReq["error"].(map[string]any)["code"] != JSONRPCInvalidRequest {
		t.Fatalf("expected -32600 for invalid jsonrpc version, got %v", badReq)
	}

	nonObj := srv.HandleMessage([]any{"not", "an", "object"})
	if nonObj["error"].(map[string]any)["code"] != JSONRPCInvalidRequest {
		t.Fatalf("expected -32600 for non-object request, got %v", nonObj)
	}

	// Parse error over stdio Serve.
	var outBuf, errBuf bytes.Buffer
	if err := srv.Serve(strings.NewReader("{not valid json\n"), &outBuf, &errBuf); err != nil {
		t.Fatalf("Serve parse error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 response line, got %d: %q", len(lines), outBuf.String())
	}
	var parseErr map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &parseErr); err != nil {
		t.Fatalf("unmarshal parse error response: %v", err)
	}
	if parseErr["error"].(map[string]any)["code"] != float64(JSONRPCParseError) || parseErr["id"] != nil {
		t.Fatalf("unexpected parse error response: %v", parseErr)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected stderr output: %q", errBuf.String())
	}
}

func TestMCPPostFailClosedForBotAndAutoSummaryForHuman(t *testing.T) {
	root := t.TempDir()
	rdir, err := InitRoom("alpha", root, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewMCPServer("", root, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default kind='bot_reply' without summary fails closed with isError=true and hint.
	errRes := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":   "alpha",
		"author": "bot-claude",
		"text":   "Finished review.",
	})
	if errRes["isError"] != true {
		t.Fatalf("expected isError=true for default bot_reply without summary, got %v", errRes)
	}
	var errDoc map[string]any
	if err := json.Unmarshal([]byte(mcpToolText(t, errRes)), &errDoc); err != nil {
		t.Fatal(err)
	}
	if errDoc["ok"] != false || errDoc["code"] != "missing_summary" || errDoc["hint"] == nil {
		t.Fatalf("unexpected bot missing_summary doc: %v", errDoc)
	}

	// 1b. kind='system' without summary fails closed.
	sysErr := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":   "alpha",
		"author": "sys",
		"kind":   "system",
		"text":   "System notice without summary.",
	})
	if sysErr["isError"] != true {
		t.Fatalf("expected isError=true for system without summary, got %v", sysErr)
	}

	// 2. kind='human' without summary auto-derives a clean single-line summary.
	humanRes := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":   "alpha",
		"author": "alice",
		"kind":   "human",
		"text":   "- Review release checklist\nAlso check latency metrics.",
	})
	if humanRes["isError"] != false {
		t.Fatalf("expected isError=false for human auto-summary, got %v", humanRes)
	}
	var humanDoc map[string]any
	if err := json.Unmarshal([]byte(mcpToolText(t, humanRes)), &humanDoc); err != nil {
		t.Fatal(err)
	}
	if humanDoc["ok"] != true || humanDoc["kind"] != "human" || humanDoc["summary"] != "Review release checklist" {
		t.Fatalf("unexpected human post doc: %v", humanDoc)
	}
	humanEventID := humanDoc["event_id"].(string)
	if len(humanEventID) != 24 || len(humanDoc["digest"].(string)) != 64 {
		t.Fatalf("unexpected ids in human post doc: %v", humanDoc)
	}

	// Verify stored canonical payload has zero undocumented keys.
	rm, err := LoadRoom(rdir)
	if err != nil {
		t.Fatal(err)
	}
	storedHuman, err := rm.GetEvent(humanEventID)
	if err != nil {
		t.Fatal(err)
	}
	if len(storedHuman.Payload) != 2 || storedHuman.Payload["summary"] != "Review release checklist" {
		t.Fatalf("unexpected stored human payload: %v", storedHuman.Payload)
	}

	// 3. Explicit invalid summary on kind='human' STILL fails closed.
	for _, tc := range []struct {
		sum  string
		code string
	}{
		{"", "missing_summary"},
		{"   ", "missing_summary"},
		{"a\nb", "invalid_summary"},
		{strings.Repeat("z", 241), "summary_too_long"},
	} {
		badRes := mcpCallTool(t, srv, "willow_post", map[string]any{
			"room":    "alpha",
			"author":  "alice",
			"kind":    "human",
			"text":    "Normal prompt",
			"summary": tc.sum,
		})
		if badRes["isError"] != true {
			t.Fatalf("expected isError=true for bad summary %q, got %v", tc.sum, badRes)
		}
		var doc map[string]any
		_ = json.Unmarshal([]byte(mcpToolText(t, badRes)), &doc)
		if doc["code"] != tc.code {
			t.Fatalf("bad summary %q: got code=%v want=%s", tc.sum, doc["code"], tc.code)
		}
	}

	// 4. bot_reply with explicit summary + reply_to + model succeeds.
	botRes := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":     "alpha",
		"author":   "bot-claude",
		"text":     "Checklist verified and latency is under 10ms.",
		"summary":  "Checklist verified; latency <10ms",
		"model":    "claude",
		"reply_to": humanEventID,
	})
	if botRes["isError"] != false {
		t.Fatalf("expected bot_reply to succeed, got %v", botRes)
	}
	var botDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, botRes)), &botDoc)
	if botDoc["kind"] != "bot_reply" || botDoc["summary"] != "Checklist verified; latency <10ms" {
		t.Fatalf("unexpected bot_reply doc: %v", botDoc)
	}

	// 5. bot_reply with inline <summary>...</summary> succeeds.
	inlineRes := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":   "alpha",
		"author": "bot-gemini",
		"text":   "Detailed trace attached.\n<summary>Attached trace</summary>",
	})
	if inlineRes["isError"] != false {
		t.Fatalf("expected inline tag bot_reply to succeed, got %v", inlineRes)
	}
	var inlineDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, inlineRes)), &inlineDoc)
	if inlineDoc["summary"] != "Attached trace" {
		t.Fatalf("unexpected inline summary doc: %v", inlineDoc)
	}

	// 6. Invalid reply_to fails closed with invalid_before_u.
	badReply := mcpCallTool(t, srv, "willow_post", map[string]any{
		"room":     "alpha",
		"author":   "bot-claude",
		"text":     "Replying to missing event",
		"summary":  "Bad reply",
		"reply_to": strings.Repeat("f", 24),
	})
	if badReply["isError"] != true {
		t.Fatalf("expected invalid reply_to error, got %v", badReply)
	}
	var badReplyDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, badReply)), &badReplyDoc)
	if badReplyDoc["code"] != "invalid_before_u" {
		t.Fatalf("expected invalid_before_u, got %v", badReplyDoc)
	}
}

func TestMCPViewAndShowLargeBlobAndMissingRoom(t *testing.T) {
	root := t.TempDir()
	rdir, err := InitRoom("logs", root, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hugeLog := "BUILD START\n" + strings.Repeat("L", 20000) + "\nBUILD END"
	hlc := int64(1000)
	blobEv, err := PostEvent(rdir, PostEventOptions{
		Author:     "ci-bot",
		Kind:       "bot_reply",
		Text:       hugeLog,
		Summary:    "20 KB build log attached",
		HasSummary: true,
		HLCMS:      &hlc,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewMCPServer("logs", root, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// Markdown view omits 'room' using DefaultRoom and compacts the 20 KB blob.
	mdRes := mcpCallTool(t, srv, "willow_view", map[string]any{"max_bytes": 4096})
	if mdRes["isError"] != false {
		t.Fatalf("willow_view md failed: %v", mdRes)
	}
	mdText := mcpToolText(t, mdRes)
	if len(mdText) > 4096 ||
		!strings.Contains(mdText, "20 KB build log attached") ||
		!strings.Contains(mdText, "pando willow show logs "+blobEv.EventID) {
		t.Fatalf("unexpected compacted md view (len=%d):\n%s", len(mdText), mdText)
	}

	// JSON view stays within DefaultMaxViewBytes and marks compacted=true.
	jsonRes := mcpCallTool(t, srv, "willow_view", map[string]any{"format": "json"})
	if jsonRes["isError"] != false {
		t.Fatalf("willow_view json failed: %v", jsonRes)
	}
	jsonText := mcpToolText(t, jsonRes)
	if len(jsonText) > DefaultMaxViewBytes {
		t.Fatalf("willow_view json exceeded default max bytes: %d", len(jsonText))
	}
	var viewObj map[string]any
	if err := json.Unmarshal([]byte(jsonText), &viewObj); err != nil {
		t.Fatal(err)
	}
	events := viewObj["events"].([]any)
	firstPayload := events[0].(map[string]any)["payload"].(map[string]any)
	if viewObj["room_id"] != "logs" || firstPayload["compacted"] != true {
		t.Fatalf("unexpected json view: %v", viewObj)
	}

	// willow_show retrieves verbatim text using a 6-char hex prefix.
	showText := mcpCallTool(t, srv, "willow_show", map[string]any{"event_id": blobEv.EventID[:6]})
	if showText["isError"] != false || mcpToolText(t, showText) != hugeLog {
		t.Fatalf("willow_show prefix text mismatch: isError=%v len=%d", showText["isError"], len(mcpToolText(t, showText)))
	}

	// willow_show JSON format returns complete event record.
	showJSON := mcpCallTool(t, srv, "willow_show", map[string]any{"event_id": blobEv.EventID, "format": "json"})
	if showJSON["isError"] != false {
		t.Fatalf("willow_show json failed: %v", showJSON)
	}
	var evDoc map[string]any
	if err := json.Unmarshal([]byte(mcpToolText(t, showJSON)), &evDoc); err != nil {
		t.Fatal(err)
	}
	if evDoc["event_id"] != blobEv.EventID || evDoc["payload"].(map[string]any)["text"] != hugeLog {
		t.Fatalf("willow_show json content mismatch")
	}

	// Nonexistent room returns structured room_not_found error with init hint.
	missingRoom := mcpCallTool(t, srv, "willow_view", map[string]any{"room": "does-not-exist"})
	if missingRoom["isError"] != true {
		t.Fatalf("expected room_not_found error, got %v", missingRoom)
	}
	var missingDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, missingRoom)), &missingDoc)
	if missingDoc["code"] != "room_not_found" || !strings.Contains(missingDoc["hint"].(string), "pando willow init") {
		t.Fatalf("unexpected room_not_found doc: %v", missingDoc)
	}

	// Nonexistent event returns structured event_not_found error.
	missingEv := mcpCallTool(t, srv, "willow_show", map[string]any{"event_id": "deadbeef"})
	if missingEv["isError"] != true {
		t.Fatalf("expected event_not_found error, got %v", missingEv)
	}
	var missingEvDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, missingEv)), &missingEvDoc)
	if missingEvDoc["code"] != "event_not_found" {
		t.Fatalf("unexpected event_not_found doc: %v", missingEvDoc)
	}
}

func TestMCPSyncDirAndLoopbackHTTP(t *testing.T) {
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "peer-a")
	rootB := filepath.Join(tmp, "peer-b")
	shared := filepath.Join(tmp, "shared-dir")

	dirA, err := InitRoom("sync-room", rootA, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	dirB, err := InitRoom("sync-room", rootB, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	hlc1 := int64(1000)
	if _, err := PostEvent(dirA, PostEventOptions{Author: "alice", Text: "First prompt from peer A", HLCMS: &hlc1}); err != nil {
		t.Fatal(err)
	}

	srvA, err := NewMCPServer("sync-room", rootA, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	srvB, err := NewMCPServer("sync-room", rootB, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// Flagless sync before any remote is saved fails closed.
	noRemote := mcpCallTool(t, srvA, "willow_sync", map[string]any{})
	if noRemote["isError"] != true {
		t.Fatalf("expected no_saved_remote error, got %v", noRemote)
	}
	var noRemoteDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, noRemote)), &noRemoteDoc)
	if noRemoteDoc["code"] != "no_saved_remote" {
		t.Fatalf("unexpected no_saved_remote doc: %v", noRemoteDoc)
	}

	// Partial remote params fail closed.
	partial := mcpCallTool(t, srvA, "willow_sync", map[string]any{"remote_kind": "dir"})
	if partial["isError"] != true {
		t.Fatalf("expected invalid_remote error, got %v", partial)
	}
	var partialDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, partial)), &partialDoc)
	if partialDoc["code"] != "invalid_remote" {
		t.Fatalf("unexpected invalid_remote doc: %v", partialDoc)
	}

	// Explicit dir sync saves remote in room.json by default.
	syncA1 := mcpCallTool(t, srvA, "willow_sync", map[string]any{"remote_kind": "dir", "target": shared})
	if syncA1["isError"] != false {
		t.Fatalf("syncA1 failed: %v", syncA1)
	}
	var docA1 map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, syncA1)), &docA1)
	if docA1["ok"] != true || docA1["pushed_events"] != float64(1) {
		t.Fatalf("unexpected syncA1 doc: %v", docA1)
	}
	savedA, err := ReadRoomRemote(dirA)
	if err != nil || savedA == nil || savedA.Transport != "dir" || savedA.Target != shared {
		t.Fatalf("unexpected saved remote A: %+v err=%v", savedA, err)
	}

	// Peer B pulls via explicit dir sync, posts a reply, then runs flagless willow_sync.
	syncB1 := mcpCallTool(t, srvB, "willow_sync", map[string]any{"remote_kind": "dir", "target": shared})
	if syncB1["isError"] != false {
		t.Fatalf("syncB1 failed: %v", syncB1)
	}
	var docB1 map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, syncB1)), &docB1)
	if docB1["pulled_events"] != float64(1) {
		t.Fatalf("expected 1 pulled event on B, got %v", docB1)
	}

	postB := mcpCallTool(t, srvB, "willow_post", map[string]any{
		"author":  "bot-b",
		"text":    "Reply from peer B",
		"summary": "Peer B replied",
	})
	if postB["isError"] != false {
		t.Fatalf("postB failed: %v", postB)
	}

	syncB2 := mcpCallTool(t, srvB, "willow_sync", map[string]any{})
	if syncB2["isError"] != false {
		t.Fatalf("flagless syncB2 failed: %v", syncB2)
	}
	var docB2 map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, syncB2)), &docB2)
	if docB2["pushed_events"] != float64(1) {
		t.Fatalf("expected 1 pushed event from flagless syncB2, got %v", docB2)
	}

	syncA2 := mcpCallTool(t, srvA, "willow_sync", map[string]any{})
	if syncA2["isError"] != false {
		t.Fatalf("flagless syncA2 failed: %v", syncA2)
	}
	var docA2 map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, syncA2)), &docA2)
	rmB, err := LoadRoom(dirB)
	if err != nil {
		t.Fatal(err)
	}
	if docA2["pulled_events"] != float64(1) || docA2["digest"] != rmB.Digest() {
		t.Fatalf("expected converged digest %s, got %v", rmB.Digest(), docA2)
	}

	// Live loopback HTTP relay sync via willow_sync with auth_token + saved remote.
	srvRoot := filepath.Join(tmp, "srv")
	peerHTTPRoot := filepath.Join(tmp, "peer-http")
	srvDir, err := InitRoom("http-mcp", srvRoot, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	peerDir, err := InitRoom("http-mcp", peerHTTPRoot, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hlc2 := int64(2000)
	if _, err := PostEvent(srvDir, PostEventOptions{Author: "alice", Text: "Relay ready", HLCMS: &hlc2}); err != nil {
		t.Fatal(err)
	}

	const token = "mcp-relay-secret"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addrCh := make(chan string, 1)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ServeHTTP(ctx, srvDir, "127.0.0.1:0", token, func(_, addr string) {
			addrCh <- addr
		})
	}()
	var httpURL string
	select {
	case addr := <-addrCh:
		httpURL = "http://" + addr
	case err := <-srvDone:
		t.Fatalf("ServeHTTP exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ServeHTTP")
	}

	mcpHTTP, err := NewMCPServer("http-mcp", peerHTTPRoot, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	resHTTP := mcpCallTool(t, mcpHTTP, "willow_sync", map[string]any{
		"remote_kind": "http",
		"target":      httpURL,
		"auth_token":  token,
	})
	if resHTTP["isError"] != false {
		t.Fatalf("HTTP willow_sync failed: %v", resHTTP)
	}
	var httpDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, resHTTP)), &httpDoc)
	srvRoom, _ := LoadRoom(srvDir)
	if httpDoc["pulled_events"] != float64(1) || httpDoc["digest"] != srvRoom.Digest() {
		t.Fatalf("unexpected HTTP willow_sync doc: %v", httpDoc)
	}

	// Post locally and push via flagless willow_sync using saved auth_token.
	hlc3 := int64(2010)
	if _, err := PostEvent(peerDir, PostEventOptions{Author: "bob", Text: "Pushed over saved HTTP", HLCMS: &hlc3}); err != nil {
		t.Fatal(err)
	}
	resFlagless := mcpCallTool(t, mcpHTTP, "willow_sync", map[string]any{})
	if resFlagless["isError"] != false {
		t.Fatalf("flagless HTTP willow_sync failed: %v", resFlagless)
	}
	var flaglessDoc map[string]any
	_ = json.Unmarshal([]byte(mcpToolText(t, resFlagless)), &flaglessDoc)
	srvRoomAfter, _ := LoadRoom(srvDir)
	peerRoomAfter, _ := LoadRoom(peerDir)
	if flaglessDoc["pushed_events"] != float64(1) || srvRoomAfter.Digest() != peerRoomAfter.Digest() {
		t.Fatalf("flagless HTTP convergence failed: doc=%v srv=%s peer=%s", flaglessDoc, srvRoomAfter.Digest(), peerRoomAfter.Digest())
	}

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("ServeHTTP shutdown: %v", err)
	}
}

func TestMCPServeStdioLargeBlobAndPythonParity(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "rooms")
	shared := filepath.Join(tmp, "shared")
	if _, err := InitRoom("live-mcp", root, nil, nil, ""); err != nil {
		t.Fatal(err)
	}

	srv, err := NewMCPServer("live-mcp", root, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// Include a >100 KiB blob to verify Serve handles lines far larger than 64 KiB.
	bigBlob := "START\n" + strings.Repeat("0123456789abcdef", 7000) + "\nEND"
	messages := []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{}},
		},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "ping"},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
		{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "willow_post",
				"arguments": map[string]any{
					"author": "alice",
					"kind":   "human",
					"text":   "## MCP stdio check\n" + bigBlob,
				},
			},
		},
		{
			"jsonrpc": "2.0",
			"id":      5,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "willow_view",
				"arguments": map[string]any{"format": "markdown"},
			},
		},
		{
			"jsonrpc": "2.0",
			"id":      6,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "willow_sync",
				"arguments": map[string]any{"remote_kind": "dir", "target": shared},
			},
		},
	}

	var input strings.Builder
	for _, m := range messages {
		raw, err := CanonicalJSON(m)
		if err != nil {
			t.Fatal(err)
		}
		input.WriteString(raw)
		input.WriteByte('\n')
	}

	var stdout, stderr bytes.Buffer
	if err := srv.Serve(strings.NewReader(input.String()), &stdout, &stderr); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr, got %q", stderr.String())
	}

	outLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(outLines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses (7 inputs minus 1 notification), got %d", len(outLines))
	}
	var responses []map[string]any
	for i, line := range outLines {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("stdout line %d is not valid JSON: %v\n%s", i, err, line)
		}
		responses = append(responses, r)
		if r["id"] != float64(i+1) {
			t.Fatalf("response[%d] id=%v want %d", i, r["id"], i+1)
		}
	}

	postContent := responses[3]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var postDoc map[string]any
	if err := json.Unmarshal([]byte(postContent), &postDoc); err != nil {
		t.Fatal(err)
	}
	if postDoc["ok"] != true || postDoc["summary"] != "MCP stdio check" {
		t.Fatalf("unexpected postDoc: %v", postDoc)
	}
	viewMD := responses[4]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(viewMD, "# Willow Room: live-mcp") || !strings.Contains(viewMD, "MCP stdio check") {
		t.Fatalf("unexpected viewMD:\n%s", viewMD)
	}
	syncContent := responses[5]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var syncDoc map[string]any
	if err := json.Unmarshal([]byte(syncContent), &syncDoc); err != nil {
		t.Fatal(err)
	}
	if syncDoc["pushed_events"] != float64(1) || syncDoc["digest"] != postDoc["digest"] {
		t.Fatalf("unexpected syncDoc: %v", syncDoc)
	}

	// Verify tool list names & initialize serverInfo match the Willow MCP contract.
	goInit := responses[0]["result"].(map[string]any)
	goSrvInfo := goInit["serverInfo"].(map[string]any)
	if goSrvInfo["name"] != MCPServerName || goSrvInfo["version"] != MCPServerVersion {
		t.Fatalf("serverInfo mismatch: got=%v want=%s/%s", goSrvInfo, MCPServerName, MCPServerVersion)
	}
	if goInit["instructions"] != MCPServerInstructions {
		t.Fatalf("instructions mismatch:\ngot:  %q\nwant: %q", goInit["instructions"], MCPServerInstructions)
	}
	wantToolNames := []string{"willow_view", "willow_post", "willow_show", "willow_sync"}
	goTools := responses[2]["result"].(map[string]any)["tools"].([]any)
	if len(goTools) != len(wantToolNames) {
		t.Fatalf("tool count mismatch: got=%d want=%d", len(goTools), len(wantToolNames))
	}
	for i, wantName := range wantToolNames {
		if goTools[i].(map[string]any)["name"] != wantName {
			t.Fatalf("tool[%d] mismatch: got=%v want=%s", i, goTools[i].(map[string]any)["name"], wantName)
		}
	}
}
