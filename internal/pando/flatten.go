package pando

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The one-time move from the old shape to flat branches.
// The old shape had branches inside branches (<store>/branches/payments/
// branches/ui/), worker transcripts in children/ at any level, and a
// session map, branch.sessions. Flatten moves a nested branch whole to the
// top as one label (payments/ui becomes payments.ui): nothing in it is
// renumbered or written again. children/ and the session maps go aside to
// <store>/attic-<date>/, never deleted. A branch's folder comes from its
// dir routes in the old map when they name exactly one folder.

// flatMove is one nested branch to move.
type flatMove struct {
	oldPath string // the old branch path, payments/ui
	oldRel  string // where it was, from the store
	cur     string // where it is when its turn comes (its parent moved first)
	name    string // its new label, payments.ui
}

// flatPlan is what flatten will do to one store.
type flatPlan struct {
	store  string
	moves  []flatMove
	aside  []string            // paths from the store to put in the attic
	stores []string            // every dir that holds a log: the store and each branch, for the locks
	before [][2]string         // old branch path ("" for the store) and its dir
	routes map[string][]string // new label -> the distinct dirs its old dir routes named
}

// oldBranchDirs names the branch dirs right under d/branches in the old
// shape: a real dir with a good label that holds branch.json or a log.
func oldBranchDirs(d string) []string {
	if noLink(d, BranchesDir) != nil {
		return nil
	}
	ents, err := os.ReadDir(filepath.Join(d, BranchesDir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		bd := filepath.Join(d, BranchesDir, e.Name())
		if !e.IsDir() || !ValidLabel(e.Name()) || noLink(d, BranchesDir, e.Name()) != nil {
			continue
		}
		if IsBranch(bd) || hasMain(bd) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// planFlatten reads the store and plans the move. It writes nothing. It
// refuses a new label that is taken or not a good label.
func planFlatten(store string) (*flatPlan, error) {
	p := &flatPlan{store: store, routes: map[string][]string{}}
	p.stores = append(p.stores, store)
	p.before = append(p.before, [2]string{"", store})
	for _, f := range []string{ChildrenDir, RouteFile, SkipListName} {
		if _, err := os.Lstat(filepath.Join(store, f)); err == nil {
			p.aside = append(p.aside, f)
		}
	}
	top := map[string]bool{}
	for _, b := range oldBranchDirs(store) {
		top[b] = true
	}
	taken := map[string]string{}
	var walk func(dir, rel, oldPath, name, cur string, depth int) error
	walk = func(dir, rel, oldPath, name, cur string, depth int) error {
		p.stores = append(p.stores, dir)
		p.before = append(p.before, [2]string{oldPath, dir})
		for _, f := range []string{ChildrenDir, RouteFile} {
			if _, err := os.Lstat(filepath.Join(dir, f)); err == nil {
				p.aside = append(p.aside, rel+"/"+f)
			}
		}
		if depth > 16 {
			return fmt.Errorf("branch %s is nested too deep to flatten", oldPath)
		}
		for _, sub := range oldBranchDirs(dir) {
			subPath, subName := oldPath+"/"+sub, name+"."+sub
			if !ValidLabel(subName) {
				return fmt.Errorf("branch %s cannot become %q: a label is at most 64 letters, digits, dots, dashes and underscores", subPath, subName)
			}
			if top[subName] {
				return fmt.Errorf("branch %s cannot become %s: a branch of that name is there already", subPath, subName)
			}
			if prev, ok := taken[subName]; ok {
				return fmt.Errorf("branches %s and %s would both become %s", prev, subPath, subName)
			}
			taken[subName] = subPath
			subRel := rel + "/" + BranchesDir + "/" + sub
			p.moves = append(p.moves, flatMove{oldPath: subPath, oldRel: subRel,
				cur: filepath.Join(cur, BranchesDir, sub), name: subName})
			if err := walk(filepath.Join(dir, BranchesDir, sub), subRel, subPath, subName,
				filepath.Join(store, BranchesDir, subName), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	for _, b := range oldBranchDirs(store) {
		d := filepath.Join(store, BranchesDir, b)
		if err := walk(d, BranchesDir+"/"+b, b, b, d, 1); err != nil {
			return nil, err
		}
	}
	p.routes = oldDirRoutes(store)
	return p, nil
}

// oldDirRoutes reads the dir routes of the old session map: for each
// branch (by its new label), the distinct absolute dirs that route to it.
func oldDirRoutes(store string) map[string][]string {
	out := map[string][]string{}
	if noLink(store, RouteFile) != nil {
		return out
	}
	f, err := os.Open(filepath.Join(store, RouteFile))
	if err != nil {
		return out
	}
	defer f.Close()
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		id, br, ok := strings.Cut(sc.Text(), "\t")
		id, br = strings.TrimSpace(id), strings.TrimSpace(br)
		d, isDir := strings.CutPrefix(id, "dir:")
		if !ok || !isDir || br == "" || br == "-" || !filepath.IsAbs(d) {
			continue
		}
		name := strings.ReplaceAll(br, "/", ".")
		d = filepath.Clean(d)
		if seen[name+"\t"+d] {
			continue
		}
		seen[name+"\t"+d] = true
		out[name] = append(out[name], d)
	}
	return out
}

// RouteFile and SkipListName name the old session maps flatten puts aside;
// ChildrenDir names the old worker transcripts.
const (
	RouteFile   = "branch.sessions"
	ChildrenDir = "children"
)

// countOf is the number of messages in the log in dir; 0 with no log.
func countOf(dir string) (int64, error) {
	if !hasMain(dir) {
		return 0, nil
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		return 0, err
	}
	return c.Count(), nil
}

// lockAll takes the write lock of every dir, waiting up to LockWait for
// each. It returns the release, or an error naming the first busy dir.
func lockAll(dirs []string) (func(), error) {
	var held []*os.File
	let := func() {
		for _, f := range held {
			f.Close()
		}
	}
	for _, d := range dirs {
		deadline := time.Now().Add(LockWait)
		for {
			f, err := lockDir(filepath.Join(d, "lock"))
			if err == nil {
				held = append(held, f)
				break
			}
			if !errors.Is(err, ErrLocked) {
				let()
				return nil, err
			}
			if !time.Now().Before(deadline) {
				let()
				return nil, fmt.Errorf("busy: a writer holds %s; nothing was changed. Stop the follow service and the lead panes, then run flatten again", d)
			}
			time.Sleep(lockPoll)
		}
	}
	return let, nil
}

// chooseFolders picks each branch's folder from its old dir routes: the one
// dir when there is exactly one, and it nests with no other branch's
// folder. It returns the folders to set and, for every branch left
// without one, why.
func chooseFolders(store string, names []string, routes map[string][]string) (set map[string]string, unset [][2]string) {
	set = map[string]string{}
	have := BranchFolders(store)
	for _, n := range names {
		if _, ok := have[n]; ok {
			continue
		}
		switch ds := routes[n]; len(ds) {
		case 0:
			unset = append(unset, [2]string{n, "no dir route"})
		case 1:
			set[n] = ds[0]
		default:
			unset = append(unset, [2]string{n, fmt.Sprintf("%d dir routes", len(ds))})
		}
	}
	// A folder that nests with another is a choice for the owner.
	var bad []string
	for n, d := range set {
		for m, e := range set {
			if m != n && nests(d, e) {
				bad = append(bad, n)
				break
			}
		}
		for m, e := range have {
			if m != n && nests(d, e) {
				bad = append(bad, n)
				break
			}
		}
	}
	for _, n := range bad {
		if _, ok := set[n]; ok {
			delete(set, n)
			unset = append(unset, [2]string{n, "its dir route nests with another branch's folder"})
		}
	}
	sort.Slice(unset, func(i, j int) bool { return unset[i][0] < unset[j][0] })
	return set, unset
}

func cliFlatten(env CLIEnv, store string, f cliFlags) int {
	if st, err := os.Stat(store); err != nil || !st.IsDir() {
		fmt.Fprintf(env.Err, "no store %s at %s\n", f.store, store)
		return 1
	}
	p, err := planFlatten(store)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		fmt.Fprintln(env.Err, "nothing was changed")
		return 1
	}
	fmt.Fprintf(env.Out, "store: %s\n", store)
	if !f.dry {
		let, err := lockAll(p.stores)
		if err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
		defer let()
	}
	// The counts before, by old path.
	want := map[string]int64{}
	fmt.Fprintln(env.Out, "before:")
	for _, b := range p.before {
		n, err := countOf(b[1])
		if err != nil {
			fmt.Fprintln(env.Err, err)
			fmt.Fprintln(env.Err, "nothing was changed")
			return 1
		}
		label := b[0]
		if label == "" {
			label = "(store)"
		}
		fmt.Fprintf(env.Out, "  %s\t%d\n", label, n)
		want[strings.ReplaceAll(b[0], "/", ".")] = n
	}
	would := ""
	if f.dry {
		would = "would "
	}
	if len(p.moves) == 0 && len(p.aside) == 0 {
		fmt.Fprintln(env.Out, "nothing to move")
	}
	attic := freeName(filepath.Join(store, "attic-"+env.Now().UTC().Format("2006-01-02")))
	for _, a := range p.aside {
		fmt.Fprintf(env.Out, "%sput aside: %s -> %s/%s\n", would, a, filepath.Base(attic), a)
	}
	for _, m := range p.moves {
		fmt.Fprintf(env.Out, "%smove: %s -> %s/%s\n", would, m.oldRel, BranchesDir, m.name)
	}
	var names []string
	for k := range want {
		if k != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	set, unset := chooseFolders(store, names, p.routes)
	var setNames []string
	for n := range set {
		setNames = append(setNames, n)
	}
	sort.Strings(setNames)
	for _, n := range setNames {
		fmt.Fprintf(env.Out, "%sset folder: %s %s\n", would, n, set[n])
	}
	for _, u := range unset {
		fmt.Fprintf(env.Out, "folder unset: %s (%s); set it with: daisugi pando branch %s --folder DIR\n", u[0], u[1], u[0])
	}
	if f.dry {
		fmt.Fprintln(env.Out, "nothing was changed")
		return 0
	}
	fail := func(err error) int {
		fmt.Fprintln(env.Err, err)
		fmt.Fprintln(env.Err, "flatten stopped part way: the lines above say what moved. Nothing was deleted.")
		return 1
	}
	for _, a := range p.aside {
		to := filepath.Join(attic, filepath.FromSlash(a))
		if err := os.MkdirAll(filepath.Dir(to), dirMode); err != nil {
			return fail(err)
		}
		if err := os.Rename(filepath.Join(store, filepath.FromSlash(a)), to); err != nil {
			return fail(err)
		}
	}
	for _, m := range p.moves {
		if err := os.Rename(m.cur, filepath.Join(store, BranchesDir, m.name)); err != nil {
			return fail(err)
		}
		// The parent's branches dir is empty once its last branch moved.
		_ = os.Remove(filepath.Dir(m.cur))
	}
	for _, n := range setNames {
		if err := setBranchFolder(store, n, set[n], false); err != nil {
			return fail(err)
		}
	}
	if err := syncDir(store); err != nil {
		return fail(err)
	}
	fmt.Fprintln(env.Out, "after:")
	ok := true
	got := map[string]bool{"": true}
	n, err := countOf(store)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Out, "  (store)\t%d\n", n)
	ok = ok && n == want[""]
	for _, b := range ListBranches(store) {
		n, err := countOf(filepath.Join(store, BranchesDir, b))
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(env.Out, "  %s\t%d\n", b, n)
		w, known := want[b]
		ok = ok && known && n == w
		got[b] = true
	}
	for k := range want {
		ok = ok && got[k]
	}
	if !ok {
		fmt.Fprintln(env.Err, "the counts before and after differ: read the lines above, and the attic. Nothing was deleted.")
		return 1
	}
	fmt.Fprintln(env.Out, "counts match")
	return 0
}
