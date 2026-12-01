package pando

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Import of old Claude Code and Codex chats (FM-R-71 to FM-R-77).
//
// Import is the owner's choice and never automatic. Two passes: Scan counts
// what a transcript tree holds, with no model call and no write; the
// Importer then feeds the messages one at a time into the chat as kind
// past. The queue of sessions and the owner's choice live in import.json,
// apart from the chat, so a pause and a restart need nothing from the log.
// Every imported message carries an act id built from its transcript, so a
// message is never logged twice, whatever a crash or a re-import does.

// ImportFile is the state file in the steward dir.
const ImportFile = "import.json"

// Source names of the two transcript kinds.
const (
	SrcClaude = "claude"
	SrcCodex  = "codex"
	SrcWeb    = "web"
)

// importToolBytes caps the text of a tool call or its result.
const importToolBytes = 2000

// ImportOpts says what a scan or an import takes.
type ImportOpts struct {
	// From is "claude", "codex" or "all" (or "": all).
	From string
	// Since, when set, drops messages before it.
	Since time.Time
	// Tools adds tool calls and their results. Thinking is never taken.
	Tools bool
	// Skip are dirs whose sessions are never taken: a session whose cwd is
	// under one is coppice's own (FM-R-78).
	Skip []string
	// SkipSessions are the sessions of workers and internal calls, by id or
	// transcript path. A listed session is never taken.
	SkipSessions SkipSet
	// Routed are the folders a branch's route takes (a subset of Skip), so
	// LeftOut can say why a session was left out.
	Routed []string
	// LeftOut, when set, counts the sessions the scan leaves out, by why
	// (a dry run never drops a chat in silence).
	LeftOut *LeftOut
	// Map rewrites the front of a project path a transcript names (PD-R-9),
	// so a transcript from another machine names the same project. It
	// touches nothing in message text.
	Map []PathMap
	// Dir, when set, is where the Claude Code chats are read from instead of
	// ~/.claude/projects: a folder of project folders, or a folder of
	// session .jsonl files. Codex chats are not read then.
	Dir string
	// WebZip is the claude.ai export: the zip, or an unpacked
	// conversations.json.
	WebZip string
}

func (o ImportOpts) takes(src string) bool { return o.From == "" || o.From == "all" || o.From == src }

// ImportMsg is one message of a transcript, ready for the chat.
type ImportMsg struct {
	// Tag is the speaker tag Text begins with ("claude user in proj"
	// before ": "). Every part of a split message carries it (O42).
	Tag  string
	Text string
	TS   time.Time
	Act  string
	// Line is a reply's own bottom line; never set on the
	// user's words.
	Line string
}

// ImportSession is one transcript file: its key, where it is, and how many
// new messages it holds.
type ImportSession struct {
	Key, Src, Path string
	// New is the number of messages not in the chat yet.
	New int
	// First is the time of the first of them.
	First time.Time
	// Title and Total are set for a web chat: its name and how many
	// messages it holds in all.
	Title string
	Total int
}

// ParseImportTime reads an RFC 3339 time, to the second, in UTC.
func ParseImportTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC().Truncate(time.Second), true
}

// Word is what the owner sees of the choice and the last run: off (not
// chosen), declined, running, paused or done. A run whose process is gone
// (a crash) is done: the next import goes on where it stopped, by ids.
func (s ImportState) Word() string {
	switch {
	case s.Decision == "declined":
		return "declined"
	case s.Decision != "accepted":
		return "off"
	case s.Paused:
		return "paused"
	case s.Running && processAlive(s.RunPID):
		return "running"
	}
	return "done"
}

// transcriptFile is one transcript the scan reads.
type transcriptFile struct {
	Src, Path string
}

// ImportState is import.json.
type ImportState struct {
	V        int    `json:"v"`
	Offered  bool   `json:"offered"`
	Decision string `json:"decision"`
	Paused   bool   `json:"paused"`
	From     string `json:"from"`
	Since    string `json:"since"`
	Tools    bool   `json:"tools"`
	// Map holds the --map OLD=NEW words of the last accept.
	Map   []string `json:"map,omitempty"`
	Total int      `json:"total"`
	Done  int      `json:"done"`
	// Had and Left account for queued messages that were not logged: Had
	// were in the store already when their session's turn came; Left were
	// left out then (the session was skipped, unreadable or shorter than
	// counted). Done+Had+Left reaches Total.
	Had  int `json:"had,omitempty"`
	Left int `json:"left,omitempty"`
	// Last is the time of the newest message logged for each session.
	Last map[string]string `json:"last"`
	// Running is set while an import logs, by the process RunPID. There is
	// no queue: an import logs at once, under the store's short lock,
	// and an import run again goes on by message ids.
	Running bool `json:"running,omitempty"`
	RunPID  int  `json:"run_pid,omitempty"`
}

// Opts is the scan options the state holds.
func (s ImportState) Opts() ImportOpts {
	o := ImportOpts{From: s.From, Tools: s.Tools, Map: ParseMaps(s.Map)}
	if t, ok := ParseImportTime(s.Since); ok {
		o.Since = t
	}
	return o
}

// ReadImportState reads import.json in dir. A missing file is the empty
// state. A file that cannot be read as state is set aside as
// import.json.broken-<n> and the empty state is returned, so import never
// stops coppice.
func ReadImportState(dir string) (ImportState, error) {
	path := filepath.Join(dir, ImportFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyImport(), nil
	}
	if err != nil {
		return ImportState{}, err
	}
	var s ImportState
	if json.Unmarshal(data, &s) != nil || s.V != 1 {
		_ = os.Rename(path, freeName(path+".broken"))
		return emptyImport(), nil
	}
	if s.Last == nil {
		s.Last = map[string]string{}
	}
	return s, nil
}

// emptyImport is the state before any choice. Its map is empty, not null,
// so the file reads the same in both ports.
func emptyImport() ImportState {
	return ImportState{V: 1, Last: map[string]string{}}
}

// UpdateImportState reads import.json under a short lock, lets fn change
// it, and writes it back, so the command and the server never lose each
// other's change.
func UpdateImportState(dir string, fn func(*ImportState) error) error {
	if err := ensureDir(dir); err != nil {
		return err
	}
	unlock, err := lockImport(filepath.Join(dir, "import.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	s, err := ReadImportState(dir)
	if err != nil {
		return err
	}
	if err := fn(&s); err != nil {
		return err
	}
	data, err := encodeLine(s)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, ImportFile), data)
}

// ---- transcripts ----

// claudeSkip are the user texts Claude Code writes for its own commands.
var claudeSkip = []string{"<command-name>", "<command-message>", "<local-command-", "<system-reminder>",
	"Caveat: The messages below were generated by the user while running local commands."}

// codexSkip are the user texts Codex adds for its own setup.
var codexSkip = []string{"<environment_context>", "<user_instructions>", "<INSTRUCTIONS>", "# AGENTS.md"}

func hasAnyPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func objOf(v any) map[string]any { m, _ := v.(map[string]any); return m }

func strOf(v any) string { s, _ := v.(string); return s }

// blockText joins the text of a content value: a string, or the text of
// each block that has the given types.
func blockText(content any, types ...string) string {
	if s, ok := content.(string); ok {
		return s
	}
	list, _ := content.([]any)
	var parts []string
	for _, b := range list {
		o := objOf(b)
		if o == nil {
			continue
		}
		ok := false
		for _, t := range types {
			if strOf(o["type"]) == t {
				ok = true
			}
		}
		if t, isStr := o["text"].(string); ok && isStr {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n")
}

// callSummary is a tool call on one line: its name and the one field that
// says what it does.
func callSummary(name string, input any) string {
	o := objOf(input)
	line := name
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "prompt"} {
		var v string
		switch x := o[k].(type) {
		case string:
			v = x
		case []any:
			var ps []string
			for _, p := range x {
				ps = append(ps, strOf(p))
			}
			v = strings.Join(ps, " ")
		}
		if v != "" {
			line += " " + v
			break
		}
	}
	return clip(line, importToolBytes)
}

// readHook, when set, sees the path of every transcript read. Tests use it
// to prove where a read runs.
var readHook func(path string)

// sessionRead is what one transcript holds.
type sessionRead struct {
	key     string
	project string
	cwd     string // the session's cwd, after --map; "" when it names none
	msgs    []ImportMsg
}

// underAny reports whether dir is one of the dirs or inside one. Both are
// compared as written and with symlinks resolved, because Claude Code
// records the resolved cwd and a dir may be reached through a link (N-3).
func underAny(dir string, dirs []string) bool {
	if dir == "" {
		return false
	}
	forms := pathForms(dir)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, df := range pathForms(d) {
			for _, f := range forms {
				if f == df || strings.HasPrefix(f, strings.TrimRight(df, "/")+"/") {
					return true
				}
			}
		}
	}
	return false
}

// pathForms is the cleaned path, and the symlink-resolved one when the path
// exists and differs.
func pathForms(p string) []string {
	p = filepath.Clean(p)
	// Resolve the longest part that exists: a cwd may be gone by now.
	for head, tail := p, ""; ; {
		if r, err := filepath.EvalSymlinks(head); err == nil {
			if r = filepath.Join(r, tail); r != p {
				return []string{p, r}
			}
			break
		}
		up := filepath.Dir(head)
		if up == head {
			break
		}
		tail = filepath.Join(filepath.Base(head), tail)
		head = up
	}
	return []string{p}
}

// readSession reads the importable messages of one transcript file. A line
// that is not JSON, or has no time, is skipped. A session of coppice's own
// (its cwd is under o.Skip, or its first user message is a compactor
// question) gives no message (FM-R-78).
func readSession(path, src string, o ImportOpts) (sessionRead, error) {
	return readSessionKey(path, src, o, "")
}

// readSessionKey is readSession with the queue key fixed by the caller, for
// a second file that holds the same session id (FM-R-80).
func readSessionKey(path, src string, o ImportOpts, force string) (sessionRead, error) {
	if readHook != nil {
		readHook(path)
	}
	if src == SrcWeb {
		return readWebSession(path, force, o)
	}
	f, err := os.Open(path)
	if err != nil {
		return sessionRead{}, err
	}
	defer f.Close()
	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	r := sessionRead{key: src + ":" + stem}
	if o.SkipSessions.Has("", path) {
		o.LeftOut.add(leftSkipList)
		return r, nil
	}
	var lines [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for sc.Scan() {
		lines = append(lines, append([]byte(nil), sc.Bytes()...))
	}
	if err := sc.Err(); err != nil {
		return sessionRead{}, err
	}
	// First pass: the session id and the project, which every message names.
	cwd, sid := "", ""
	for _, ln := range lines {
		var v map[string]any
		if json.Unmarshal(ln, &v) != nil {
			continue
		}
		if src == SrcClaude {
			if sid == "" {
				sid = strOf(v["sessionId"])
			}
			if cwd == "" {
				cwd = strOf(v["cwd"])
			}
		} else if strOf(v["type"]) == "session_meta" {
			p := objOf(v["payload"])
			if sid == "" {
				sid = strOf(p["id"])
			}
			if cwd == "" {
				cwd = strOf(p["cwd"])
			}
		}
	}
	if sid != "" {
		r.key = src + ":" + sid
		// A file whose name does not hold its session id (a copy, a moved
		// or forked transcript) is its own session for the queue.
		if !strings.Contains(stem, sid) {
			r.key += "~" + stem
		}
	}
	if force != "" {
		r.key = force
	}
	cwd = o.project(cwd)
	if underAny(cwd, o.Skip) || o.SkipSessions.Has(sid, path) {
		switch {
		case o.SkipSessions.Has(sid, path):
			o.LeftOut.add(leftSkipList)
		case underAny(cwd, o.Routed):
			o.LeftOut.add(leftBranch)
		default:
			o.LeftOut.add(leftOwn)
		}
		return r, nil
	}
	r.cwd = cwd
	if cwd != "" {
		r.project = filepath.Base(cwd)
	} else if src == SrcClaude {
		r.project = filepath.Base(filepath.Dir(path))
	}
	head := src + " "
	where := ""
	if r.project != "" {
		where = " in " + r.project
	}
	add := func(role, text string, ts time.Time, act string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		if !o.Since.IsZero() && ts.Before(o.Since) {
			return
		}
		m := ImportMsg{Tag: head + role + where, Text: head + role + where + ": " + text, TS: ts, Act: act}
		if role == "assistant" {
			m.Line = ReplyLine(text)
		}
		r.msgs = append(r.msgs, m)
	}
	seen := map[string]int{}
	for n, ln := range lines {
		var v map[string]any
		if json.Unmarshal(ln, &v) != nil {
			continue
		}
		ts, ok := ParseImportTime(strOf(v["timestamp"]))
		if !ok {
			continue
		}
		if src == SrcClaude {
			readClaudeLine(v, n, r.key, o, ts, add)
		} else {
			readCodexLine(v, codexAct(ln, seen, sid, r.key), o, ts, add)
		}
	}
	// A compactor call of coppice itself: its one user message is the
	// compactor's question (FM-R-78).
	user := head + "user"
	for _, m := range r.msgs {
		if strings.HasPrefix(m.Text, user) {
			if strings.Contains(m.Text, CompactorMarker) {
				r.msgs = nil
			}
			break
		}
	}
	return r, nil
}

func readClaudeLine(v map[string]any, n int, key string, o ImportOpts, ts time.Time, add func(role, text string, ts time.Time, act string)) {
	typ := strOf(v["type"])
	if typ != "user" && typ != "assistant" {
		return
	}
	if v["isMeta"] == true || v["isSidechain"] == true {
		return
	}
	id := strOf(v["uuid"])
	if id == "" {
		id = fmt.Sprintf("%s.%d", key, n)
	}
	base := "imp:claude:" + id
	content := objOf(v["message"])["content"]
	text := blockText(content, "text")
	if !(typ == "user" && hasAnyPrefix(text, claudeSkip)) {
		add(typ, text, ts, base)
	}
	if !o.Tools {
		return
	}
	list, _ := content.([]any)
	for k, b := range list {
		bo := objOf(b)
		switch strOf(bo["type"]) {
		case "tool_use":
			add("tool", callSummary(strOf(bo["name"]), bo["input"]), ts, fmt.Sprintf("%s:t%d", base, k))
		case "tool_result":
			add("tool result", clip(blockText(bo["content"], "text"), importToolBytes), ts, fmt.Sprintf("%s:t%d", base, k))
		}
	}
}

// codexAct names a Codex line by its session id and its own bytes, so a
// copied or forked rollout that repeats a line brings it once (N-5). A line
// that repeats inside one file gets a count after its hash.
func codexAct(ln []byte, seen map[string]int, sid, key string) string {
	if sid == "" {
		sid = key
	}
	sum := sha256.Sum256(ln)
	h := hex.EncodeToString(sum[:8])
	k := seen[h]
	seen[h]++
	act := "imp:codex:" + sid + ":" + h
	if k > 0 {
		act += fmt.Sprintf(".%d", k)
	}
	return act
}

func readCodexLine(v map[string]any, act string, o ImportOpts, ts time.Time, add func(role, text string, ts time.Time, act string)) {
	if strOf(v["type"]) != "response_item" {
		return
	}
	p := objOf(v["payload"])
	switch strOf(p["type"]) {
	case "message":
		role := strOf(p["role"])
		if role != "user" && role != "assistant" {
			return
		}
		text := blockText(p["content"], "input_text", "output_text", "text")
		if role == "user" && hasAnyPrefix(strings.TrimSpace(text), codexSkip) {
			return
		}
		add(role, text, ts, act)
	case "function_call":
		if !o.Tools {
			return
		}
		var args any
		_ = json.Unmarshal([]byte(strOf(p["arguments"])), &args)
		add("tool", callSummary(strOf(p["name"]), args), ts, act)
	case "function_call_output":
		if !o.Tools {
			return
		}
		add("tool result", clip(strOf(p["output"]), importToolBytes), ts, act)
	}
}

// transcriptFiles lists the transcript files under home for the sources o
// takes, in path order.
func transcriptFiles(home string, o ImportOpts) []transcriptFile {
	var out []transcriptFile
	if o.Dir != "" {
		var names []string
		for _, pat := range []string{"*.jsonl", filepath.Join("*", "*.jsonl")} {
			m, _ := filepath.Glob(filepath.Join(o.Dir, pat))
			names = append(names, m...)
		}
		sort.Strings(names)
		for _, p := range names {
			out = append(out, transcriptFile{Src: SrcClaude, Path: p})
		}
		return out
	}
	if o.takes(SrcClaude) {
		names, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", "*.jsonl"))
		sort.Strings(names)
		for _, p := range names {
			out = append(out, transcriptFile{Src: SrcClaude, Path: p})
		}
	}
	if o.takes(SrcCodex) {
		root := filepath.Join(home, ".codex", "sessions")
		var names []string
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), ".jsonl") {
				names = append(names, p)
			}
			return nil
		})
		sort.Strings(names)
		for _, p := range names {
			out = append(out, transcriptFile{Src: SrcCodex, Path: p})
		}
	}
	return out
}

// TranscriptSig is a cheap signature of the transcript files under home:
// their count, the newest mtime and the total size. It reads no file. A
// cached estimate is fresh only while the signature is the same (F-1).
func TranscriptSig(home string) string {
	files := transcriptFiles(home, ImportOpts{})
	var newest, size int64
	for _, f := range files {
		if fi, err := os.Stat(f.Path); err == nil {
			if t := fi.ModTime().UnixNano(); t > newest {
				newest = t
			}
			size += fi.Size()
		}
	}
	return fmt.Sprintf("%d/%d/%d", len(files), newest, size)
}

// newMsgs are the messages of r that are not in the chat. With the chat at
// hand the act ids decide, exactly: a later import with tool calls on still
// brings the calls that are older than the last message. Without it (the
// server's estimate), a message older than the session's last logged time
// counts as imported.
func newMsgs(r sessionRead, last string, has func(string) bool) []ImportMsg {
	lt, haveLast := ParseImportTime(last)
	var out []ImportMsg
	for _, m := range r.msgs {
		if has != nil {
			if has(m.Act) {
				continue
			}
		} else if haveLast && m.TS.Before(lt) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// Scan is the estimate pass: it reads the transcripts under home and lists
// the sessions that hold new messages, oldest first (first message time,
// then key). It calls no model and writes nothing. has says whether an act
// id is in the chat already; nil means none is.
func Scan(home string, o ImportOpts, st ImportState, has func(string) bool) []ImportSession {
	return ScanContext(context.Background(), home, o, st, has)
}

// ScanContext is Scan that stops between files when ctx ends.
func ScanContext(ctx context.Context, home string, o ImportOpts, st ImportState, has func(string) bool) []ImportSession {
	var out []ImportSession
	seen := map[string]bool{}
	for _, f := range transcriptFiles(home, o) {
		if ctx.Err() != nil {
			return nil
		}
		r, err := readSession(f.Path, f.Src, o)
		if err != nil {
			o.LeftOut.add(leftUnread)
			continue
		}
		if seen[r.key] {
			// Two files with one session id and one name: the second is its
			// own session, keyed by its path (FM-R-80).
			sum := sha256.Sum256([]byte(f.Path))
			key := r.key + "~" + hex.EncodeToString(sum[:4])
			if seen[key] {
				continue
			}
			if r, err = readSessionKey(f.Path, f.Src, o, key); err != nil {
				continue
			}
		}
		seen[r.key] = true
		fresh := newMsgs(r, st.Last[r.key], has)
		if len(fresh) == 0 {
			continue
		}
		out = append(out, ImportSession{Key: r.key, Src: f.Src, Path: f.Path, New: len(fresh), First: fresh[0].TS})
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].First.Equal(out[b].First) {
			return out[a].First.Before(out[b].First)
		}
		return out[a].Key < out[b].Key
	})
	return out
}

// LeftOut counts the sessions a scan leaves out, by why.
type LeftOut struct{ Branch, SkipList, Own, Unread int }

const (
	leftBranch = iota
	leftSkipList
	leftOwn
	leftUnread
)

func (l *LeftOut) add(why int) {
	if l == nil {
		return
	}
	switch why {
	case leftBranch:
		l.Branch++
	case leftSkipList:
		l.SkipList++
	case leftUnread:
		l.Unread++
	default:
		l.Own++
	}
}

// Describe is the left-out lines of a dry run or an import, "" when none.
func (l *LeftOut) Describe() string {
	if l == nil {
		return ""
	}
	var b strings.Builder
	if l.Branch > 0 {
		fmt.Fprintf(&b, "left out: %s in a branch's folder (it logs into its branch)\n", plural(l.Branch, "chat"))
	}
	if l.SkipList > 0 {
		fmt.Fprintf(&b, "left out: %s on the skip list (a worker's or a lead's own chat)\n", plural(l.SkipList, "chat"))
	}
	if l.Own > 0 {
		fmt.Fprintf(&b, "left out: %s in the floor's own folders\n", plural(l.Own, "chat"))
	}
	if l.Unread > 0 {
		fmt.Fprintf(&b, "left out: %s that could not be read\n", plural(l.Unread, "chat"))
	}
	return b.String()
}

// ImportCount totals a scan.
type ImportCount struct{ Sessions, Messages int }

// Totals counts the sessions and messages of a scan, all and by source.
func Totals(ss []ImportSession) (all ImportCount, by map[string]ImportCount) {
	by = map[string]ImportCount{}
	for _, s := range ss {
		all.Sessions++
		all.Messages += s.New
		c := by[s.Src]
		c.Sessions++
		c.Messages += s.New
		by[s.Src] = c
	}
	return all, by
}

func plural(n int, one string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// Describe is the estimate as the owner reads it.
func Describe(ss []ImportSession) string {
	all, by := Totals(ss)
	var b strings.Builder
	fmt.Fprintf(&b, "past chats: %d (about %s)\n", all.Sessions, plural(all.Messages, "message"))
	for _, src := range []string{SrcClaude, SrcCodex} {
		if c, ok := by[src]; ok {
			fmt.Fprintf(&b, "  %s: %s, %s\n", src, plural(c.Sessions, "chat"), plural(c.Messages, "message"))
		}
	}
	return b.String()
}

// Decline records that the owner said no. The command still works later.
func Decline(dir string) error {
	return UpdateImportState(dir, func(st *ImportState) error {
		st.Decision, st.Offered = "declined", true
		return nil
	})
}

// SetPaused pauses or resumes the queue.
func SetPaused(dir string, paused bool) error {
	return UpdateImportState(dir, func(st *ImportState) error {
		st.Paused = paused
		return nil
	})
}

// HasAct says whether the log holds a message with this client act id.
func (c *Chat) HasAct(act string) bool { return len(c.acts[act]) > 0 }

// importDone says whether the log holds all of an imported message. A
// message with some of its parts logged (an append that failed part way) is
// not done; an id that carries other words is done, so it is never logged
// twice under one id (FM-R-82).
func (c *Chat) importDone(m ImportMsg) bool {
	if !c.HasAct(m.Act) {
		return false
	}
	if !c.actMatches(m.Act, m.Text, m.Tag) {
		return true
	}
	return len(c.acts[m.Act]) >= len(splitTagged(keepText(m.Text), m.Tag, c.cfg.SplitBytes))
}

// AppendImported logs one past message, dated when it was said, with the
// act id that keeps it from being logged twice. A call after a failed one
// logs only the parts the log does not hold, and none when it holds all
// (FM-R-82).
func (c *Chat) AppendImported(ctx context.Context, m ImportMsg) ([]int64, error) {
	endW, berr := c.begin()
	if berr != nil {
		return nil, berr
	}
	defer endW()
	text, act, meta := m.Text, m.Act, Meta{Line: m.Line, Tag: m.Tag}
	have := c.acts[act]
	if len(have) == 0 {
		return c.appendMeta(ctx, KindPast, text, m.TS, act, 0, meta)
	}
	if !c.actMatches(act, text, m.Tag) || c.importDone(ImportMsg{Text: text, Act: act, Tag: m.Tag}) {
		return have, nil
	}
	return c.appendMeta(ctx, KindPast, text, m.TS, act, len(have), meta)
}

// Progress is "done of total" for the status line, and how the messages
// that were not logged now are accounted for.
func (s ImportState) Progress() string {
	line := fmt.Sprintf("%d of %s", s.Done+s.Had, plural(s.Total, "message"))
	var parts []string
	if s.Done > 0 && (s.Had > 0 || s.Left > 0) {
		parts = append(parts, fmt.Sprintf("%d logged", s.Done))
	}
	if s.Had > 0 {
		parts = append(parts, fmt.Sprintf("%d already in the store", s.Had))
	}
	if s.Left > 0 {
		parts = append(parts, fmt.Sprintf("%d left out (skipped or unreadable when their turn came)", s.Left))
	}
	if len(parts) > 0 {
		line += ": " + strings.Join(parts, ", ")
	}
	return line
}
