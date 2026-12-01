package pando

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/levitatingflyfisher/pando/internal/pandoskip"
)

// One tree with flat branches. A long-running agent (a
// project lead the steward starts) gets a branch: a store of its own inside
// the store, <store>/branches/<label>/, with the same layout. Branches are
// one level deep; a branch never holds a branch. Everything a lead says goes
// into its branch, never into the log above it. A lead sees its branch; the
// store sees every branch.
//
// A branch is the lead's folder: <store>/branches/<label>/folder holds one
// absolute dir, and a chat whose working dir is inside it is that branch's.
// A process that carries the branch marker (BranchVar, which coppice sets
// when it starts a lead pane) is that branch's wherever it runs. Anything
// else is the store's.
//
// A branch is not a second store (PD-R-2 stands): it lives inside one store,
// and no code reads two stores.

// BranchesDir is the dir under a store that holds its branches.
const BranchesDir = "branches"

// BranchFile marks a branch dir and holds its state.
const BranchFile = "branch.json"

// FolderFile is the file in a branch dir that names its folder.
const FolderFile = "folder"

// BranchVar names the branch of this process (see pandoskip.BranchVar).
const BranchVar = pandoskip.BranchVar

// Branch states.
const (
	BranchOpen   = "open"
	BranchClosed = "closed"
)

// BranchInfo is branch.json. Path is the name the branch was made with;
// a store that was flattened keeps the old path here, and the dir name is
// what names the branch.
type BranchInfo struct {
	Path    string `json:"path"`
	Created string `json:"created"`
	State   string `json:"state"`
	Closed  string `json:"closed,omitempty"`
}

var labelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidLabel says whether label can name a branch: letters, digits, dot,
// dash and underscore, 1 to 64, starting with a letter or digit.
func ValidLabel(label string) bool { return labelRe.MatchString(label) && label != ".." }

// nestedWhy is why a branch name with a "/" is refused.
const nestedWhy = "branches are one level deep: give one label, such as payments or payments.ui"

// ParseBranch checks a branch name and returns it as its one label. It
// refuses an empty name, a path with a "/" (branches are one level deep)
// and a label that is not valid.
func ParseBranch(name string) ([]string, error) {
	if name == "" {
		return nil, errors.New("the branch is empty")
	}
	if parts := strings.Split(name, "/"); len(parts) > 1 {
		nested := true
		for _, p := range parts {
			nested = nested && ValidLabel(p)
		}
		if nested {
			return nil, fmt.Errorf("bad branch %q: %s", name, nestedWhy)
		}
	}
	if !ValidLabel(name) {
		return nil, fmt.Errorf("bad branch %q: a label is letters, digits, dot, dash and underscore, 1 to 64, starting with a letter or digit", name)
	}
	return []string{name}, nil
}

// BranchDir is the dir of the branch name in the store in storeDir. Neither
// the branches dir nor the branch may be a symbolic link. It does not say
// whether the branch exists.
func BranchDir(storeDir, name string) (string, error) {
	if _, err := ParseBranch(name); err != nil {
		return "", err
	}
	if err := noLink(storeDir, BranchesDir, name); err != nil {
		return "", err
	}
	return filepath.Join(storeDir, BranchesDir, name), nil
}

// ExistingBranch is BranchDir for a branch that exists: a real dir that
// holds branch.json.
func ExistingBranch(storeDir, name string) (string, error) {
	d, err := BranchDir(storeDir, name)
	if err != nil {
		return "", err
	}
	if !IsBranch(d) {
		return "", fmt.Errorf("no branch %s", name)
	}
	return d, nil
}

// IsBranch says whether dir is a branch: a real dir with a branch.json.
func IsBranch(dir string) bool {
	st, err := os.Lstat(filepath.Join(dir, BranchFile))
	return err == nil && st.Mode().IsRegular()
}

// ReadBranch reads branch.json.
func ReadBranch(dir string) (BranchInfo, error) {
	var bi BranchInfo
	b, err := readFile(filepath.Join(dir, BranchFile))
	if err != nil {
		return bi, err
	}
	if err := json.Unmarshal(b, &bi); err != nil {
		return bi, fmt.Errorf("pando: %s is not valid JSON: %w", filepath.Join(dir, BranchFile), err)
	}
	if bi.State == "" {
		bi.State = BranchOpen
	}
	return bi, nil
}

func writeBranch(dir string, bi BranchInfo) error {
	b, err := encodeLine(bi)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, BranchFile), b)
}

// EnsureBranch makes the branch when it is missing, with its branch.json,
// and returns its dir. A closed branch stays closed: a message or a Hermes
// row goes into it without opening it again (fix 1, F5). Only a new
// long-running agent opens it again (ReopenBranch).
func EnsureBranch(storeDir, name string, now func() time.Time) (string, error) {
	return ensureBranch(storeDir, name, now, false)
}

// ReopenBranch is EnsureBranch that also opens a closed branch again: the
// steward starts a long-running agent in it.
func ReopenBranch(storeDir, name string, now func() time.Time) (string, error) {
	return ensureBranch(storeDir, name, now, true)
}

func ensureBranch(storeDir, name string, now func() time.Time, reopen bool) (string, error) {
	if now == nil {
		now = time.Now
	}
	d, err := BranchDir(storeDir, name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(d, dirMode); err != nil {
		return "", err
	}
	if err := noLink(storeDir, BranchesDir, name); err != nil {
		return "", err
	}
	bi, err := ReadBranch(d)
	switch {
	case errors.Is(err, os.ErrNotExist):
		bi = BranchInfo{Path: name, Created: now().UTC().Format(DateLayout), State: BranchOpen}
	case err != nil:
		return "", err
	case bi.State == BranchOpen || !reopen:
		return d, nil
	default:
		bi.State, bi.Closed = BranchOpen, ""
	}
	if err := writeBranch(d, bi); err != nil {
		return "", err
	}
	return d, nil
}

// CloseBranch marks a branch closed. A closed branch keeps every message
// and stays searchable from above; the view above no longer names it.
func CloseBranch(storeDir, name string, now func() time.Time) error {
	if now == nil {
		now = time.Now
	}
	d, err := ExistingBranch(storeDir, name)
	if err != nil {
		return err
	}
	bi, err := ReadBranch(d)
	if err != nil {
		return err
	}
	if bi.State == BranchClosed {
		return nil
	}
	bi.State, bi.Closed = BranchClosed, now().UTC().Format(DateLayout)
	return writeBranch(d, bi)
}

// ListBranches names the branches of the store in dir, sorted. A branch
// dir has no branches, so it lists none.
func ListBranches(dir string) []string {
	if noLink(dir, BranchesDir) != nil {
		return nil
	}
	ents, err := os.ReadDir(filepath.Join(dir, BranchesDir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() || !ValidLabel(e.Name()) {
			continue
		}
		if IsBranch(filepath.Join(dir, BranchesDir, e.Name())) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// ---- the folder: which chats belong to which branch ----

// BranchFolder is the folder of a branch, or "" when none is set or the
// file is not one absolute path.
func BranchFolder(storeDir, name string) string {
	d, err := BranchDir(storeDir, name)
	if err != nil || noLink(d, FolderFile) != nil {
		return ""
	}
	b, err := readFile(filepath.Join(d, FolderFile))
	if err != nil {
		return ""
	}
	f := strings.TrimSpace(string(b))
	if !filepath.IsAbs(f) || strings.ContainsAny(f, "\r\n") {
		return ""
	}
	return filepath.Clean(f)
}

// BranchFolders maps each branch of the store that has a folder to it.
func BranchFolders(storeDir string) map[string]string {
	out := map[string]string{}
	for _, b := range ListBranches(storeDir) {
		if f := BranchFolder(storeDir, b); f != "" {
			out[b] = f
		}
	}
	return out
}

// folderList is the folders of the store's branches, sorted: the importer
// leaves the chats in them alone.
func folderList(storeDir string) []string {
	var out []string
	for _, f := range BranchFolders(storeDir) {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// nests says whether a and b are the same dir or one holds the other.
func nests(a, b string) bool { return underAny(a, []string{b}) || underAny(b, []string{a}) }

// SetBranchFolder makes the branch when it is missing (and opens it again
// when closed: a lead starts in it) and sets its folder. The folder must be
// absolute. It refuses a folder that is, holds or sits inside another
// branch's folder: a chat must have one branch.
func SetBranchFolder(storeDir, name, folder string) error {
	return setBranchFolder(storeDir, name, folder, true)
}

// setBranchFolder is SetBranchFolder; reopen false leaves a closed branch
// closed (flatten sets folders and opens nothing).
func setBranchFolder(storeDir, name, folder string, reopen bool) error {
	if _, err := ParseBranch(name); err != nil {
		return err
	}
	if !filepath.IsAbs(folder) || strings.ContainsAny(folder, "\r\n") {
		return fmt.Errorf("the folder must be an absolute path, not %q", folder)
	}
	folder = filepath.Clean(folder)
	for b, f := range BranchFolders(storeDir) {
		if b != name && nests(folder, f) {
			return fmt.Errorf("the folder %s nests with %s, the folder of branch %s: a chat must have one branch", folder, f, b)
		}
	}
	d, err := ensureBranch(storeDir, name, nil, reopen)
	if err != nil {
		return err
	}
	if err := noLink(d, FolderFile); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(d, FolderFile), []byte(folder+"\n"))
}

// BranchForCwd is the branch whose folder holds cwd, or "".
func BranchForCwd(storeDir, cwd string) string {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	best, bestLen := "", -1
	for b, f := range BranchFolders(storeDir) {
		if underAny(cwd, []string{f}) && len(f) > bestLen {
			best, bestLen = b, len(f)
		}
	}
	return best
}

// SessionBranch is the branch of a chat: the marker when it is set, else
// the branch whose folder holds cwd, else "" (the store).
func SessionBranch(storeDir, marker, cwd string) string {
	if m := strings.TrimSpace(marker); m != "" {
		return m
	}
	return BranchForCwd(storeDir, cwd)
}

// ---- the stores tend builds ----

// SubStore is a branch of a store. Rel is how a command names it:
// "branches/payments/".
type SubStore struct {
	Rel string
	Dir string
}

// SubStores lists every branch of the store in dir that holds messages.
func SubStores(dir string) []SubStore {
	var out []SubStore
	for _, b := range ListBranches(dir) {
		bd := filepath.Join(dir, BranchesDir, b)
		if hasMain(bd) {
			out = append(out, SubStore{Rel: BranchesDir + "/" + b + "/", Dir: bd})
		}
	}
	return out
}

func hasMain(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "main"))
	return err == nil && st.IsDir()
}

// tendBranches builds the pending nodes of every branch of the store with
// s. max caps the model calls of this run across the branches, counted
// from run.spent at the start.
func tendBranches(ctx context.Context, storeDir string, s Summarizer, max int, now func() time.Time, run *tendRun) error {
	start := run.spent
	for _, ss := range SubStores(storeDir) {
		left := 0
		if max > 0 {
			if left = max - (run.spent - start); left <= 0 {
				break
			}
		}
		if err := tendDir(ctx, ss.Dir, s, left, now, run); err != nil {
			return err
		}
	}
	return nil
}

// TendBranches builds the pending nodes of every branch of a store with s.
// It returns how many nodes it built and the first error.
func TendBranches(ctx context.Context, storeDir string, s Summarizer, max int, now func() time.Time) (int, error) {
	run := &tendRun{}
	err := tendBranches(ctx, storeDir, s, max, now, run)
	return run.built, err
}

// tendDir builds the pending nodes of the store in d. A store that another
// process has open is left for that process.
func tendDir(ctx context.Context, d string, s Summarizer, max int, now func() time.Time, run *tendRun) error {
	c, err := Open(ctx, Config{Dir: d, Now: now})
	if err == ErrLocked {
		return nil
	}
	if err != nil {
		return err
	}
	defer c.Close()
	return tendCalls(ctx, c, s, max, run)
}

// ---- the scope of a process ----

// Scope is what a process may read: Dir and, for the store, its branches.
// Branch is its branch ("" for the store itself). Worker says the process
// is a short worker of the branch: search and zoom only, no view, and
// nothing logged. Closed says the process may read nothing.
type Scope struct {
	Store  string // the store dir
	Dir    string // the dir the process sees as its top
	Branch string
	Worker bool
	Closed bool
	Why    string // why it is closed, for a command line
	// AsOf, when set, bounds the view and recall to the messages logged
	// wholly before it (asof.go). The zero time is no bound.
	AsOf time.Time
	// Lookup serves zoom and date only (serve --lookup): the steward's live
	// call, whose turn carries the view, opens lines and never searches.
	Lookup bool
	// LookupRecall adds recall to a Lookup server (serve --lookup
	// --lookup-recall): a shape run that measures the steward with recall.
	LookupRecall bool
	// ZoomLog, when set, gets one JSON line per zoom or date call
	// (LookupLogLine): where the call looked, never what it read.
	ZoomLog io.Writer
}

// ScopeOf is the scope of a process with getenv over the store in
// storeDir. No marker is the store. A worker with no branch is closed. A
// branch marker that is bad, a link or not there is closed: the process
// never falls back to the store above it.
func ScopeOf(storeDir string, getenv func(string) string) Scope {
	sc := Scope{Store: storeDir, Dir: storeDir}
	if getenv == nil {
		return sc
	}
	skip := SkipOn(getenv)
	branch := strings.TrimSpace(getenv(BranchVar))
	if branch == "" {
		if skip {
			sc.Closed, sc.Why, sc.Dir = true, ClosedText, ""
		}
		return sc
	}
	sc.Branch, sc.Worker = branch, skip
	d, err := ExistingBranch(storeDir, branch)
	if err != nil {
		sc.Closed, sc.Why, sc.Dir = true, "The memory is closed to this process: its branch "+branch+" cannot be read ("+err.Error()+").", ""
		return sc
	}
	sc.Dir = d
	return sc
}

// Below resolves a branch named from the scope ("" is the scope itself)
// to an existing dir inside it. The store reaches each branch; a branch
// reaches itself only.
func (sc Scope) Below(name string) (string, error) {
	if name == "" {
		return sc.Dir, nil
	}
	if _, err := ParseBranch(name); err != nil {
		return "", err
	}
	if sc.Branch != "" {
		if name == sc.Branch {
			return sc.Dir, nil
		}
		return "", fmt.Errorf("no branch %s in branch %s: a branch holds no branch", name, sc.Branch)
	}
	return ExistingBranch(sc.Dir, name)
}

// Router sends each chat's messages to the branch of its folder. The follow
// service and the hooks of an unmarked chat use it over the store they
// hold open; a branch chat is never routed again.
type Router struct {
	root    *Chat
	folders map[string]string
	open    map[string]*Chat
	// Wait is how long it waits for another writer of a branch.
	Wait time.Duration
}

// NewRouter is the router of the store c holds. For a chat that is a
// branch, it routes nothing.
func NewRouter(c *Chat) *Router {
	r := &Router{root: c, open: map[string]*Chat{}, Wait: 3 * time.Second}
	if c != nil && !IsBranch(c.cfg.Dir) {
		r.folders = BranchFolders(c.cfg.Dir)
	}
	return r
}

// Target is the branch whose folder holds cwd, or "" (the store).
func (r *Router) Target(cwd string) string {
	if r == nil || len(r.folders) == 0 || cwd == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	best, bestLen := "", -1
	for b, f := range r.folders {
		if underAny(cwd, []string{f}) && len(f) > bestLen {
			best, bestLen = b, len(f)
		}
	}
	return best
}

// Chat is the chat that takes the messages of branch: the root for "", else
// the branch, made when missing and opened for writing once per router.
func (r *Router) Chat(ctx context.Context, branch string) (*Chat, error) {
	if branch == "" {
		return r.root, nil
	}
	if c := r.open[branch]; c != nil {
		return c, nil
	}
	d, err := EnsureBranch(r.root.cfg.Dir, branch, r.root.cfg.Now)
	if err != nil {
		return nil, err
	}
	c, err := OpenWait(ctx, Config{Dir: d, Now: r.root.cfg.Now}, r.Wait)
	if err != nil {
		return nil, err
	}
	r.open[branch] = c
	return c, nil
}

// Close lets go of every branch the router opened.
func (r *Router) Close() {
	if r == nil {
		return
	}
	for k, c := range r.open {
		_ = c.Close()
		delete(r.open, k)
	}
}

// ---- reading branches ----

// BranchLineBytes caps the text of one branch line in a view.
const BranchLineBytes = 200

// BranchLinesHead starts the branch lines of a view.
const BranchLinesHead = "Branches below (the newest summary of each live branch; recall searches them, zoom with branch reads them):\n"

// BranchLines is the part of a view that names the live branches of the
// store in dir, one line each: the label and the summary of its newest
// root node (the newest message, clipped, while that node waits for a
// model). "" when no branch is open. A closed branch is left out; recall
// still finds it.
func BranchLines(dir string) string {
	var b strings.Builder
	for _, name := range ListBranches(dir) {
		d := filepath.Join(dir, BranchesDir, name)
		bi, err := ReadBranch(d)
		if err != nil || bi.State != BranchOpen {
			continue
		}
		if b.Len() == 0 {
			b.WriteString(BranchLinesHead)
		}
		fmt.Fprintf(&b, "- %s: %s\n", name, branchNewest(d))
	}
	return b.String()
}

// branchNewest is the one line a view gives a branch.
func branchNewest(dir string) string {
	if !hasMain(dir) {
		return "(no message yet)"
	}
	c, err := OpenReadOnly(dir)
	if err != nil || c.Count() == 0 {
		return "(no message yet)"
	}
	roots := c.Roots()
	if n, ok := c.nodes[roots[len(roots)-1]]; ok {
		return clip(flat(n.Shown()), BranchLineBytes)
	}
	m, err := c.Message(c.Count() - 1)
	if err != nil {
		return "(no message yet)"
	}
	return clip(flat(m.Text), BranchLineBytes)
}

// BranchRow is one line of `daisugi pando branches`.
type BranchRow struct {
	Path     string `json:"path"`
	State    string `json:"state"`
	Messages int64  `json:"messages"`
	Folder   string `json:"folder"`
	Newest   string `json:"newest"`
}

// BranchRows lists every branch of the store in dir.
func BranchRows(dir string) []BranchRow {
	var out []BranchRow
	for _, p := range ListBranches(dir) {
		d := filepath.Join(dir, BranchesDir, p)
		bi, _ := ReadBranch(d)
		row := BranchRow{Path: p, State: bi.State, Folder: BranchFolder(dir, p), Newest: branchNewest(d)}
		if hasMain(d) {
			if c, err := OpenReadOnly(d); err == nil {
				row.Messages = c.Count()
			}
		}
		out = append(out, row)
	}
	return out
}

func cliBranches(env CLIEnv, dir string, f cliFlags) int {
	rows := BranchRows(dir)
	if f.asJSON {
		if rows == nil {
			rows = []BranchRow{}
		}
		return printJSON(env, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(env.Out, "no branch")
		return 0
	}
	for _, r := range rows {
		folder := r.Folder
		if folder == "" {
			folder = "-"
		}
		fmt.Fprintf(env.Out, "%s\t%s\t%d\t%s\t%s\n", r.Path, r.State, r.Messages, folder, r.Newest)
	}
	return 0
}

// cliBranch is `branch NAME [--folder DIR]`: make or reopen a branch and
// set its folder.
func cliBranch(env CLIEnv, dir string, f cliFlags, name string) int {
	if _, err := ParseBranch(name); err != nil {
		return usageErr(env, "%v", err)
	}
	if f.folder != "" && !filepath.IsAbs(f.folder) {
		return usageErr(env, "--folder needs an absolute path, not %q", f.folder)
	}
	if f.folder == "" {
		if _, err := ReopenBranch(dir, name, env.Now); err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		fmt.Fprintf(env.Out, "branch: %s\n", name)
		return 0
	}
	if err := SetBranchFolder(dir, name, f.folder); err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	fmt.Fprintf(env.Out, "branch: %s\tfolder: %s\n", name, filepath.Clean(f.folder))
	return 0
}

// RunBranchHook is RunHook for a chat of a branch: one whose process
// carries the branch marker, or whose working dir is in the branch's
// folder. SessionStart prints the branch's view. The logging events write
// the transcript into the branch. A bad name gives nothing; nothing ever
// goes to the store above.
func RunBranchHook(ctx context.Context, storeDir, branch string, ev HookEvent, skip []string, now func() time.Time) (out string) {
	if _, err := BranchDir(storeDir, branch); err != nil {
		return ""
	}
	switch ev.Event {
	case "SessionStart":
		d, err := ExistingBranch(storeDir, branch)
		if err != nil {
			return ""
		}
		return RunHook(ctx, d, ev, skip, now)
	case "UserPromptSubmit", "Stop", "SessionEnd", "PreCompact", TurnEvent:
		if ev.TranscriptPath == "" && (ev.Event != TurnEvent || len(ev.Messages) == 0) {
			return ""
		}
		d, err := EnsureBranch(storeDir, branch, now)
		if err != nil {
			return ""
		}
		return RunHook(ctx, d, ev, skip, now)
	}
	return ""
}

// BranchEnviron is environ with BranchVar set to name; "" takes it out.
// coppice uses it for the lead panes it starts.
func BranchEnviron(environ []string, name string) []string {
	return pandoskip.WithBranch(environ, name)
}

// Dir is the dir of the store c holds.
func (c *Chat) Dir() string { return c.cfg.Dir }
