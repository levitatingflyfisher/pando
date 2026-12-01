package connectors

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pando"
)

// MemoryRecord is the vendor-neutral interchange envelope shared across
// external memory connectors (Obsidian vaults, JSONL adapters for
// Mem0/Graphiti/Zep/SQLite, and stdio MCP semantic-memory servers).
type MemoryRecord struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"` // episodic, semantic, note, summary, entity
	Text      string            `json:"text"`
	Timestamp time.Time         `json:"timestamp"`
	Branch    string            `json:"branch,omitempty"`
	Tags      []string          `json:"tags,omitempty"`
	Links     []string          `json:"links,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Hash      string            `json:"hash,omitempty"`
}

// ContentDigest returns a deterministic hash of the record's semantic content.
func (r MemoryRecord) ContentDigest() string {
	if r.Hash != "" {
		return r.Hash
	}
	h := sha256.New()
	for _, s := range []string{r.Kind, r.Branch, strings.TrimSpace(r.Text)} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// SyncReport describes what one Push or Pull bridge operation did.
type SyncReport struct {
	Connector string `json:"connector"`
	Pushed    int    `json:"pushed"`
	Pulled    int    `json:"pulled"`
	Skipped   int    `json:"skipped"`
}

// MemoryConnector is the pluggable interface for external memory systems.
type MemoryConnector interface {
	Name() string
	Push(ctx context.Context, records []MemoryRecord) (SyncReport, error)
	Pull(ctx context.Context, since time.Time) ([]MemoryRecord, error)
}

// RecordsFromStore reads verbatim messages and built summaries from a Pando
// store (root and all branches) as portable MemoryRecords.
func RecordsFromStore(storeDir string) ([]MemoryRecord, error) {
	type scopeSpec struct {
		name string
		dir  string
	}
	scopes := []scopeSpec{{name: "", dir: storeDir}}
	for _, b := range pando.ListBranches(storeDir) {
		if bd, err := pando.ExistingBranch(storeDir, b); err == nil {
			scopes = append(scopes, scopeSpec{name: b, dir: bd})
		}
	}

	var out []MemoryRecord
	for _, sc := range scopes {
		if !hasStoreMain(sc.dir) {
			continue
		}
		c, err := pando.OpenReadOnly(sc.dir)
		if err != nil {
			return nil, err
		}
		for i := int64(0); i < c.Count(); i++ {
			m, err := c.Message(i)
			if err != nil {
				return nil, err
			}
			ts, _ := time.Parse(pando.DateLayout, m.Date)
			body, sourceNote := stripObsidianPrefix(m.Text)
			rec := MemoryRecord{
				ID:        fmt.Sprintf("%s:%d+1", sc.name, m.I),
				Kind:      "episodic",
				Text:      body,
				Timestamp: ts.UTC(),
				Branch:    sc.name,
				Tags:      pando.ExtractTags(body),
				Links:     pando.ExtractWikilinks(body),
				Metadata:  map[string]string{"pando_kind": m.Kind},
			}
			if sourceNote != "" {
				rec.Kind = "note"
				rec.Metadata["source_note"] = sourceNote
			}
			rec.Hash = rec.ContentDigest()
			out = append(out, rec)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].Timestamp.Equal(out[b].Timestamp) {
			return out[a].Timestamp.Before(out[b].Timestamp)
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

// BridgePushFromStore reads all records from storeDir and pushes them to conn.
func BridgePushFromStore(ctx context.Context, storeDir string, conn MemoryConnector) (SyncReport, error) {
	recs, err := RecordsFromStore(storeDir)
	if err != nil {
		return SyncReport{Connector: conn.Name()}, err
	}
	return conn.Push(ctx, recs)
}

// BridgePullToStore pulls records since `since` from conn and appends any
// unseen records idempotently into storeDir.
func BridgePullToStore(ctx context.Context, conn MemoryConnector, storeDir string, since time.Time) (SyncReport, error) {
	rep := SyncReport{Connector: conn.Name()}
	recs, err := conn.Pull(ctx, since)
	if err != nil {
		return rep, err
	}

	openChats := map[string]*pando.Chat{}
	defer func() {
		for _, c := range openChats {
			_ = c.Close()
		}
	}()
	getChat := func(branch string) (*pando.Chat, error) {
		key := branch
		if key == "" || key == "root" {
			key = ""
		} else if _, err := pando.ParseBranch(key); err != nil {
			key = ""
		}
		if c, ok := openChats[key]; ok {
			return c, nil
		}
		dir := storeDir
		if key != "" {
			d, err := pando.EnsureBranch(storeDir, key, nil)
			if err != nil {
				return nil, err
			}
			dir = d
		}
		c, err := pando.Open(ctx, pando.Config{Dir: dir})
		if err != nil {
			return nil, err
		}
		openChats[key] = c
		return c, nil
	}

	for _, r := range recs {
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		c, err := getChat(r.Branch)
		if err != nil {
			return rep, err
		}
		act := "imp:" + conn.Name() + ":" + r.ContentDigest()
		if c.HasAct(act) {
			rep.Skipped++
			continue
		}
		ts := r.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		tag := fmt.Sprintf("[%s:%s]", conn.Name(), r.Kind)
		_, err = c.AppendImported(ctx, pando.ImportMsg{
			Tag:  tag,
			Text: tag + " " + r.Text,
			TS:   ts.UTC(),
			Act:  act,
		})
		if err != nil {
			return rep, err
		}
		rep.Pulled++
	}
	return rep, nil
}

// ---------------------------------------------------------------------------
// 1. ObsidianVaultConnector
// ---------------------------------------------------------------------------

// ObsidianVaultConnector implements MemoryConnector over an Obsidian Markdown
// vault directory (YAML frontmatter + #tags + [[wikilinks]]).
type ObsidianVaultConnector struct {
	VaultDir string
}

func (o *ObsidianVaultConnector) Name() string { return "obsidian" }

// ExportStore exports a full Pando store to the vault with MOC and summary tree.
func (o *ObsidianVaultConnector) ExportStore(storeDir string) (ExportReport, error) {
	return ExportToVault(storeDir, o.VaultDir)
}

// ImportStore imports vault notes into a Pando corpus store idempotently.
func (o *ObsidianVaultConnector) ImportStore(storeDir string) (ImportReport, error) {
	return ImportFromVault(o.VaultDir, storeDir)
}

func (o *ObsidianVaultConnector) Push(_ context.Context, records []MemoryRecord) (SyncReport, error) {
	rep := SyncReport{Connector: o.Name()}
	if err := os.MkdirAll(filepath.Join(o.VaultDir, "notes"), 0o755); err != nil {
		return rep, err
	}
	for _, r := range records {
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		digest := r.ContentDigest()
		fname := obsidianSlug(r.ID)
		if fname == "" || fname == "note" {
			fname = "rec-" + digest
		}
		path := filepath.Join(o.VaultDir, "notes", fname+".md")
		if existing, err := os.ReadFile(path); err == nil {
			parsed := ParseObsidianNote("notes/"+fname+".md", string(existing), r.Timestamp)
			if parsed.ContentHash == noteContentHash(r.Text) {
				rep.Skipped++
				continue
			}
		}
		var b strings.Builder
		b.WriteString("---\n")
		fmt.Fprintf(&b, "pando_id: %s\n", yamlScalar(r.ID))
		fmt.Fprintf(&b, "kind: %s\n", yamlScalar(r.Kind))
		if !r.Timestamp.IsZero() {
			fmt.Fprintf(&b, "date: %s\n", yamlScalar(r.Timestamp.UTC().Format(time.RFC3339)))
		}
		if r.Branch != "" {
			fmt.Fprintf(&b, "branch: %s\n", yamlScalar(r.Branch))
		}
		b.WriteString("reversible: true\n")
		if len(r.Tags) > 0 {
			fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(r.Tags, ", "))
		}
		b.WriteString("---\n\n")
		b.WriteString(strings.TrimRight(r.Text, "\n"))
		b.WriteString("\n")
		if err := writeVaultFile(path, b.String()); err != nil {
			return rep, err
		}
		rep.Pushed++
	}
	return rep, nil
}

func (o *ObsidianVaultConnector) Pull(_ context.Context, since time.Time) ([]MemoryRecord, error) {
	var out []MemoryRecord
	err := filepath.WalkDir(o.VaultDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != o.VaultDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		rel, err := filepath.Rel(o.VaultDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if strings.EqualFold(relSlash, "Index.md") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, _ := os.Stat(path)
		fb := time.Now().UTC()
		if info != nil {
			fb = info.ModTime().UTC()
		}
		note := ParseObsidianNote(relSlash, string(raw), fb)
		if note.Generated || strings.TrimSpace(note.Body) == "" {
			return nil
		}
		if !since.IsZero() && note.Date.Before(since) {
			return nil
		}
		rec := MemoryRecord{
			ID:        relSlash,
			Kind:      "note",
			Text:      note.Body,
			Timestamp: note.Date,
			Branch:    note.Branch,
			Tags:      note.Tags,
			Links:     note.Wikilinks,
			Metadata:  map[string]string{"source_note": relSlash, "title": note.Title},
			Hash:      note.ContentHash,
		}
		out = append(out, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].Timestamp.Equal(out[b].Timestamp) {
			return out[a].Timestamp.Before(out[b].Timestamp)
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// 2. JSONLMemoryConnector (portable interchange for Mem0 / Graphiti / Zep / SQLite)
// ---------------------------------------------------------------------------

// JSONLMemoryConnector implements MemoryConnector over a portable JSONL file,
// deduplicating pushed records by content digest and supporting incremental
// pulls by timestamp.
type JSONLMemoryConnector struct {
	Path string
	mu   sync.Mutex
}

func (j *JSONLMemoryConnector) Name() string { return "jsonl" }

func (j *JSONLMemoryConnector) Push(_ context.Context, records []MemoryRecord) (SyncReport, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	rep := SyncReport{Connector: j.Name()}
	existing, err := j.readAllLocked()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return rep, err
	}
	seen := map[string]bool{}
	for _, r := range existing {
		seen[r.ContentDigest()] = true
	}

	var toAppend []MemoryRecord
	for _, r := range records {
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		r.Hash = r.ContentDigest()
		if seen[r.Hash] {
			rep.Skipped++
			continue
		}
		seen[r.Hash] = true
		toAppend = append(toAppend, r)
	}
	if len(toAppend) == 0 {
		return rep, nil
	}

	if err := os.MkdirAll(filepath.Dir(j.Path), 0o755); err != nil {
		return rep, err
	}
	all := append(existing, toAppend...)
	var buf bytes.Buffer
	for _, r := range all {
		line, err := json.Marshal(r)
		if err != nil {
			return rep, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	tmp := j.Path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return rep, err
	}
	if err := os.Rename(tmp, j.Path); err != nil {
		return rep, err
	}
	rep.Pushed = len(toAppend)
	return rep, nil
}

func (j *JSONLMemoryConnector) Pull(_ context.Context, since time.Time) ([]MemoryRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	all, err := j.readAllLocked()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []MemoryRecord
	for _, r := range all {
		if !since.IsZero() && !r.Timestamp.IsZero() && r.Timestamp.Before(since) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (j *JSONLMemoryConnector) readAllLocked() ([]MemoryRecord, error) {
	f, err := os.Open(j.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []MemoryRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" {
			continue
		}
		var r MemoryRecord
		if err := json.Unmarshal([]byte(ln), &r); err != nil {
			return nil, fmt.Errorf("jsonl connector %s: %w", j.Path, err)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// ---------------------------------------------------------------------------
// 3. MCPMemoryBridge (vendor-neutral stdio JSON-RPC 2.0 MCP client)
// ---------------------------------------------------------------------------

// MCPBridgeConfig configures tool names for an external MCP semantic-memory
// server. Leave PushTool or PullTool empty to auto-discover from tools/list.
type MCPBridgeConfig struct {
	ServerName string
	PushTool   string // e.g. "store_memory", "add_memory", "save_fact"
	PullTool   string // e.g. "list_memories", "search_memory", "get_memories"
	PullQuery  string // optional default query passed to PullTool
}

// MCPMemoryBridge is a stdio JSON-RPC 2.0 MCP client adapter that pushes and
// pulls MemoryRecords against any external MCP memory server without hardcoding
// any vendor.
type MCPMemoryBridge struct {
	cfg     MCPBridgeConfig
	in      *bufio.Reader
	out     io.Writer
	closer  func() error
	mu      sync.Mutex
	nextID  int64
	inited  bool
	tools   []string
}

// NewMCPMemoryBridgeIO connects an MCPMemoryBridge over an existing io.Reader
// (server stdout) and io.Writer (server stdin).
func NewMCPMemoryBridgeIO(cfg MCPBridgeConfig, serverOut io.Reader, serverIn io.Writer) *MCPMemoryBridge {
	if cfg.ServerName == "" {
		cfg.ServerName = "mcp-memory"
	}
	return &MCPMemoryBridge{
		cfg: cfg,
		in:  bufio.NewReaderSize(serverOut, 64*1024),
		out: serverIn,
	}
}

// NewMCPMemoryBridgeCommand spawns an external stdio MCP server process and
// attaches an MCPMemoryBridge to its stdin/stdout pipes.
func NewMCPMemoryBridgeCommand(ctx context.Context, cfg MCPBridgeConfig, command string, args ...string) (*MCPMemoryBridge, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b := NewMCPMemoryBridgeIO(cfg, stdout, stdin)
	b.closer = func() error {
		_ = stdin.Close()
		return cmd.Wait()
	}
	return b, nil
}

func (m *MCPMemoryBridge) Name() string { return m.cfg.ServerName }

// Close shuts down the underlying server process if spawned by NewMCPMemoryBridgeCommand.
func (m *MCPMemoryBridge) Close() error {
	if m.closer != nil {
		return m.closer()
	}
	return nil
}

func (m *MCPMemoryBridge) ensureInitLocked(ctx context.Context) error {
	if m.inited {
		return nil
	}
	_, err := m.callRPCLocked(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "pando-bridge", "version": "1"},
	})
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	// Send notifications/initialized (no id, no response expected).
	notif, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if _, err := m.out.Write(append(notif, '\n')); err != nil {
		return err
	}
	res, err := m.callRPCLocked(ctx, "tools/list", map[string]any{})
	if err != nil {
		return fmt.Errorf("mcp tools/list: %w", err)
	}
	var listed struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(res, &listed); err == nil {
		for _, t := range listed.Tools {
			m.tools = append(m.tools, t.Name)
		}
	}
	m.inited = true
	return nil
}

func (m *MCPMemoryBridge) resolveTool(configured string, candidates []string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	for _, cand := range candidates {
		for _, have := range m.tools {
			if strings.EqualFold(have, cand) {
				return have, nil
			}
		}
	}
	return "", fmt.Errorf("mcp bridge %s: no matching tool among %v", m.cfg.ServerName, m.tools)
}

func (m *MCPMemoryBridge) callRPCLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.nextID++
	id := m.nextID
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	if _, err := m.out.Write(append(req, '\n')); err != nil {
		return nil, err
	}
	line, err := m.in.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		return nil, fmt.Errorf("mcp invalid JSON reply: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("mcp error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, nil
}

func (m *MCPMemoryBridge) Push(ctx context.Context, records []MemoryRecord) (SyncReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	rep := SyncReport{Connector: m.Name()}
	if err := m.ensureInitLocked(ctx); err != nil {
		return rep, err
	}
	tool, err := m.resolveTool(m.cfg.PushTool, []string{"store_memory", "add_memory", "put_memory", "save_memory", "upsert_memory"})
	if err != nil {
		return rep, err
	}
	for _, r := range records {
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		r.Hash = r.ContentDigest()
		res, err := m.callRPCLocked(ctx, "tools/call", map[string]any{
			"name": tool,
			"arguments": map[string]any{
				"id":        r.ID,
				"kind":      r.Kind,
				"text":      r.Text,
				"timestamp": r.Timestamp.UTC().Format(time.RFC3339),
				"branch":    r.Branch,
				"tags":      r.Tags,
				"links":     r.Links,
				"hash":      r.Hash,
			},
		})
		if err != nil {
			return rep, err
		}
		var callRes struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(res, &callRes); err == nil && callRes.IsError {
			msg := "tool returned error"
			if len(callRes.Content) > 0 {
				msg = callRes.Content[0].Text
			}
			return rep, fmt.Errorf("mcp %s: %s", tool, msg)
		}
		rep.Pushed++
	}
	return rep, nil
}

func (m *MCPMemoryBridge) Pull(ctx context.Context, since time.Time) ([]MemoryRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.ensureInitLocked(ctx); err != nil {
		return nil, err
	}
	tool, err := m.resolveTool(m.cfg.PullTool, []string{"list_memories", "pull_memories", "search_memory", "search_memories", "get_memories"})
	if err != nil {
		return nil, err
	}
	args := map[string]any{}
	if !since.IsZero() {
		args["since"] = since.UTC().Format(time.RFC3339)
	}
	if m.cfg.PullQuery != "" {
		args["query"] = m.cfg.PullQuery
	}
	res, err := m.callRPCLocked(ctx, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	})
	if err != nil {
		return nil, err
	}
	var callRes struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(res, &callRes); err != nil {
		return nil, err
	}
	if callRes.IsError {
		msg := "tool returned error"
		if len(callRes.Content) > 0 {
			msg = callRes.Content[0].Text
		}
		return nil, fmt.Errorf("mcp %s: %s", tool, msg)
	}

	var out []MemoryRecord
	for _, block := range callRes.Content {
		txt := strings.TrimSpace(block.Text)
		if txt == "" {
			continue
		}
		// Accept JSON array of MemoryRecords, single MemoryRecord object, or
		// plain-text fallback line.
		var arr []MemoryRecord
		if strings.HasPrefix(txt, "[") && json.Unmarshal([]byte(txt), &arr) == nil {
			out = append(out, arr...)
			continue
		}
		var single MemoryRecord
		if strings.HasPrefix(txt, "{") && json.Unmarshal([]byte(txt), &single) == nil && single.Text != "" {
			out = append(out, single)
			continue
		}
		out = append(out, MemoryRecord{
			Kind:      "semantic",
			Text:      txt,
			Timestamp: time.Now().UTC(),
		})
	}
	if !since.IsZero() {
		filtered := out[:0]
		for _, r := range out {
			if r.Timestamp.IsZero() || !r.Timestamp.Before(since) {
				filtered = append(filtered, r)
			}
		}
		out = filtered
	}
	return out, nil
}
