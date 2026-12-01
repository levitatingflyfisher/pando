package willow

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	MCPServerName             = "pando-willow"
	MCPServerVersion          = "1.0.0"
	MCPDefaultProtocolVersion = "2024-11-05"

	MCPServerInstructions = "Willow BFT CRDT room tools. Use willow_view to read bounded room context, " +
		"willow_post to append events (bot_reply and system require a 1-240 char " +
		"single-line summary; human auto-derives one when omitted), willow_show to " +
		"fetch verbatim event or blob content, and willow_sync to synchronize with " +
		"the room remote."

	JSONRPCParseError     = -32700
	JSONRPCInvalidRequest = -32600
	JSONRPCMethodNotFound = -32601
	JSONRPCInvalidParams  = -32602
	JSONRPCInternalError  = -32603
)

var mcpSupportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

func jsonrpcResult(reqID any, result map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  result,
	}
}

func jsonrpcError(reqID any, code int, message string, data any) map[string]any {
	errObj := map[string]any{
		"code":    code,
		"message": message,
	}
	if data != nil {
		errObj["data"] = data
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error":   errObj,
	}
}

func mcpToolOK(text string) map[string]any {
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
		"isError": false,
	}
}

func mcpToolError(message, code, hint string) map[string]any {
	if code == "" {
		code = "room_error"
	}
	payload := map[string]any{
		"ok":    false,
		"code":  code,
		"error": message,
	}
	if hint != "" {
		payload["hint"] = hint
	}
	raw, _ := CanonicalJSON(payload)
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": raw},
		},
		"isError": true,
	}
}

func mcpToolErrorFromErr(err error) map[string]any {
	code, hint := errorCodeAndHint(err)
	if code == "room_not_found" && hint == "" {
		hint = "Initialize the room with 'pando willow init <room>' or 'pando willow join <uri>' first."
	}
	return mcpToolError(err.Error(), code, hint)
}

func mcpOptStr(args map[string]any, key string) (string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, roomErrCoded("invalid_"+key, "", "'%s' must be a string", key)
	}
	return s, true, nil
}

func mcpReqStr(args map[string]any, key string, allowEmpty bool) (string, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", roomErrCoded("missing_"+key, "", "missing required argument '%s'", key)
	}
	s, ok := raw.(string)
	if !ok {
		return "", roomErrCoded("invalid_"+key, "", "'%s' must be a string", key)
	}
	if !allowEmpty && strings.TrimSpace(s) == "" {
		return "", roomErrCoded("invalid_"+key, "", "'%s' must be a non-empty string", key)
	}
	return s, nil
}

func mcpExtractInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case int32:
		return int(v), true
	case json.Number:
		s := v.String()
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return n, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

// MCPServer is a stdlib newline-delimited JSON-RPC 2.0 MCP server exposing
// 4 focused Willow room tools: willow_view, willow_post, willow_show, willow_sync.
type MCPServer struct {
	DefaultRoom string
	Root        string
	Getenv      func(string) string
	Home        string
}

// NewMCPServer creates and validates an MCPServer. When defaultRoom is non-empty,
// it is validated upfront and becomes the default room for tool calls that omit "room".
func NewMCPServer(defaultRoom, root string, getenv func(string) string, home string) (*MCPServer, error) {
	var validRoom string
	if defaultRoom != "" {
		var err error
		validRoom, err = ValidateRoomName(defaultRoom)
		if err != nil {
			return nil, err
		}
	}
	return &MCPServer{
		DefaultRoom: validRoom,
		Root:        root,
		Getenv:      getenv,
		Home:        home,
	}, nil
}

// ToolDefinitions returns the exact 4 MCP tool descriptors in canonical order.
func (s *MCPServer) ToolDefinitions() []map[string]any {
	roomDesc := "Willow room name."
	roomReq := []string{"room"}
	if s.DefaultRoom != "" {
		roomDesc = fmt.Sprintf("Room name (optional; defaults to '%s').", s.DefaultRoom)
		roomReq = []string{}
	}
	roomProp := map[string]any{
		"type":        "string",
		"description": roomDesc,
	}

	viewReq := append([]string{}, roomReq...)
	postReq := append(append([]string{}, roomReq...), "author", "text")
	showReq := append(append([]string{}, roomReq...), "event_id")
	syncReq := append([]string{}, roomReq...)

	return []map[string]any{
		{
			"name": "willow_view",
			"description": "Render a bounded Willow room view (default <= 32 KiB) in markdown " +
				"or JSON, keeping event summaries intact while compacting large blobs.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"room": roomProp,
					"max_bytes": map[string]any{
						"type":        "integer",
						"default":     DefaultMaxViewBytes,
						"minimum":     MinViewBytes,
						"description": "Strict UTF-8 byte ceiling (default 32768).",
					},
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{"markdown", "json"},
						"default":     "markdown",
						"description": "Output format: 'markdown' (default) or 'json'.",
					},
				},
				"required":             viewReq,
				"additionalProperties": false,
			},
		},
		{
			"name": "willow_post",
			"description": "Append an immutable event to a Willow room. Defaults to kind='bot_reply' " +
				"(requires a 1-240 char single-line summary or inline <summary>...</summary>). " +
				"When kind='human' and summary is omitted, a single-line summary is auto-derived.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"room": roomProp,
					"author": map[string]any{
						"type":        "string",
						"description": "Author identifier (bot or human name).",
					},
					"text": map[string]any{
						"type":        "string",
						"description": "Event body text (may end with <summary>...</summary>).",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{"bot_reply", "human", "lease", "system"},
						"default":     "bot_reply",
						"description": "Event kind (default 'bot_reply').",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Single-line trimmed summary (1-240 chars). Required for bot_reply/system unless provided inline.",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model identifier for bot replies.",
					},
					"reply_to": map[string]any{
						"type":        "string",
						"description": "Optional 24-hex parent event_id in causal before(u).",
					},
				},
				"required":             postReq,
				"additionalProperties": false,
			},
		},
		{
			"name": "willow_show",
			"description": "Fetch full verbatim text or complete JSON of any room event or " +
				"compacted blob by full 24-hex event_id or unambiguous >= 4-char hex prefix.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"room": roomProp,
					"event_id": map[string]any{
						"type":        "string",
						"description": "Full 24-hex event_id or unambiguous >= 4-char hex prefix.",
					},
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{"text", "json"},
						"default":     "text",
						"description": "Output format: 'text' (default) or 'json'.",
					},
				},
				"required":             showReq,
				"additionalProperties": false,
			},
		},
		{
			"name": "willow_sync",
			"description": "Synchronize a Willow room using its saved room.json remote (omit " +
				"remote_kind and target) or an explicit git, ssh, http, or dir remote.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"room": roomProp,
					"remote_kind": map[string]any{
						"type":        "string",
						"enum":        []string{"dir", "git", "http", "ssh"},
						"description": "Explicit transport: git, ssh, http, or dir.",
					},
					"target": map[string]any{
						"type":        "string",
						"description": "Remote URL, SSH target, or directory path.",
					},
					"branch": map[string]any{
						"type":        "string",
						"description": "Git branch name (default 'main').",
					},
					"auth_token": map[string]any{
						"type":        "string",
						"description": "Optional Bearer token for HTTP relay sync.",
					},
					"save": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Persist explicit remote to room.json (default true).",
					},
				},
				"required":             syncReq,
				"additionalProperties": false,
			},
		},
	}
}

func (s *MCPServer) resolveRoomDir(args map[string]any) (string, string, error) {
	rawRoom, exists := args["room"]
	var roomName string
	if !exists || rawRoom == nil {
		if s.DefaultRoom == "" {
			return "", "", roomErrCoded(
				"missing_room",
				"Pass 'room' in tool arguments or launch with 'pando willow mcp --room <name>'.",
				"missing required 'room' argument",
			)
		}
		roomName = s.DefaultRoom
	} else if str, ok := rawRoom.(string); ok {
		trimmed := strings.TrimSpace(str)
		if trimmed == "" {
			if s.DefaultRoom == "" {
				return "", "", roomErrCoded(
					"missing_room",
					"Pass 'room' in tool arguments or launch with 'pando willow mcp --room <name>'.",
					"missing required 'room' argument",
				)
			}
			roomName = s.DefaultRoom
		} else {
			valid, err := ValidateRoomName(trimmed)
			if err != nil {
				return "", "", err
			}
			roomName = valid
		}
	} else {
		return "", "", roomErrCoded("invalid_room_name", "", "'room' must be a string")
	}

	rdir, err := RoomDir(roomName, s.Root, s.Getenv, s.Home)
	if err != nil {
		return "", "", err
	}
	return roomName, rdir, nil
}

func (s *MCPServer) toolWillowView(args map[string]any) (map[string]any, error) {
	_, rdir, err := s.resolveRoomDir(args)
	if err != nil {
		return nil, err
	}

	maxBytes := DefaultMaxViewBytes
	if rawMax, exists := args["max_bytes"]; exists && rawMax != nil {
		if _, isBool := rawMax.(bool); isBool {
			return nil, roomErrCoded("invalid_max_bytes", "", "max_bytes must be an integer >= %d", MinViewBytes)
		}
		parsed, ok := mcpExtractInt(rawMax)
		if !ok {
			return nil, roomErrCoded("invalid_max_bytes", "", "max_bytes must be an integer >= %d", MinViewBytes)
		}
		maxBytes = parsed
	}

	format := "markdown"
	if rawFmt, exists := args["format"]; exists && rawFmt != nil {
		str, ok := rawFmt.(string)
		if !ok || (str != "markdown" && str != "md" && str != "json") {
			return nil, roomErrCoded("invalid_format", "", "unsupported format %v: expected 'markdown' or 'json'", rawFmt)
		}
		format = str
	}

	rm, err := LoadRoom(rdir)
	if err != nil {
		return nil, err
	}
	if format == "json" {
		view, err := rm.RenderView(maxBytes)
		if err != nil {
			return nil, err
		}
		raw, err := CanonicalJSON(view)
		if err != nil {
			return nil, err
		}
		return mcpToolOK(raw), nil
	}
	md, err := rm.RenderMarkdown(maxBytes)
	if err != nil {
		return nil, err
	}
	return mcpToolOK(md), nil
}

func (s *MCPServer) toolWillowPost(args map[string]any) (map[string]any, error) {
	roomName, rdir, err := s.resolveRoomDir(args)
	if err != nil {
		return nil, err
	}
	author, err := mcpReqStr(args, "author", false)
	if err != nil {
		return nil, err
	}
	text, err := mcpReqStr(args, "text", true)
	if err != nil {
		return nil, err
	}
	kind, hasKind, err := mcpOptStr(args, "kind")
	if err != nil {
		return nil, err
	}
	if !hasKind {
		kind = "bot_reply"
	} else if !validKinds[kind] {
		return nil, roomErrCoded(
			"invalid_kind",
			"Use one of: bot_reply, human, lease, system.",
			"invalid event kind %q: expected one of [bot_reply human lease system]",
			kind,
		)
	}
	summary, hasSummary, err := mcpOptStr(args, "summary")
	if err != nil {
		return nil, err
	}
	model, _, err := mcpOptStr(args, "model")
	if err != nil {
		return nil, err
	}
	replyTo, hasReplyTo, err := mcpOptStr(args, "reply_to")
	if err != nil {
		return nil, err
	}
	if hasReplyTo && replyTo == "" {
		return nil, roomErrCoded("invalid_before_u", "", "reply_to %q is not a delivered event in room %q", replyTo, roomName)
	}

	ev, err := PostEvent(rdir, PostEventOptions{
		Author:     author,
		Text:       text,
		Summary:    summary,
		HasSummary: hasSummary,
		Kind:       kind,
		ReplyTo:    replyTo,
		Model:      model,
	})
	if err != nil {
		return nil, err
	}
	rm, err := LoadRoom(rdir)
	if err != nil {
		return nil, err
	}
	summaryVal, _ := ev.Payload["summary"].(string)
	result := map[string]any{
		"ok":       true,
		"room_id":  ev.RoomID,
		"event_id": ev.EventID,
		"author":   ev.Author,
		"kind":     ev.Kind,
		"summary":  summaryVal,
		"digest":   rm.Digest(),
		"heads":    rm.Heads(),
	}
	raw, err := CanonicalJSON(result)
	if err != nil {
		return nil, err
	}
	return mcpToolOK(raw), nil
}

func (s *MCPServer) toolWillowShow(args map[string]any) (map[string]any, error) {
	_, rdir, err := s.resolveRoomDir(args)
	if err != nil {
		return nil, err
	}
	eventID, err := mcpReqStr(args, "event_id", false)
	if err != nil {
		return nil, err
	}
	format := "text"
	if rawFmt, exists := args["format"]; exists && rawFmt != nil {
		str, ok := rawFmt.(string)
		if !ok || (str != "text" && str != "json") {
			return nil, roomErrCoded("invalid_format", "", "unsupported format %v: expected 'text' or 'json'", rawFmt)
		}
		format = str
	}

	rm, err := LoadRoom(rdir)
	if err != nil {
		return nil, err
	}
	ev, err := rm.GetEvent(eventID)
	if err != nil {
		return nil, err
	}
	if format == "json" {
		raw, err := CanonicalJSON(ev.ToMap())
		if err != nil {
			return nil, err
		}
		return mcpToolOK(raw), nil
	}
	return mcpToolOK(eventTextString(ev)), nil
}

func (s *MCPServer) toolWillowSync(args map[string]any) (map[string]any, error) {
	_, rdir, err := s.resolveRoomDir(args)
	if err != nil {
		return nil, err
	}
	remoteKind, hasRemoteKind, err := mcpOptStr(args, "remote_kind")
	if err != nil {
		return nil, err
	}
	target, hasTarget, err := mcpOptStr(args, "target")
	if err != nil {
		return nil, err
	}
	branch, _, err := mcpOptStr(args, "branch")
	if err != nil {
		return nil, err
	}
	authToken, hasAuthToken, err := mcpOptStr(args, "auth_token")
	if err != nil {
		return nil, err
	}

	save := true
	if rawSave, exists := args["save"]; exists && rawSave != nil {
		b, ok := rawSave.(bool)
		if !ok {
			return nil, roomErrCoded("invalid_save", "", "'save' must be a boolean")
		}
		save = b
	}

	if hasRemoteKind != hasTarget {
		return nil, roomErrCoded(
			"invalid_remote",
			"Omit remote_kind and target for flagless sync, or pass both explicitly.",
			"provide both 'remote_kind' and 'target', or omit both to use the saved remote",
		)
	}

	var res SyncResult
	if !hasRemoteKind {
		saved, rerr := ReadRoomRemote(rdir)
		if rerr != nil {
			return nil, rerr
		}
		if saved == nil {
			return nil, roomErrCoded(
				"no_saved_remote",
				"Provide remote_kind ('git'|'ssh'|'http'|'dir') and target, or join/sync the room first.",
				"no saved remote in room.json",
			)
		}
		eff := *saved
		if hasAuthToken && eff.Transport == "http" {
			eff.AuthToken = authToken
		}
		res, err = SyncWithRemote(rdir, eff, 15*time.Second)
		if err != nil {
			return nil, err
		}
	} else {
		if !validTransports[remoteKind] {
			return nil, roomErrCoded(
				"invalid_transport",
				"",
				"invalid remote_kind %q: expected one of [dir git http ssh]",
				remoteKind,
			)
		}
		switch remoteKind {
		case "git":
			effBranch := branch
			if effBranch == "" {
				effBranch = "main"
			}
			res, err = SyncGit(rdir, target, effBranch, 4)
			if err != nil {
				return nil, err
			}
			if save {
				if _, serr := SaveRoomRemote(rdir, "git", target, effBranch, ""); serr != nil {
					return nil, serr
				}
			}
		case "ssh":
			res, err = SyncSSH(rdir, target)
			if err != nil {
				return nil, err
			}
			if save {
				if _, serr := SaveRoomRemote(rdir, "ssh", target, "", ""); serr != nil {
					return nil, serr
				}
			}
		case "dir":
			res, err = SyncDir(rdir, target)
			if err != nil {
				return nil, err
			}
			if save {
				if _, serr := SaveRoomRemote(rdir, "dir", target, "", ""); serr != nil {
					return nil, serr
				}
			}
		case "http":
			res, err = SyncHTTP(rdir, target, authToken, 15*time.Second)
			if err != nil {
				return nil, err
			}
			if save {
				if _, serr := SaveRoomRemote(rdir, "http", target, "", authToken); serr != nil {
					return nil, serr
				}
			}
		}
	}

	heads := res.Heads
	if heads == nil {
		heads = []string{}
	}
	payload := map[string]any{
		"ok":                 true,
		"room_id":            res.RoomID,
		"transport":          res.Transport,
		"pulled_events":      res.PulledEvents,
		"pulled_summaries":   res.PulledSummaries,
		"pushed_events":      res.PushedEvents,
		"pushed_summaries":   res.PushedSummaries,
		"quarantined_events": res.QuarantinedEvents,
		"rejected_events":    res.RejectedEvents,
		"rejected_summaries": res.RejectedSummaries,
		"digest":             res.Digest,
		"heads":              heads,
	}
	raw, err := CanonicalJSON(payload)
	if err != nil {
		return nil, err
	}
	return mcpToolOK(raw), nil
}

// CallTool dispatches one MCP tool call. Returns (result, true) for known tools,
// or (nil, false) when name is unknown.
func (s *MCPServer) CallTool(name string, arguments map[string]any) (map[string]any, bool) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	var (
		res map[string]any
		err error
	)
	switch name {
	case "willow_view":
		res, err = s.toolWillowView(arguments)
	case "willow_post":
		res, err = s.toolWillowPost(arguments)
	case "willow_show":
		res, err = s.toolWillowShow(arguments)
	case "willow_sync":
		res, err = s.toolWillowSync(arguments)
	default:
		return nil, false
	}
	if err != nil {
		return mcpToolErrorFromErr(err), true
	}
	return res, true
}

// HandleMessage processes one decoded JSON-RPC 2.0 message and returns a response
// object, or nil for notifications that must not emit a response.
func (s *MCPServer) HandleMessage(msg any) map[string]any {
	obj, ok := msg.(map[string]any)
	if !ok || obj == nil {
		return jsonrpcError(nil, JSONRPCInvalidRequest, "Invalid Request: expected object", nil)
	}

	reqID, hasID := obj["id"]
	isNotification := !hasID
	method, methodOK := obj["method"].(string)
	version, _ := obj["jsonrpc"].(string)

	if version != "2.0" || !methodOK || method == "" {
		if isNotification {
			return nil
		}
		return jsonrpcError(reqID, JSONRPCInvalidRequest, "Invalid Request", nil)
	}

	if method == "notifications/initialized" || method == "notifications/cancelled" ||
		(isNotification && strings.HasPrefix(method, "notifications/")) {
		return nil
	}

	switch method {
	case "initialize":
		proto := MCPDefaultProtocolVersion
		if params, ok := obj["params"].(map[string]any); ok {
			if clientProto, ok := params["protocolVersion"].(string); ok && mcpSupportedProtocolVersions[clientProto] {
				proto = clientProto
			}
		}
		return jsonrpcResult(reqID, map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{
				"name":    MCPServerName,
				"version": MCPServerVersion,
			},
			"instructions": MCPServerInstructions,
		})

	case "ping":
		return jsonrpcResult(reqID, map[string]any{})

	case "tools/list":
		return jsonrpcResult(reqID, map[string]any{"tools": s.ToolDefinitions()})

	case "tools/call":
		params, ok := obj["params"].(map[string]any)
		if !ok || params == nil {
			return jsonrpcError(reqID, JSONRPCInvalidParams, "Invalid params: expected object", nil)
		}
		name, ok := params["name"].(string)
		if !ok || name == "" {
			return jsonrpcError(reqID, JSONRPCInvalidParams, "Invalid params: 'name' must be a non-empty string", nil)
		}
		var arguments map[string]any
		rawArgs, hasArgs := params["arguments"]
		if !hasArgs || rawArgs == nil {
			arguments = map[string]any{}
		} else {
			castArgs, ok := rawArgs.(map[string]any)
			if !ok {
				return jsonrpcError(reqID, JSONRPCInvalidParams, "Invalid params: 'arguments' must be an object", nil)
			}
			arguments = castArgs
		}
		result, found := s.CallTool(name, arguments)
		if !found {
			return jsonrpcError(reqID, JSONRPCInvalidParams, fmt.Sprintf("Unknown tool: %s", name), nil)
		}
		return jsonrpcResult(reqID, result)
	}

	if isNotification {
		return nil
	}
	return jsonrpcError(reqID, JSONRPCMethodNotFound, fmt.Sprintf("Method not found: %s", method), nil)
}

// Serve serves newline-delimited JSON-RPC 2.0 MCP requests from in to out until EOF.
// Only JSON-RPC responses are written to out; internal diagnostics go exclusively to errOut.
func (s *MCPServer) Serve(in io.Reader, out io.Writer, errOut io.Writer) error {
	if in == nil {
		return nil
	}
	reader := bufio.NewReader(in)
	writeResp := func(obj map[string]any) error {
		raw, err := CanonicalJSON(obj)
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, raw+"\n")
		return err
	}

	for {
		rawLine, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		line := strings.TrimSpace(rawLine)
		if line != "" {
			decoded, jerr := decodeJSONUseNumber([]byte(line))
			if jerr != nil {
				if werr := writeResp(jsonrpcError(nil, JSONRPCParseError, fmt.Sprintf("Parse error: %v", jerr), nil)); werr != nil {
					return werr
				}
			} else {
				resp := s.safeHandleMessage(decoded, errOut)
				if resp != nil {
					if werr := writeResp(resp); werr != nil {
						return werr
					}
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

func (s *MCPServer) safeHandleMessage(decoded any, errOut io.Writer) (resp map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			if errOut != nil {
				_, _ = fmt.Fprintf(errOut, "willow mcp internal error: %v\n", r)
			}
			if obj, ok := decoded.(map[string]any); ok {
				if reqID, hasID := obj["id"]; hasID {
					resp = jsonrpcError(reqID, JSONRPCInternalError, fmt.Sprintf("Internal error: %v", r), nil)
				}
			}
		}
	}()
	return s.HandleMessage(decoded)
}
