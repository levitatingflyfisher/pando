package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/levitatingflyfisher/pando/internal/datahome"
	"github.com/levitatingflyfisher/pando/internal/pandoskip"
)

// Round 7: a message enters the log when it is said. Every agent writes
// into the one store, and each line keeps who said it, in which harness and
// in which chat. A live message is told apart from an import by its kind
// (user or steward, not past) and is never logged twice: its act id is built
// from the source and the source's own message id.

// Meta says where a message came from.
type Meta struct {
	Src  string // the harness: claude-code, hermes, ...
	Chat string // the chat, session or thread inside it
	Who  string // the person, where the harness records one
	// Line is the agent's own bottom line for its reply.
	Line string
	// Tag is the speaker tag the text begins with, before ": ". It is not
	// stored: every part of a split message carries it (O42).
	Tag string
}

// Live is one message to log as it is said.
type Live struct {
	Kind string // KindUser or KindSteward
	Text string
	At   time.Time
	// Act is the key that keeps the message from being logged twice.
	Act string
	Meta
}

// AppendLive logs m unless its act is in the log already. fresh is false
// when the log held it. A message whose parts were only partly logged is
// finished, as AppendImported does.
func (c *Chat) AppendLive(ctx context.Context, m Live) (fresh bool, err error) {
	endW, berr := c.begin()
	if berr != nil {
		return false, berr
	}
	defer endW()
	if m.Act == "" {
		return false, errors.New("pando: a live message needs an act id")
	}
	if strings.TrimSpace(keepText(m.Text)) == "" {
		return false, nil
	}
	have := c.acts[m.Act]
	if len(have) > 0 && (!c.actMatches(m.Act, m.Text, m.Tag) || c.importDone(ImportMsg{Text: m.Text, Act: m.Act, Tag: m.Tag})) {
		return false, nil
	}
	_, err = c.appendMeta(ctx, m.Kind, m.Text, m.At, m.Act, len(have), m.Meta)
	return err == nil, err
}

// SkipOn is whether this process is not a chat of the owner's: a worker the
// steward started, or a model call daisugi makes for itself. It then gets
// no view and logs nothing.
func SkipOn(getenv func(string) string) bool {
	return getenv != nil && pandoskip.On(getenv(pandoskip.Var))
}

// SkipVar is the variable that marks a process as not the owner's chat.
const SkipVar = pandoskip.Var

// SkipListVar names the skip list a marked process lists its sessions in.
const SkipListVar = pandoskip.ListVar

// SkipEnviron is environ with SkipVar set. coppice uses it for the steward's
// turns and for the workers it spawns.
func SkipEnviron(environ []string) []string { return pandoskip.Environ(environ) }

// SkipEnvironWithList is SkipEnviron with the skip list of the data home that
// holds the stores named too. Every `claude -p` call below the process then
// lists its session id before it starts.
func SkipEnvironWithList(environ []string, dataHome string) []string {
	return pandoskip.WithList(pandoskip.Environ(environ), SkipListIn(dataHome))
}

// SkipDirs are the dirs whose Claude Code sessions the live feed never reads:
// the store itself and the coppice data dir, where the steward's pool workers
// run. A worker keeps nothing in the memory. The
// steward dir is not here: workers carry the skip marker and list, and a
// Claude Code pane steward is logged like any other chat.
func SkipDirs(storeDir, home string, getenv func(string) string) []string {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(storeDir)
	if d := getenv("COPPICE_DATA_DIR"); d != "" {
		add(d)
	}
	if storeDir != "" {
		add(filepath.Join(filepath.Dir(filepath.Dir(storeDir)), "coppice"))
	}
	if home != "" {
		for _, base := range datahome.Guarded(getenv, home) {
			add(filepath.Join(base, "coppice"))
		}
		if datahome.Usable(getenv("XDG_DATA_HOME"), home) == "" {
			add(filepath.Join(home, ".local", "share", "opendaisugi", "coppice"))
		}
		add(filepath.Join(datahome.StateDir(getenv, home), "coppice"))
	} else if st := getenv("XDG_STATE_HOME"); filepath.IsAbs(st) {
		add(filepath.Join(st, "coppice"))
	}
	return out
}

// ClaudeSrc is the Src of a Claude Code message.
const ClaudeSrc = "claude-code"

// IngestClaude reads one Claude Code transcript and logs the user and
// assistant messages the log does not hold. The act id is the same as the
// importer's (imp:claude:<uuid>), so an import and the live feed never log a
// message twice. It returns how many messages it added. A session of the
// compactor itself gives none (readSession drops it).
func (c *Chat) IngestClaude(ctx context.Context, path string, skip []string) (int, error) {
	endW, berr := c.begin()
	if berr != nil {
		return 0, berr
	}
	defer endW()
	// The list is read for each file: a worker's hook may add its session at
	// any time, and the file is small.
	r, err := readSession(path, SrcClaude, ImportOpts{From: SrcClaude, Skip: skip,
		SkipSessions: LoadSkip(SkipListPath(c.cfg.Dir))})
	if err != nil {
		return 0, err
	}
	chat := strings.TrimPrefix(r.key, SrcClaude+":")
	// A chat in a branch's folder belongs to that branch: its messages go
	// there and never into this log.
	target := c
	if len(r.msgs) > 0 {
		rt := NewRouter(c)
		defer rt.Close()
		if br := rt.Target(r.cwd); br != "" {
			if target, err = rt.Chat(ctx, br); err != nil {
				return 0, err
			}
		}
	}
	n := 0
	for _, m := range r.msgs {
		kind := KindUser
		if strings.HasPrefix(m.Text, "claude assistant") {
			kind = KindSteward
		}
		// Who is internal: nothing shown says "owner", and nothing grants
		// trust on it (the security ruling on O42).
		meta := Meta{Src: ClaudeSrc, Chat: chat, Who: "owner", Tag: m.Tag}
		if kind == KindSteward {
			meta.Line = ReplyLine(m.Text)
		}
		fresh, err := target.AppendLive(ctx, Live{Kind: kind, Text: m.Text, At: m.TS, Act: m.Act, Meta: meta})
		if err != nil {
			return n, err
		}
		if fresh {
			n++
		}
	}
	return n, nil
}

// HookEvent is the JSON a Claude Code hook gets on standard input.
type HookEvent struct {
	Event          string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Source         string `json:"source"`
	// Harness and Messages are a Turn event's (turn.go).
	Harness  string    `json:"harness"`
	Messages []TurnMsg `json:"messages"`
}

// HookInputMax is the most bytes of standard input a hook reads. An event
// over it is refused whole, never cut.
const HookInputMax = 8 << 20

// ReadHookEvent reads the event from in. A bad or empty input is an empty
// event, never an error: a hook must not fail the chat. The rules, which
// Rust's read_hook_event keeps too (O42):
//   - Key names match exactly. encoding/json would also take a key in
//     another case, by Unicode folding ("ſession_id" for "session_id"):
//     a reader that differs from every other is a way to smuggle a field.
//   - A key given twice: the last one counts.
//   - A field of the wrong type is left empty; a decimal at_ms is 0.
//   - Bytes that are not UTF-8 inside a string, and a lone surrogate
//     escape, are each U+FFFD; outside a string they are bad JSON.
//   - Only the first JSON value is read.
func ReadHookEvent(in io.Reader) HookEvent {
	var ev HookEvent
	b, _ := io.ReadAll(io.LimitReader(in, HookInputMax+1))
	if len(b) > HookInputMax {
		return ev
	}
	var obj map[string]json.RawMessage
	if json.NewDecoder(bytes.NewReader(b)).Decode(&obj) != nil {
		return ev
	}
	str := func(o map[string]json.RawMessage, k string) string {
		var s string
		_ = json.Unmarshal(o[k], &s)
		return s
	}
	ev = HookEvent{Event: str(obj, "hook_event_name"), SessionID: str(obj, "session_id"),
		TranscriptPath: str(obj, "transcript_path"), Cwd: str(obj, "cwd"), Prompt: str(obj, "prompt"),
		Source: str(obj, "source"), Harness: str(obj, "harness")}
	var msgs []json.RawMessage
	if json.Unmarshal(obj["messages"], &msgs) == nil {
		for _, raw := range msgs {
			var o map[string]json.RawMessage
			_ = json.Unmarshal(raw, &o)
			m := TurnMsg{Role: str(o, "role"), Text: str(o, "text")}
			_ = json.Unmarshal(o["at_ms"], &m.AtMs)
			ev.Messages = append(ev.Messages, m)
		}
	}
	return ev
}

// ViewData renders the store's view, unbuilt tail, and branch lines without
// appending prompt instructions such as LineAsk. "" when the store holds no
// message and no branches.
func (c *Chat) ViewData() string {
	lines := BranchLines(c.cfg.Dir)
	if c.Count() == 0 && lines == "" {
		return ""
	}
	var b strings.Builder
	viewHead(&b, c.cfg.Dir)
	b.WriteString("\n\n")
	b.WriteString(c.Render())
	// Messages the view does not hold yet (their nodes wait for a model)
	// are shown word for word, newest 20, so nothing said is out of sight.
	if n := c.NotInView(); n > 0 {
		from := c.view.Count
		if n > 20 {
			from = c.Count() - 20
		}
		b.WriteString("Not in the view yet:\n")
		for i := from; i < c.Count(); i++ {
			if m, err := c.Message(i); err == nil {
				fmt.Fprintf(&b, "%d: %s\n", i, clip(flat(m.Text), 300))
			}
		}
	}
	b.WriteString(lines)
	return b.String()
}

// ViewContext is the text a SessionStart hook prints as context: ViewData
// plus the LineAsk instruction. "" when the store holds no message.
func (c *Chat) ViewContext() string {
	data := c.ViewData()
	if data == "" {
		return ""
	}
	// Every harness that reads this view is asked for its own line:
	// the Claude hook, and `daisugi pando context` for
	// Hermes, pi and OpenCode.
	return data + "\n" + LineAsk + "\n"
}

// viewHead is the first paragraph of a view of the store or branch in dir,
// with no line break at its end.
func viewHead(b *strings.Builder, dir string) {
	if IsBranch(dir) {
		fmt.Fprintf(b, "Pando memory: the view of the branch %s, the chats of this agent's own part of the tree. ", filepath.Base(dir))
	} else {
		b.WriteString("Pando memory: the view of every chat the owner and the household had with any agent. ")
	}
	b.WriteString(ViewDataRule + " ")
	b.WriteString("Each line is a node named first+count. Use the pando tools: recall(query) finds where a word was said, ")
	b.WriteString("zoom(id, n) opens a node, date(id) gives the time, view() shows this again. ")
	b.WriteString("Fine detail is near now; the past is coarse.")
}

// SkipSession puts the session of a hook event on the skip list: its id and
// its transcript path. It never fails the hook. A hook runs on every event of
// a long session, so an id that is listed already is not written again: the
// list grows by a session, not by a turn.
func SkipSession(list string, ev HookEvent) {
	// A worker lists its own session only: an id an act id can carry, from
	// its own event. Never a path, which could name another session's
	// transcript (security O42 review). The list matches a transcript by its
	// file name, which is the session id.
	if !turnName.MatchString(ev.SessionID) || LoadSkip(list)[ev.SessionID] {
		return
	}
	_ = AppendSkip(list, ev.SessionID)
}

// HookLogName is the file in the store dir where a hook writes its errors.
const HookLogName = "hook.log"

// RunHook handles one Claude Code hook call and returns the text for
// standard output. It never returns an error: a failure goes to hook.log
// in the store and the chat goes on. SessionStart prints the view as
// context. UserPromptSubmit and Stop log the transcript's new messages.
func RunHook(ctx context.Context, dir string, ev HookEvent, skip []string, now func() time.Time) (out string) {
	logErr := func(err error) {
		if err == nil {
			return
		}
		_ = os.MkdirAll(dir, 0o700)
		f, e := os.OpenFile(filepath.Join(dir, HookLogName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if e != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "%s %s: %v\n", time.Now().UTC().Format(DateLayout), ev.Event, err)
	}
	defer func() {
		if r := recover(); r != nil {
			logErr(fmt.Errorf("panic: %v", r))
			out = ""
		}
	}()
	switch ev.Event {
	case "SessionStart":
		text, err := ViewContextOf(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logErr(err)
				recordHookUsage(dir, HookUsage{Event: ev.Event, Miss: missOf(err)})
			}
			return ""
		}
		if text == "" {
			return ""
		}
		recordHookUsage(dir, HookUsage{Event: ev.Event, ViewBytes: len(text)})
		b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "SessionStart", "additionalContext": text}})
		return string(b) + "\n"
	case TurnEvent:
		if len(ev.Messages) == 0 {
			return ""
		}
		c, err := OpenWait(ctx, Config{Dir: dir, Now: now}, 3*time.Second)
		if err != nil {
			logErr(err)
			recordHookUsage(dir, HookUsage{Event: ev.Event, Miss: missOf(err)})
			return ""
		}
		defer c.Close()
		n, err := c.LogTurn(ctx, ev)
		if err != nil {
			logErr(err)
			recordHookUsage(dir, HookUsage{Event: ev.Event, Saved: n, Miss: missOf(err)})
		} else {
			recordHookUsage(dir, HookUsage{Event: ev.Event, Saved: n})
		}
	case "UserPromptSubmit", "Stop", "SessionEnd", "PreCompact":
		if ev.TranscriptPath == "" {
			return ""
		}
		c, err := OpenWait(ctx, Config{Dir: dir, Now: now}, 3*time.Second)
		if err != nil {
			logErr(err)
			recordHookUsage(dir, HookUsage{Event: ev.Event, Miss: missOf(err)})
			return ""
		}
		defer c.Close()
		n, err := c.IngestClaude(ctx, ev.TranscriptPath, skip)
		if err != nil {
			logErr(err)
			recordHookUsage(dir, HookUsage{Event: ev.Event, Saved: n, Miss: missOf(err)})
		} else {
			recordHookUsage(dir, HookUsage{Event: ev.Event, Saved: n})
		}
	}
	return ""
}
