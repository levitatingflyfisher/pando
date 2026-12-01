package pando

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Move takes whole chats out of one store into another (`daisugi pando
// move`). It is for chats that are not the owner's and reached a store by
// mistake, such as a benchmark run through a harness the follow service
// reads. Nothing is deleted:
//
//   - The selected messages are appended to the target store first, in
//     order, with their kind, text, date, act and source. A message the
//     target holds already is not copied again, so a run that stopped can
//     run again.
//   - The source store gets a new log without them. Message ids must run
//     0, 1, 2 ... with no gap, so every kept message after the first moved
//     one gets a new id; its line is otherwise the same bytes.
//   - A built node stays when every message under it is kept and its first
//     message lands on a node boundary again; it is written at its new id
//     with the same line and header. Any other node is built again: it is
//     pending after the move.
//   - The old main/, tree/ and view.json go to <store>/attic-DATE-move/.
//     The view is rebuilt from the tree when the store opens, and a main
//     file that had a tail index gets a new one.
//   - The moved chats go on the skip list, so the follow service, the hooks
//     and an import never log them again.
//
// It holds the store's lock from the first read to the last write. A
// follower or a tend lets the lock go between writes, so the command line
// also refuses while one of them runs on the store (pandoWriters).

// MoveOpts says what to move.
type MoveOpts struct {
	// From and To are the store dirs; FromName and ToName their names.
	From, To         string
	FromName, ToName string
	// Chat matches the chat id of a message: * stands for any run of
	// characters, ? for one. "agy:*" is every Antigravity chat.
	Chat string
	// FirstUser, when set, keeps only chats whose first user message starts
	// with one of these words (after its speaker tag, "agy user: ").
	FirstUser []string
	// Dry counts and writes nothing.
	Dry bool
	Now func() time.Time
}

// MoveReport is what a move did, or would do. It holds counts and dates
// only, never chat text.
type MoveReport struct {
	Messages int64 // in the source store before the move
	Chats    int   // chats selected
	Moved    int64 // messages in them
	ByDay    map[string]int64
	ByKind   map[string]int64

	Nodes          int // built nodes in the source store
	NodesKept      int // kept at their new id
	NodesOverMoved int // over a moved message: built again
	NodesShifted   int // over kept messages that no longer line up: built again

	Copied  int64 // appended to the target
	Already int64 // the target held them already
	Attic   string
	After   int64 // messages in the source store after the move
	Pending int   // nodes to build in the source store after the move
	ChatIDs []string
}

// movePlan is a MoveReport with what the write needs.
type movePlan struct {
	rep    MoveReport
	raws   [][]byte  // each message's log line, by id
	msgs   []Message // each message, by id
	moved  []bool
	newID  []int64 // the id a kept message gets; -1 when moved
	keepAt map[NodeID]NodeID
}

// chatGlob turns a --chat pattern into a match: * any run, ? one character.
func chatGlob(pattern string) (*regexp.Regexp, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, errors.New("--chat needs a pattern, such as agy:*")
	}
	var b strings.Builder
	b.WriteString("^")
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// firstWords is a message's text after its speaker tag, "agy user: ", and
// leading white space. A text with no tag is itself.
func firstWords(text string) string {
	if i := strings.Index(text, ": "); i > 0 && i <= 96 && !strings.ContainsAny(text[:i], "\n") {
		return strings.TrimLeft(text[i+2:], " \t\r\n")
	}
	return strings.TrimLeft(text, " \t\r\n")
}

func startsWithAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// idLine matches the start of a log line: its id.
var idLine = regexp.MustCompile(`^\{"i":([0-9]+),`)

// plan reads every message of c and works out the move. It writes nothing.
func (c *Chat) movePlan(o MoveOpts) (*movePlan, error) {
	glob, err := chatGlob(o.Chat)
	if err != nil {
		return nil, err
	}
	n := len(c.msgs)
	p := &movePlan{raws: make([][]byte, n), msgs: make([]Message, n), moved: make([]bool, n),
		newID: make([]int64, n), keepAt: map[NodeID]NodeID{}}
	p.rep.Messages = int64(n)
	p.rep.ByDay, p.rep.ByKind = map[string]int64{}, map[string]int64{}
	files := map[string][]byte{}
	for i, ref := range c.msgs {
		data, ok := files[ref.file]
		if !ok {
			if data, err = readFile(ref.file); err != nil {
				return nil, err
			}
			files[ref.file] = data
		}
		if ref.off < 0 || ref.off+int64(ref.n) > int64(len(data)) {
			return nil, fmt.Errorf("pando: message %d is past the end of %s", i, ref.file)
		}
		raw := data[ref.off : ref.off+int64(ref.n)]
		m := idLine.FindSubmatch(raw)
		if m == nil || string(m[1]) != strconv.Itoa(i) {
			return nil, fmt.Errorf("pando: the log line of message %d does not start with its id; nothing was changed", i)
		}
		if err := json.Unmarshal(raw, &p.msgs[i]); err != nil {
			return nil, fmt.Errorf("pando: message %d: %w", i, err)
		}
		p.raws[i] = raw
	}
	// A chat is chosen by its id and its first user message.
	first := map[string]string{}
	seen := map[string]bool{}
	var order []string
	for _, m := range p.msgs {
		if m.Chat == "" || !glob.MatchString(m.Chat) {
			continue
		}
		if !seen[m.Chat] {
			seen[m.Chat] = true
			order = append(order, m.Chat)
		}
		if _, ok := first[m.Chat]; !ok && normKind(m.Kind) == KindUser {
			first[m.Chat] = m.Text
		}
	}
	chosen := map[string]bool{}
	for _, ch := range order {
		if len(o.FirstUser) > 0 {
			t, ok := first[ch]
			if !ok || !(startsWithAny(firstWords(t), o.FirstUser) || startsWithAny(t, o.FirstUser)) {
				continue
			}
		}
		chosen[ch] = true
		p.rep.ChatIDs = append(p.rep.ChatIDs, ch)
	}
	p.rep.Chats = len(chosen)
	var next int64
	movedBefore := make([]int64, n+1)
	for i, m := range p.msgs {
		movedBefore[i+1] = movedBefore[i]
		if chosen[m.Chat] {
			p.moved[i] = true
			p.newID[i] = -1
			movedBefore[i+1]++
			p.rep.Moved++
			day := m.Date
			if len(day) >= 10 {
				day = day[:10]
			}
			p.rep.ByDay[day]++
			p.rep.ByKind[normKind(m.Kind)]++
			continue
		}
		p.newID[i] = next
		next++
	}
	p.rep.After = next
	// The nodes: kept when no moved message is under them and their first
	// message lands on a boundary of their size again.
	for id := range c.nodes {
		p.rep.Nodes++
		f, l := id.First(), id.Last()
		if l >= int64(n) {
			continue
		}
		if movedBefore[l+1]-movedBefore[f] > 0 {
			p.rep.NodesOverMoved++
			continue
		}
		nf := p.newID[f]
		if nf%id.Count() != 0 {
			p.rep.NodesShifted++
			continue
		}
		p.keepAt[id] = NodeID{L: id.L, I: nf >> id.L}
		p.rep.NodesKept++
	}
	return p, nil
}

// moveKey names a message for the target's "held already" check: its kind,
// date, act, source and a hash of its text.
func moveKey(m Message) string {
	sum := sha256.Sum256([]byte(m.Text))
	return strings.Join([]string{normKind(m.Kind), m.Date, m.Act, m.Src, m.Chat, m.Who, string(sum[:])}, "\x00")
}

// PlanMove counts what a move would do. It takes no lock and writes nothing.
func PlanMove(o MoveOpts) (*MoveReport, error) {
	c, err := OpenReadOnly(o.From)
	if err != nil {
		return nil, err
	}
	p, err := c.movePlan(o)
	if err != nil {
		return nil, err
	}
	return &p.rep, nil
}

// ErrMoveBusy is a move refused because a writer has the store.
var ErrMoveBusy = errors.New("busy: another process holds the store's lock; stop the follow service and the drain first. Nothing was changed")

// Move moves the chats o selects. See the comment at the top of the file.
func Move(ctx context.Context, o MoveOpts) (*MoveReport, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Dry {
		return PlanMove(o)
	}
	src, err := Open(ctx, Config{Dir: o.From, Now: o.Now})
	if errors.Is(err, ErrLocked) {
		return nil, ErrMoveBusy
	}
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if n := src.Notice(); n != "" {
		return nil, fmt.Errorf("pando: the store was repaired as it opened (%s); run the move again", n)
	}
	end, err := src.beginCtx(ctx, 0)
	if errors.Is(err, ErrLocked) {
		return nil, ErrMoveBusy
	}
	if err != nil {
		return nil, err
	}
	held := true
	defer func() {
		if held {
			end()
		}
	}()
	p, err := src.movePlan(o)
	if err != nil {
		return nil, err
	}
	rep := &p.rep
	if rep.Chats == 0 {
		return rep, nil
	}

	// 1. The target first: a stop after this leaves the source whole, and
	// a run again copies nothing twice.
	if err := copyMoved(ctx, o, p); err != nil {
		return rep, fmt.Errorf("pando: copy to %s: %w; the source store is unchanged", o.ToName, err)
	}

	// 2. The new log and tree, beside the old ones.
	tmp := freeName(filepath.Join(o.From, "move-"+o.Now().UTC().Format("20060102T150405Z")+".tmp"))
	if err := src.writeMoved(tmp, p); err != nil {
		os.RemoveAll(tmp) // only what this run wrote; the store is untouched
		return rep, fmt.Errorf("pando: %w; the source store is unchanged", err)
	}

	// 3. The swap: the old files to the attic, the new ones in place.
	attic := freeName(filepath.Join(o.From, "attic-"+o.Now().UTC().Format("2006-01-02")+"-move"))
	if err := ensureDir(attic); err != nil {
		return rep, err
	}
	rep.Attic = attic
	steps := [][2]string{
		{filepath.Join(o.From, "main"), filepath.Join(attic, "main")},
		{filepath.Join(o.From, "tree"), filepath.Join(attic, "tree")},
		{filepath.Join(o.From, "view.json"), filepath.Join(attic, "view.json")},
		{filepath.Join(tmp, "main"), filepath.Join(o.From, "main")},
		{filepath.Join(tmp, "tree"), filepath.Join(o.From, "tree")},
	}
	for _, s := range steps {
		if _, err := os.Lstat(s[0]); errors.Is(err, os.ErrNotExist) && filepath.Base(s[0]) == "view.json" {
			continue
		}
		if err := os.Rename(s[0], s[1]); err != nil {
			return rep, fmt.Errorf("pando: the move stopped part way (%v): the old files are in %s and the new ones in %s; nothing was deleted", err, attic, tmp)
		}
	}
	_ = os.Remove(tmp)
	for _, d := range []string{attic, o.From} {
		if err := syncDir(d); err != nil {
			return rep, err
		}
	}
	held = false
	end()
	src.Close()

	// 4. Open the store again: the view is rebuilt from the tree, and the
	// nodes that went are pending.
	again, err := Open(ctx, Config{Dir: o.From, Now: o.Now})
	if err != nil {
		return rep, fmt.Errorf("pando: the move is done, but the store did not open again: %w", err)
	}
	rep.After, rep.Pending = again.Count(), again.Pending()
	again.Close()

	// 5. The skip list, so nothing logs these chats into the store again.
	if err := AppendSkip(SkipListPath(o.From), rep.ChatIDs...); err != nil {
		return rep, fmt.Errorf("pando: the move is done, but the skip list was not written: %w", err)
	}
	return rep, nil
}

// copyMoved appends the moved messages to the target store, in order, each
// one once.
func copyMoved(ctx context.Context, o MoveOpts, p *movePlan) error {
	dst, err := Open(ctx, Config{Dir: o.To, Now: o.Now})
	if err != nil {
		return err
	}
	defer dst.Close()
	have := map[string]int{}
	for i := int64(0); i < dst.Count(); i++ {
		m, err := dst.Message(i)
		if err != nil {
			return err
		}
		have[moveKey(m)]++
	}
	for i, m := range p.msgs {
		if !p.moved[i] {
			continue
		}
		if k := moveKey(m); have[k] > 0 {
			have[k]--
			p.rep.Already++
			continue
		}
		at, err := time.Parse(DateLayout, m.Date)
		if err != nil {
			return fmt.Errorf("message %d has a bad date", i)
		}
		if _, err := dst.appendMeta(ctx, normKind(m.Kind), m.Text, at, m.Act, 0,
			Meta{Src: m.Src, Chat: m.Chat, Who: m.Who, Line: m.Line}); err != nil {
			return err
		}
		p.rep.Copied++
	}
	return nil
}

// writeMoved writes the new main/ and tree/ under tmp: the kept messages
// with their new ids, and the kept nodes at their new ids, each in the day
// file it was in, in the order it was written.
func (c *Chat) writeMoved(tmp string, p *movePlan) error {
	for _, d := range []string{filepath.Join(tmp, "main"), filepath.Join(tmp, "tree")} {
		if err := ensureDir(d); err != nil {
			return err
		}
	}
	main := map[string]*bytes.Buffer{}
	var names []string
	for i, ref := range c.msgs {
		if p.moved[i] {
			continue
		}
		name := filepath.Base(ref.file)
		b, ok := main[name]
		if !ok {
			b = &bytes.Buffer{}
			main[name] = b
			names = append(names, name)
		}
		raw := p.raws[i]
		loc := idLine.FindSubmatchIndex(raw)
		b.Write(raw[:loc[2]])
		b.WriteString(strconv.FormatInt(p.newID[i], 10))
		b.Write(raw[loc[3]:])
		b.WriteByte('\n')
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(tmp, "main", name)
		if err := writeNew(path, main[name].Bytes()); err != nil {
			return err
		}
		if _, err := os.Stat(SegIndexPath(filepath.Join(c.mainDir(), name))); err == nil {
			if _, err := BuildSegIndex(path); err != nil {
				return err
			}
		}
	}
	// The tree: the last line of each kept node, where it was.
	files, err := dayFiles(c.treeDir())
	if err != nil {
		return err
	}
	type pos struct{ file, line int }
	last := map[NodeID]pos{}
	lines := make([][][]byte, len(files))
	for fi, f := range files {
		data, err := readFile(filepath.Join(c.treeDir(), f))
		if err != nil {
			return err
		}
		data = data[:bytes.LastIndexByte(data, '\n')+1]
		for li, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
			lines[fi] = append(lines[fi], line)
			if n, ok := parseNode(line); ok {
				if _, live := c.nodes[n.ID()]; live {
					last[n.ID()] = pos{fi, li}
				}
			}
		}
	}
	for fi, f := range files {
		var b bytes.Buffer
		for li, line := range lines[fi] {
			n, ok := parseNode(line)
			if !ok {
				continue
			}
			id := n.ID()
			to, keep := p.keepAt[id]
			if !keep || last[id] != (pos{fi, li}) {
				continue
			}
			cur := c.nodes[id]
			out, err := encodeLine(Node{L: to.L, I: to.I, Text: cur.Text, Size: cur.Size, H: cur.H})
			if err != nil {
				return err
			}
			b.Write(out)
		}
		if b.Len() == 0 {
			continue
		}
		if err := writeNew(filepath.Join(tmp, "tree", f), b.Bytes()); err != nil {
			return err
		}
	}
	for _, d := range []string{filepath.Join(tmp, "main"), filepath.Join(tmp, "tree"), tmp} {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// printMove writes a report: counts and dates, never text.
func printMove(env CLIEnv, o MoveOpts, r *MoveReport) {
	fmt.Fprintf(env.Out, "from: %s (%d messages)\n", o.FromName, r.Messages)
	fmt.Fprintf(env.Out, "to: %s\n", o.ToName)
	fmt.Fprintf(env.Out, "chats: %d\n", r.Chats)
	fmt.Fprintf(env.Out, "messages: %d\n", r.Moved)
	if r.Chats == 0 {
		return
	}
	fmt.Fprintln(env.Out, "by day (UTC):")
	var days []string
	for d := range r.ByDay {
		days = append(days, d)
	}
	sort.Strings(days)
	for _, d := range days {
		fmt.Fprintf(env.Out, "  %s\t%d\n", d, r.ByDay[d])
	}
	fmt.Fprintln(env.Out, "by role:")
	var kinds []string
	for k := range r.ByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		fmt.Fprintf(env.Out, "  %s\t%d\n", k, r.ByKind[k])
	}
	fmt.Fprintf(env.Out, "kept: %d messages\n", r.Messages-r.Moved)
	fmt.Fprintf(env.Out, "nodes: %d built; kept %d, over a moved message %d, out of line after the shift %d\n",
		r.Nodes, r.NodesKept, r.NodesOverMoved, r.NodesShifted)
}

// cliMove is `daisugi pando move`.
func cliMove(env CLIEnv, data string, f cliFlags) int {
	if strings.TrimSpace(f.chat) == "" {
		return usageErr(env, "move needs --chat PATTERN: a chat id, where * matches any run of characters (agy:*)")
	}
	if f.to == "" {
		return usageErr(env, "move needs --to STORE")
	}
	from := f.store
	if f.from != "" {
		from = f.from
	}
	if f.to == DefaultStore {
		return usageErr(env, "move goes never into work: work is the owner's own store")
	}
	if from == f.to {
		return usageErr(env, "--from and --to must differ")
	}
	fromDir, err := StoreDir(data, from)
	if err != nil {
		return usageErr(env, "%v", err)
	}
	toDir, err := StoreDir(data, f.to)
	if err != nil {
		return usageErr(env, "%v", err)
	}
	if st, err := os.Stat(fromDir); err != nil || !st.IsDir() {
		fmt.Fprintf(env.Err, "no store %s at %s\n", from, fromDir)
		return 1
	}
	o := MoveOpts{From: fromDir, To: toDir, FromName: from, ToName: f.to, Chat: f.chat,
		FirstUser: f.firstUser, Dry: f.dry, Now: env.Now}
	if !f.dry {
		if ws := pandoWriters(data, from); len(ws) > 0 {
			fmt.Fprintf(env.Err, "busy: a writer runs on store %s: %s. Stop it first (the follow service, the drain, the night's tend). Nothing was changed.\n",
				from, strings.Join(ws, "; "))
			return 1
		}
	}
	r, err := Move(context.Background(), o)
	if r != nil {
		printMove(env, o, r)
	}
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	if f.dry || r.Chats == 0 {
		fmt.Fprintln(env.Out, "nothing was changed")
		return 0
	}
	fmt.Fprintf(env.Out, "copied to %s: %d (already in %s: %d)\n", o.ToName, r.Copied, o.ToName, r.Already)
	fmt.Fprintf(env.Out, "attic: %s\n", r.Attic)
	fmt.Fprintf(env.Out, "moved: %d chats, %d messages\n", r.Chats, r.Moved)
	fmt.Fprintf(env.Out, "%s now: %d messages\n", o.FromName, r.After)
	fmt.Fprintf(env.Out, "skip list: %d chats added\n", len(r.ChatIDs))
	fmt.Fprintf(env.Out, "pending now: %d\n", r.Pending)
	return 0
}
