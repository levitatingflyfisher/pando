package pando

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/levitatingflyfisher/pando/internal/datahome"
)

// HookStore handles one hook event for the store in dir, as `daisugi
// pando hook` does: a worker logs nothing and lists its session; a
// transcript is read only under the O42 check; a Turn event that is forged
// or crosses branches is dropped; a chat with a branch (its marker, or a
// working dir in a branch's folder) is logged into that branch and sees
// it, every other chat the store. It returns the text for standard output
// and never fails the chat. A harness that links this package (sprig)
// logs its turns through here too, so its turns and a Claude chat's take
// one path.
func HookStore(ctx context.Context, dir string, ev HookEvent, getenv func(string) string, home string, now func() time.Time) string {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if SkipOn(getenv) {
		// Not the owner's chat: no view, nothing logged (a worker
		// never touches the memory). The session goes on the
		// skip list, so the follow service and the importer leave its
		// transcript alone (it lives in a project dir, where the owner's
		// own chats live too).
		// A spawner that names its own list (DAISUGI_PANDO_SKIPLIST, as
		// coppice does under a --data-dir of its own) is listed there too.
		list := SkipListPath(dir)
		SkipSession(list, ev)
		if named := getenv(SkipListVar); named != "" && named != list {
			SkipSession(named, ev)
		}
		return ""
	}
	if ReadsTranscript(ev.Event) {
		// O42: the event names its transcript, and any process can send
		// one. Only a Claude Code transcript of the event's own session,
		// under the user's home (from the password database, never
		// $HOME)/.claude/projects, is read; anything else logs
		// nothing. The path read is the one with its links resolved.
		p, ok := ClaudeTranscript(WardenHome(), ev)
		if !ok {
			return ""
		}
		ev.TranscriptPath = p
	}
	branchMark := strings.TrimSpace(getenv(BranchVar))
	if ev.Event == TurnEvent && TurnRefused(dir, branchMark, ev) {
		return "" // forged, oversize or crossing branches: nothing made, nothing logged
	}
	if br := SessionBranch(dir, branchMark, ev.Cwd); br != "" {
		// A lead's chat (the marker, or a working dir in the branch's
		// folder): its view is its branch, and what it says goes into
		// its branch, never into the store above.
		return RunBranchHook(ctx, dir, br, ev, SkipDirs(dir, home, getenv), now)
	}
	return RunHook(ctx, dir, ev, SkipDirs(dir, home, getenv), now)
}

// DataHome is daisugi's data home, the dir that holds pando/: the rule
// every daisugi command uses ($OPENDAISUGI_HOME, else the XDG data dir,
// else ~/.opendaisugi).
func DataHome(getenv func(string) string, home string) string {
	return datahome.Dir(getenv, home, datahome.Exists)
}

// The markers of a harness run, read from its environment.
const (
	// StoreVar names the store a harness run logs into when its command
	// line names none: sprig's --pando-store default. A parent sets it for
	// its children, so a tree of agents is one tree of conversations.
	StoreVar = "SPRIG_PANDO_STORE"
	// ParentVar says what a child's parent sees: ParentStore for the
	// store's root, or the parent's branch. A child of a run at the root
	// sees the store's view beside its own branch's.
	ParentVar = "SPRIG_PANDO_PARENT"
)

// ParentStore is ParentVar for a parent at the root of the store. It is
// no branch label: a label starts with a letter or a digit.
const ParentStore = "."

// ContextMax is the most bytes of one view a harness puts in a turn: the
// view's own top size (DefaultViewMax), and room for the newest messages
// not in the view yet (20 at 300 bytes) and the branch lines. A child
// carries two views, its branch's and its parent's.
const ContextMax = DefaultViewMax + 32<<10

// HarnessConfig is what a harness run tells OpenHarness.
type HarnessConfig struct {
	DataHome string // the data home that holds pando/
	Store    string // the store; "" is no memory
	Harness  string // the harness name a Turn event carries: sprig
	Session  string // the run's session id
	Cwd      string // the run's working dir
	Home     string // $HOME, for the skip dirs
	// Getenv reads the markers: DAISUGI_PANDO_SKIP, DAISUGI_PANDO_BRANCH
	// and ParentVar. Nil reads none.
	Getenv func(string) string
	Now    func() time.Time
	// ReadOnly, when true, lets the run read the store's view and tools
	// without logging turns back into the store. A corpus-mode store is
	// always read-only in a harness.
	ReadOnly bool
}

// Harness is one harness run's memory: the store it logs into, the scope
// it reads, and the view it carries.
type Harness struct {
	cfg      HarnessConfig
	storeDir string
	branch   string // the branch its turns go into; "" is the store
	read     Scope  // what its tools read
	parent   string // the dir of the parent's view, when it is not its own
	readOnly bool
}

// NoStoreNotice and WorkerNotice are the one line a run without a memory
// prints.
const (
	NoStoreNotice = "pando: no store is set (--pando-store or " + StoreVar + "); this run logs nowhere and sees no memory"
	WorkerNotice  = "pando: this process is a worker (" + SkipVar + "); it logs nowhere and sees no memory"
)

// OpenHarness opens a harness run's memory. With no store, or in a worker,
// it returns no memory and the one line to print. A store or a branch
// name that is not one is an error. It writes nothing.
func OpenHarness(cfg HarnessConfig) (*Harness, string, error) {
	if cfg.Getenv == nil {
		cfg.Getenv = func(string) string { return "" }
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if t := strings.TrimSpace(cfg.Store); t == "" {
		return nil, NoStoreNotice, nil
	} else if strings.EqualFold(t, "none") {
		return nil, "", nil
	}
	if SkipOn(cfg.Getenv) {
		return nil, WorkerNotice, nil
	}
	dir, err := StoreDir(cfg.DataHome, cfg.Store)
	if err != nil {
		return nil, "", err
	}
	h := &Harness{cfg: cfg, storeDir: dir, readOnly: cfg.ReadOnly || StoreMode(dir) == ModeCorpus}
	marker := strings.TrimSpace(cfg.Getenv(BranchVar))
	if marker != "" {
		if _, err := ParseBranch(marker); err != nil {
			return nil, "", err
		}
	}
	h.branch = SessionBranch(dir, marker, cfg.Cwd)
	h.read = Scope{Store: dir, Dir: dir}
	if h.branch != "" {
		bd, err := BranchDir(dir, h.branch)
		if err != nil {
			return nil, "", err
		}
		h.read = Scope{Store: dir, Dir: bd, Branch: h.branch}
		switch p := strings.TrimSpace(cfg.Getenv(ParentVar)); {
		case p == ParentStore:
			// The parent is at the root: the child sees what it sees.
			h.parent = dir
			h.read = Scope{Store: dir, Dir: dir}
		case p != "" && p != h.branch:
			return nil, "", fmt.Errorf("pando: %s names %q, but branches are one level deep: a child's parent is the store or its own branch", ParentVar, p)
		}
	}
	return h, "", nil
}

// Store is the store's name; Branch the branch its turns go into ("" for
// the store); ReadOnly reports whether turns are not logged to the store.
func (h *Harness) Store() string  { return h.cfg.Store }
func (h *Harness) Branch() string { return h.branch }
func (h *Harness) ReadOnly() bool { return h.readOnly }

// ownDir is the dir its turns go into.
func (h *Harness) ownDir() string {
	if h.branch == "" {
		return h.storeDir
	}
	d, _ := BranchDir(h.storeDir, h.branch)
	return d
}

// Context is the memory the run carries in every turn (with LineAsk).
func (h *Harness) Context() string {
	return h.contextRendered(true)
}

// ContextData is the memory view data without LineAsk prompt instructions,
// letting harnesses such as sprig decide explicitly whether to ask for
// <pando-line> tags instead of stripping LineAsk back out.
func (h *Harness) ContextData() string {
	return h.contextRendered(false)
}

func (h *Harness) contextRendered(includeLineAsk bool) string {
	own := viewText(h.ownDir(), includeLineAsk)
	if h.parent == "" {
		return own
	}
	par := viewText(h.parent, includeLineAsk)
	if par == "" {
		return own
	}
	var b strings.Builder
	if own != "" {
		b.WriteString(own)
		b.WriteString("\n")
	}
	b.WriteString("Pando memory of the parent: this run is a child of the tree. Its parent's view follows; zoom and recall reach it.\n\n")
	b.WriteString(par)
	return b.String()
}

// viewText is the view text of a store or branch dir, bounded; "" for a
// dir that holds no message or cannot be read.
func viewText(dir string, includeLineAsk bool) string {
	var (
		t   string
		err error
	)
	if includeLineAsk {
		t, err = ViewContextOf(dir)
	} else {
		t, err = ViewDataOf(dir)
	}
	if err != nil {
		if !hasMain(dir) {
			t = BranchLines(dir)
		} else {
			return ""
		}
	}
	return boundContext(t)
}

// boundContext cuts a view text to ContextMax bytes: it keeps the first
// paragraph (what the view is and how to read it) and the newest end,
// with a line that says how much was cut between them.
func boundContext(t string) string {
	if len(t) <= ContextMax {
		return t
	}
	head := t
	if i := strings.Index(t, "\n\n"); i >= 0 && i < ContextMax/4 {
		head = t[:i+1]
	} else {
		head = ""
	}
	mark := fmt.Sprintf("[%d bytes of older view lines cut]\n", len(t))
	keep := ContextMax - len(head) - len(mark)
	tail := t[len(t)-keep:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		tail = tail[i+1:] // start on a whole line
	}
	return head + mark + tail
}

// HarnessTool is one read tool as the model sees it.
type HarnessTool struct {
	Name        string
	Description string
	Schema      map[string]any
}

// Tools are the read tools of a harness run: recall, zoom and date. The
// view is in the context already. No tool writes.
func (h *Harness) Tools() []HarnessTool {
	var out []HarnessTool
	for _, t := range ScopeTools(true) {
		m := t.(map[string]any)
		out = append(out, HarnessTool{Name: m["name"].(string), Description: m["description"].(string),
			Schema: m["inputSchema"].(map[string]any)})
	}
	// recall first: it is where a model starts.
	return []HarnessTool{out[2], out[0], out[1]}
}

// Call answers one read tool inside the run's scope. Each call reads the
// store as it is now and takes no lock.
func (h *Harness) Call(name string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	sc := h.read
	if _, err := os.Stat(sc.Dir); err != nil {
		return "The memory holds no message yet.", nil
	}
	switch name {
	case "recall":
		return ToolRecallScope(sc, args)
	case "zoom":
		return ToolZoomScope(sc, args)
	case "date":
		return ToolDateScope(sc, args)
	}
	return "", errors.New("no pando tool named " + name + ": the tools are recall, zoom and date")
}

// LogTurn logs messages of the run as a Turn event, through HookStore:
// the path the Claude Code hooks and pi take. A failure goes to the
// store's hook.log, as a hook's does; the error returned is only a bad
// event.
func (h *Harness) LogTurn(ctx context.Context, msgs ...TurnMsg) error {
	if h.readOnly || len(msgs) == 0 {
		return nil
	}
	ev := HookEvent{Event: TurnEvent, Harness: h.cfg.Harness, SessionID: h.cfg.Session, Cwd: h.cfg.Cwd, Messages: msgs}
	if TurnRefused(h.storeDir, strings.TrimSpace(h.cfg.Getenv(BranchVar)), ev) {
		return fmt.Errorf("pando: the turn of %s session %q was refused (a harness or a session id a turn cannot carry, or a branch that crosses its folder)", h.cfg.Harness, h.cfg.Session)
	}
	HookStore(ctx, h.storeDir, ev, h.cfg.Getenv, h.cfg.Home, h.cfg.Now)
	return nil
}

// CallSummary is a tool call as one line, the way the importer writes a
// Claude Code or Codex call: the name and its first telling argument.
func CallSummary(name string, input any) string { return callSummary(name, input) }
