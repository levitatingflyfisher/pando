package pando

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
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// AgySrc is the Src tag of an Antigravity CLI (agy) message.
const AgySrc = "agy"

// SrcAgy is the import source name for Antigravity CLI transcripts.
const SrcAgy = "agy"

// AgyBrainEnv is the environment variable that overrides the default
// ~/.gemini/antigravity-cli/brain directory.
const AgyBrainEnv = "AGY_BRAIN_DIR"

// Subagent ingestion modes for AgySource.
const (
	// AgySubagentSummary (default) logs only structured subagent reports
	// (send_message calls to the parent, or final non-chatter assistant text),
	// capped at SubagentMaxBytes (default 4096 bytes), dropping intermediate
	// tool-calling turns and "Waiting for ..." progress chatter.
	AgySubagentSummary = "summary"
	// AgySubagentSkip skips subagent conversations altogether.
	AgySubagentSkip = "skip"
	// AgySubagentFull logs every non-empty USER_INPUT and PLANNER_RESPONSE of a
	// subagent conversation (legacy behavior).
	AgySubagentFull = "full"

	// DefaultSubagentMaxBytes bounds each ingested subagent summary: richer than
	// a 512-byte binary tree summary line, far shorter than a raw tool-use log.
	DefaultSubagentMaxBytes = 4096
)

// NormalizeAgySubagentMode validates and normalizes a subagent ingestion mode.
// Empty string defaults to AgySubagentSummary.
func NormalizeAgySubagentMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", AgySubagentSummary:
		return AgySubagentSummary, nil
	case AgySubagentSkip:
		return AgySubagentSkip, nil
	case AgySubagentFull:
		return AgySubagentFull, nil
	default:
		return "", fmt.Errorf("--agy-subagents needs summary, skip or full, not %q", mode)
	}
}

// AgyMarkFile is the file in the agy brain dir where a harness that runs agy
// for its own work (a benchmark, a batch job) lists the requests it sends,
// one AgyRequestKey per line, before agy starts. The agy source never logs
// a conversation whose first request is listed: the line is there before
// the transcript, so no poll can take its first message. A line that is
// not a key (a comment) is ignored. The file only grows.
const AgyMarkFile = ".transcript-skip"

// AgyRequestKey is the key of one agy request in AgyMarkFile: "sha256:" and
// the hex SHA-256 of the request with every run of white space made one
// space and the ends trimmed. agy wraps the request and may change its line
// ends; the key does not see that. The text of the request is never kept.
func AgyRequestKey(request string) string {
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(request), " ")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// agyMarks reads AgyMarkFile under root. A missing file is an empty set.
func agyMarks(root string) map[string]bool {
	b, err := os.ReadFile(filepath.Join(root, AgyMarkFile))
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "sha256:") {
			out[l] = true
		}
	}
	return out
}

// marksLocked is the marked requests, read again only when the file
// changed. The file grows by one line a request; a poll every few seconds
// must not read it whole each time.
func (s *AgySource) marksLocked() map[string]bool {
	fi, err := os.Stat(filepath.Join(s.Root, AgyMarkFile))
	if err != nil {
		s.marks, s.marksSig = nil, [2]int64{}
		return nil
	}
	sig := [2]int64{fi.ModTime().UnixNano(), fi.Size()}
	if s.marks == nil || sig != s.marksSig {
		s.marks, s.marksSig = agyMarks(s.Root), sig
	}
	return s.marks
}

// AgyBrainDir returns the agy brain directory: AGY_BRAIN_DIR when set,
// else <home>/.gemini/antigravity-cli/brain.
func AgyBrainDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if v := strings.TrimSpace(getenv(AgyBrainEnv)); v != "" {
			return v
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain")
}

// AgySource polls Antigravity CLI (agy) conversation transcripts under Root:
// <Root>/<conv-id>/.system_generated/logs/transcript.jsonl.
// It implements Source and Stateful, storing the last processed step_index
// per conversation id in follow.json and caching per-conversation byte
// offsets in memory so steady-state polls read only newly appended bytes.
type AgySource struct {
	Root string
	// IncludeSystem, when true, also logs SYSTEM_MESSAGE steps as KindNote.
	// By default SYSTEM_MESSAGE and GENERIC steps are skipped.
	IncludeSystem bool
	// SubagentMode controls how subagent conversations are ingested:
	// "" or "summary" (default), "skip", or "full".
	SubagentMode string
	// SubagentMaxBytes caps each ingested subagent summary in summary mode.
	// Values <= 0 default to DefaultSubagentMaxBytes (4096).
	SubagentMaxBytes int
	// SkipSessions, when non-nil, overrides LoadSkip(SkipListPath(c.cfg.Dir)).
	SkipSessions SkipSet

	mu          sync.Mutex
	cursors     map[string]int64
	seen        map[string][2]int64
	offsets     map[string]int64
	compactor   map[string]bool
	parents     map[string]string
	parentKnown map[string]bool
	marks       map[string]bool
	marksSig    [2]int64
}

// Name implements Source.
func (s *AgySource) Name() string { return AgySrc }

// Cursors implements Stateful.
func (s *AgySource) Cursors() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int64, len(s.cursors))
	for k, v := range s.cursors {
		out[k] = v
	}
	return out
}

// SetCursors implements Stateful.
func (s *AgySource) SetCursors(m map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = make(map[string]int64, len(m))
	for k, v := range m {
		s.cursors[k] = v
	}
}

func (s *AgySource) initMapsLocked() {
	if s.cursors == nil {
		s.cursors = map[string]int64{}
	}
	if s.seen == nil {
		s.seen = map[string][2]int64{}
	}
	if s.offsets == nil {
		s.offsets = map[string]int64{}
	}
	if s.compactor == nil {
		s.compactor = map[string]bool{}
	}
	if s.parents == nil {
		s.parents = map[string]string{}
	}
	if s.parentKnown == nil {
		s.parentKnown = map[string]bool{}
	}
}

type agyConv struct {
	id      string
	dir     string
	path    string
	modTime time.Time
	size    int64
}

type agyToolCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

type agyEntry struct {
	StepIndex  *int64        `json:"step_index"`
	Source     string        `json:"source"`
	Type       string        `json:"type"`
	Status     string        `json:"status"`
	CreatedAt  string        `json:"created_at"`
	Content    string        `json:"content"`
	Model      string        `json:"model"`
	Parent     string        `json:"parent"`
	ParentID   string        `json:"parent_id"`
	ParentConv string        `json:"parent_conversation_id"`
	ToolCalls  []agyToolCall `json:"tool_calls"`
}

func (e agyEntry) parentHint() string {
	for _, v := range []string{e.Parent, e.ParentID, e.ParentConv} {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// listAgyConvs discovers conversation transcripts under root, sorted oldest
// mtime first (tie-broken by conversation id) so historical imports stay
// chronological. A missing root returns (nil, nil).
func listAgyConvs(root string) ([]agyConv, error) {
	if strings.TrimSpace(root) == "" {
		return nil, nil
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []agyConv
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		cdir := filepath.Join(root, name)
		tpath := filepath.Join(cdir, ".system_generated", "logs", "transcript.jsonl")
		info, err := os.Stat(tpath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, agyConv{
			id:      name,
			dir:     cdir,
			path:    tpath,
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.Before(out[j].modTime)
		}
		return out[i].id < out[j].id
	})
	return out, nil
}

// Poll implements Source. It scans conversation transcripts under s.Root and
// logs new user and assistant messages into c. A missing Root is a no-op.
func (s *AgySource) Poll(ctx context.Context, c *Chat, since time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initMapsLocked()

	convs, err := listAgyConvs(s.Root)
	if err != nil {
		return 0, err
	}
	skip := s.SkipSessions
	if skip == nil && c != nil {
		skip = LoadSkip(SkipListPath(c.cfg.Dir))
	}
	marks := s.marksLocked()

	total := 0
	var firstErr error
	for _, conv := range convs {
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
		if agySkipped(skip, conv.id, conv.path) {
			continue
		}
		cur, hasCursor := s.cursors[conv.id]
		sig := [2]int64{conv.modTime.UnixNano(), conv.size}
		if hasCursor && s.seen[conv.id] == sig {
			continue
		}
		if !hasCursor && !since.IsZero() && conv.modTime.Before(since) {
			continue
		}
		if s.compactor[conv.id] && s.offsets[conv.id] > 0 && conv.size >= s.offsets[conv.id] {
			s.seen[conv.id] = sig
			continue
		}

		parent := s.parentOfLocked(conv.dir, conv.id)
		if parent != "" && s.effectiveSubagentMode() == AgySubagentSkip {
			s.seen[conv.id] = sig
			continue
		}
		startOff := int64(0)
		if prevOff := s.offsets[conv.id]; prevOff > 0 && conv.size > prevOff {
			startOff = prevOff
		}

		res, perr := s.pollConv(ctx, c, conv, since, cur, hasCursor, startOff, parent, marks)
		total += res.added
		if res.parent != "" && parent == "" {
			s.parents[conv.id] = res.parent
			s.parentKnown[conv.id] = true
		}
		if res.isCompactor {
			s.compactor[conv.id] = true
		}
		if res.hasLast {
			if !hasCursor || res.lastStep > cur || res.reset {
				s.cursors[conv.id] = res.lastStep
			}
		}
		if res.goodOffset >= startOff {
			s.offsets[conv.id] = res.goodOffset
		}
		if perr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", conv.id, perr)
			}
			continue
		}
		// Only cache sig when every byte up to conv.size parsed cleanly, or
		// when EOF had a trailing partial line (in which case conv.size will
		// grow when the writer finishes the line, invalidating sig).
		s.seen[conv.id] = sig
	}
	return total, firstErr
}

// ScanDry counts conversations and new messages under s.Root without writing
// to any store. Used by `daisugi pando import --source agy --dry-run`.
func (s *AgySource) ScanDry(ctx context.Context, since time.Time, skip SkipSet, hasAct func(string) bool) (chats int, msgs int, err error) {
	convs, err := listAgyConvs(s.Root)
	if err != nil {
		return 0, 0, err
	}
	marks := agyMarks(s.Root)
	for _, conv := range convs {
		if ctx.Err() != nil {
			return chats, msgs, ctx.Err()
		}
		if agySkipped(skip, conv.id, conv.path) {
			continue
		}
		if !since.IsZero() && conv.modTime.Before(since) {
			continue
		}
		parent := detectAgyParent(conv.dir, conv.id)
		if parent != "" && s.effectiveSubagentMode() == AgySubagentSkip {
			continue
		}
		res, perr := s.pollConv(ctx, nil, conv, since, 0, false, 0, parent, marks)
		if perr != nil {
			continue
		}
		fresh := 0
		for _, m := range res.dryMsgs {
			if hasAct != nil && hasAct(m.Act) {
				continue
			}
			fresh++
		}
		if fresh > 0 {
			chats++
			msgs += fresh
		}
	}
	return chats, msgs, nil
}

func agySkipped(skip SkipSet, convID, path string) bool {
	if len(skip) == 0 {
		return false
	}
	return skip.Has(convID, path) || skip[AgySrc+":"+convID]
}

type convPollResult struct {
	added       int
	lastStep    int64
	hasLast     bool
	reset       bool
	goodOffset  int64
	isCompactor bool
	parent      string
	dryMsgs     []Live
}

func (s *AgySource) pollConv(ctx context.Context, c *Chat, conv agyConv, since time.Time, cursor int64, hasCursor bool, startOff int64, parent string, marks map[string]bool) (convPollResult, error) {
	var res convPollResult
	res.goodOffset = startOff
	res.parent = parent

	f, err := os.Open(conv.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return res, nil
		}
		return res, err
	}
	defer f.Close()

	if startOff > 0 {
		if _, err := f.Seek(startOff, io.SeekStart); err != nil {
			return res, err
		}
	}

	br := bufio.NewReaderSize(f, 64*1024)
	off := startOff
	seenFirstUser := startOff > 0
	var maxStep int64
	sawAnyStep := false

	for {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			hasNewline := line[len(line)-1] == '\n'
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				if hasNewline {
					off += int64(len(line))
					res.goodOffset = off
				}
			} else {
				var entry agyEntry
				if jerr := json.Unmarshal(trimmed, &entry); jerr != nil {
					// A partial or corrupt line at EOF is expected while agy is
					// mid-write: stop here without advancing goodOffset so the
					// next poll retries from this byte offset once complete.
					if errors.Is(rerr, io.EOF) || !hasNewline {
						break
					}
					// A corrupt line in the middle of the file is skipped so the
					// rest of the conversation still ingests cleanly.
					off += int64(len(line))
					res.goodOffset = off
					continue
				}
				if p := entry.parentHint(); p != "" && p != conv.id && res.parent == "" {
					res.parent = p
				}
				if res.parent == "" && entry.Type == "SYSTEM_MESSAGE" {
					if p := extractSystemMessageParent(entry.Content, conv.id); p != "" {
						res.parent = p
					}
				}
				if entry.StepIndex == nil || entry.Type == "" {
					off += int64(len(line))
					res.goodOffset = off
					continue
				}
				step := *entry.StepIndex
				if !sawAnyStep || step > maxStep {
					maxStep = step
					sawAnyStep = true
				}

				if entry.Type == "USER_INPUT" && !seenFirstUser {
					seenFirstUser = true
					if strings.Contains(entry.Content, CompactorMarker) {
						res.isCompactor = true
					}
					// A request a harness listed is its own work, not a
					// chat: the conversation is skipped whole, as the
					// compactor's own calls are.
					if len(marks) > 0 && marks[AgyRequestKey(cleanAgyUserContent(entry.Content))] {
						res.isCompactor = true
					}
				}

				if res.isCompactor {
					off += int64(len(line))
					res.goodOffset = off
					res.lastStep = step
					res.hasLast = true
					continue
				}

				if res.parent != "" && s.effectiveSubagentMode() == AgySubagentSkip {
					off += int64(len(line))
					res.goodOffset = off
					if !res.hasLast || step > res.lastStep {
						res.lastStep = step
						res.hasLast = true
					}
					continue
				}

				if hasCursor && step <= cursor {
					off += int64(len(line))
					res.goodOffset = off
					if !res.hasLast || step > res.lastStep {
						res.lastStep = step
						res.hasLast = true
					}
					continue
				}

				lives := agyStepToLives(conv.id, res.parent, entry, conv.modTime, s.IncludeSystem, s.effectiveSubagentMode(), s.effectiveSubagentMaxBytes())
				for _, live := range lives {
					if hasCursor || since.IsZero() || !live.At.Before(since) {
						if c != nil {
							fresh, aerr := c.AppendLive(ctx, live)
							if aerr != nil {
								return res, aerr
							}
							if fresh {
								res.added++
							}
						} else {
							res.dryMsgs = append(res.dryMsgs, live)
						}
					}
				}

				off += int64(len(line))
				res.goodOffset = off
				if !res.hasLast || step > res.lastStep {
					res.lastStep = step
					res.hasLast = true
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return res, rerr
		}
	}

	// If the file was scanned from byte 0 and its highest step_index is below
	// the persisted cursor, the transcript was recreated: reset cursor to maxStep.
	if startOff == 0 && hasCursor && sawAnyStep && maxStep < cursor {
		res.lastStep = maxStep
		res.hasLast = true
		res.reset = true
	}
	return res, nil
}

func (s *AgySource) effectiveSubagentMode() string {
	m, err := NormalizeAgySubagentMode(s.SubagentMode)
	if err != nil {
		return AgySubagentSummary
	}
	return m
}

func (s *AgySource) effectiveSubagentMaxBytes() int {
	if s.SubagentMaxBytes > 0 {
		return s.SubagentMaxBytes
	}
	return DefaultSubagentMaxBytes
}

func agyStepToLives(convID, parent string, entry agyEntry, fallbackTS time.Time, includeSystem bool, subMode string, subMaxBytes int) []Live {
	if entry.StepIndex == nil {
		return nil
	}
	subagent := parent != ""
	if subagent {
		switch subMode {
		case AgySubagentSkip:
			return nil
		case "", AgySubagentSummary:
			return agySubagentSummaryLives(convID, parent, entry, fallbackTS, includeSystem, subMaxBytes)
		}
	}
	live, ok := agyStepToLive(convID, parent, entry, fallbackTS, includeSystem)
	if !ok {
		return nil
	}
	return []Live{live}
}

func agySubagentSummaryLives(convID, parent string, entry agyEntry, fallbackTS time.Time, includeSystem bool, subMaxBytes int) []Live {
	ts := agyStepTime(entry.CreatedAt, fallbackTS)
	parentSuffix := " (parent " + shortChat(parent) + ")"

	switch entry.Type {
	case "PLANNER_RESPONSE":
		// Prefer structured send_message reports addressed to the parent.
		if reports := extractSubagentSendMessages(entry, parent); len(reports) > 0 {
			tag := "agy subagent summary" + parentSuffix
			out := make([]Live, 0, len(reports))
			for idx, msg := range reports {
				trimmed := trimSubagentSummary(msg, subMaxBytes)
				act := fmt.Sprintf("%s:%s:%d:summary", AgySrc, convID, *entry.StepIndex)
				if idx > 0 {
					act = fmt.Sprintf("%s:%s:%d:summary:%d", AgySrc, convID, *entry.StepIndex, idx)
				}
				out = append(out, Live{
					Kind: KindSteward,
					Text: tag + ": " + trimmed,
					At:   ts,
					Act:  act,
					Meta: Meta{
						Src:  AgySrc,
						Chat: AgySrc + ":" + convID,
						Who:  "agy subagent",
						Tag:  tag,
						Line: ReplyLine(trimmed),
					},
				})
			}
			return out
		}
		// Skip intermediate tool-use turns (non-send_message tool calls).
		if len(entry.ToolCalls) > 0 {
			return nil
		}
		text := strings.TrimSpace(entry.Content)
		if text == "" || isSubagentWaitChatter(text) {
			return nil
		}
		trimmed := trimSubagentSummary(text, subMaxBytes)
		tag := "agy subagent assistant" + parentSuffix
		return []Live{{
			Kind: KindSteward,
			Text: tag + ": " + trimmed,
			At:   ts,
			Act:  fmt.Sprintf("%s:%s:%d", AgySrc, convID, *entry.StepIndex),
			Meta: Meta{
				Src:  AgySrc,
				Chat: AgySrc + ":" + convID,
				Who:  "agy subagent",
				Tag:  tag,
				Line: ReplyLine(trimmed),
			},
		}}
	case "SYSTEM_MESSAGE":
		if !includeSystem {
			return nil
		}
		live, ok := agyStepToLive(convID, parent, entry, fallbackTS, true)
		if !ok {
			return nil
		}
		return []Live{live}
	default:
		return nil
	}
}

func agyStepTime(createdAt string, fallbackTS time.Time) time.Time {
	if ts, ok := ParseImportTime(createdAt); ok {
		return ts
	}
	if !fallbackTS.IsZero() {
		return fallbackTS.UTC().Truncate(time.Second)
	}
	return time.Now().UTC().Truncate(time.Second)
}

// decodeAgyArg unwraps an agy tool_calls argument value. In agy transcripts,
// string arguments are frequently JSON-encoded twice (e.g. "\"hello\"").
func decodeAgyArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var inner string
		if err := json.Unmarshal([]byte(s), &inner); err == nil {
			return inner
		}
	}
	return s
}

func extractSubagentSendMessages(entry agyEntry, parent string) []string {
	var out []string
	for _, tc := range entry.ToolCalls {
		if tc.Name != "send_message" || len(tc.Args) == 0 {
			continue
		}
		msgRaw, ok := tc.Args["Message"]
		if !ok {
			msgRaw = tc.Args["message"]
		}
		msg := strings.TrimSpace(decodeAgyArg(msgRaw))
		if msg == "" {
			continue
		}
		rcptRaw, ok := tc.Args["Recipient"]
		if !ok {
			rcptRaw = tc.Args["recipient"]
		}
		rcpt := strings.TrimSpace(decodeAgyArg(rcptRaw))
		if parent != "" && rcpt != "" && rcpt != parent && shortChat(rcpt) != shortChat(parent) {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func isSubagentWaitChatter(text string) bool {
	norm := strings.ToLower(strings.Join(strings.Fields(text), " "))
	for _, p := range []string{
		"waiting for ",
		"still waiting for ",
		"i am waiting for ",
		"i'm waiting for ",
		"waiting on ",
		"awaiting ",
	} {
		if strings.HasPrefix(norm, p) {
			return true
		}
	}
	if len(norm) <= 240 {
		for _, p := range []string{
			"sent the ",
			"sent my ",
			"sent a ",
			"sent summary",
			"sent report",
			"i have sent ",
			"i've sent ",
			"reported back",
			"message sent",
		} {
			if strings.HasPrefix(norm, p) {
				return true
			}
		}
	}
	return false
}

func trimSubagentSummary(text string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultSubagentMaxBytes
	}
	if len(text) <= maxBytes {
		return text
	}
	const suffix = "\n...[trimmed]"
	if maxBytes <= len(suffix) {
		return clipUTF8Bytes(text, maxBytes)
	}
	return strings.TrimRight(clipUTF8Bytes(text, maxBytes-len(suffix)), " \t\n\r") + suffix
}

func clipUTF8Bytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	n := max
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// extractSystemMessageParent extracts a parent conversation id from an agy
// subagent's initial SYSTEM_MESSAGE envelope (`[Message] ... sender=<id> ...`).
// Task notifications use sender=<convID>/task-N and are ignored.
func extractSystemMessageParent(content, convID string) string {
	idx := strings.Index(content, "[Message]")
	if idx < 0 {
		return ""
	}
	rest := content[idx:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	sidx := strings.Index(rest, "sender=")
	if sidx < 0 {
		return ""
	}
	val := rest[sidx+len("sender="):]
	if sp := strings.IndexAny(val, " \t\r\n"); sp >= 0 {
		val = val[:sp]
	}
	val = strings.TrimSpace(val)
	if val == "" || val == convID || strings.Contains(val, "/") {
		return ""
	}
	return val
}

func agyStepToLive(convID, parent string, entry agyEntry, fallbackTS time.Time, includeSystem bool) (Live, bool) {
	if entry.StepIndex == nil {
		return Live{}, false
	}
	ts := agyStepTime(entry.CreatedAt, fallbackTS)

	rolePrefix := AgySrc
	subagent := parent != ""
	parentSuffix := ""
	if subagent {
		rolePrefix = "agy subagent"
		parentSuffix = " (parent " + shortChat(parent) + ")"
	}

	var kind, who, tag, text, line string
	switch entry.Type {
	case "USER_INPUT":
		text = cleanAgyUserContent(entry.Content)
		if text == "" {
			return Live{}, false
		}
		kind = KindUser
		who = "owner"
		tag = rolePrefix + " user" + parentSuffix
	case "PLANNER_RESPONSE":
		text = strings.TrimSpace(entry.Content)
		if text == "" {
			return Live{}, false
		}
		kind = KindSteward
		who = AgySrc
		if subagent {
			who = "agy subagent"
		}
		tag = rolePrefix + " assistant" + parentSuffix
		line = ReplyLine(text)
	case "SYSTEM_MESSAGE":
		if !includeSystem {
			return Live{}, false
		}
		text = strings.TrimSpace(entry.Content)
		if text == "" {
			return Live{}, false
		}
		kind = KindNote
		who = "agy system"
		tag = rolePrefix + " system" + parentSuffix
	default:
		// GENERIC tool outputs and unknown types are skipped.
		return Live{}, false
	}

	return Live{
		Kind: kind,
		Text: tag + ": " + text,
		At:   ts,
		Act:  fmt.Sprintf("%s:%s:%d", AgySrc, convID, *entry.StepIndex),
		Meta: Meta{
			Src:  AgySrc,
			Chat: AgySrc + ":" + convID,
			Who:  who,
			Tag:  tag,
			Line: line,
		},
	}, true
}

// cleanAgyUserContent extracts the user's real message from an agy USER_INPUT
// content string by unwrapping <USER_REQUEST>...</USER_REQUEST> and dropping
// <ADDITIONAL_METADATA>, <CONTEXT_SUMMARY>, and <USER_SETTINGS_CHANGE> blocks.
func cleanAgyUserContent(raw string) string {
	s := crNewline.Replace(raw)
	const openReq = "<USER_REQUEST>"
	const closeReq = "</USER_REQUEST>"

	if start := strings.Index(s, openReq); start >= 0 {
		rest := s[start+len(openReq):]
		if end := strings.LastIndex(rest, closeReq); end >= 0 {
			s = rest[:end]
		} else {
			s = rest
		}
	}
	s = stripXMLBlock(s, "ADDITIONAL_METADATA")
	s = stripXMLBlock(s, "CONTEXT_SUMMARY")
	s = stripXMLBlock(s, "USER_SETTINGS_CHANGE")
	return strings.TrimSpace(s)
}

// stripXMLBlock removes all <tag>...</tag> blocks from s.
func stripXMLBlock(s, tag string) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	for {
		i := strings.Index(s, openTag)
		if i < 0 {
			return s
		}
		after := s[i+len(openTag):]
		j := strings.Index(after, closeTag)
		if j < 0 {
			// Unclosed metadata tag at the tail: drop from openTag to end.
			return s[:i]
		}
		s = s[:i] + after[j+len(closeTag):]
	}
}

func (s *AgySource) parentOfLocked(convDir, convID string) string {
	if s.parentKnown[convID] {
		return s.parents[convID]
	}
	p := detectAgyParent(convDir, convID)
	s.parents[convID] = p
	s.parentKnown[convID] = true
	return p
}

// detectAgyParent inspects a conversation's .system_generated/messages/*.json
// files (and optional metadata.json) to check if it was spawned as a subagent
// of a parent conversation.
func detectAgyParent(convDir, convID string) string {
	// Check optional metadata.json first.
	if b, err := os.ReadFile(filepath.Join(convDir, "metadata.json")); err == nil {
		var meta struct {
			Parent     string `json:"parent"`
			ParentID   string `json:"parent_id"`
			ParentConv string `json:"parent_conversation_id"`
		}
		if json.Unmarshal(b, &meta) == nil {
			for _, v := range []string{meta.Parent, meta.ParentID, meta.ParentConv} {
				if t := strings.TrimSpace(v); t != "" && t != convID {
					return t
				}
			}
		}
	}

	msgDir := filepath.Join(convDir, ".system_generated", "messages")
	ents, err := os.ReadDir(msgDir)
	if err != nil {
		return ""
	}
	checked := 0
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || e.Name() == "read.json" {
			continue
		}
		checked++
		if checked > 512 {
			break
		}
		b, err := os.ReadFile(filepath.Join(msgDir, e.Name()))
		if err != nil {
			continue
		}
		var msg struct {
			Sender        string `json:"sender"`
			RenderDetails struct {
				MessageTitle string `json:"messageTitle"`
			} `json:"renderDetails"`
			SourceMetadata struct {
				Tool struct {
					ConversationID string `json:"conversationId"`
					ToolCall       struct {
						Name string `json:"name"`
					} `json:"toolCall"`
				} `json:"tool"`
			} `json:"sourceMetadata"`
		}
		if json.Unmarshal(b, &msg) != nil {
			continue
		}
		if msg.SourceMetadata.Tool.ToolCall.Name == "invoke_subagent" {
			if pid := strings.TrimSpace(msg.SourceMetadata.Tool.ConversationID); pid != "" && pid != convID {
				return pid
			}
		}
		if msg.RenderDetails.MessageTitle == "Message from Parent Agent" {
			if pid := strings.TrimSpace(msg.Sender); pid != "" && pid != convID {
				return pid
			}
		}
	}
	return ""
}
