package pando

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The words of the fixture's benchmark chats. They must never reach the
// output of move.
const (
	benchAsk   = "You are answering items on a written knowledge assessment. Pick one."
	benchJudge = "You are an expert evaluator scoring another AI's written response."
)

// moveFixture is a work store with the owner's chats and two kinds of
// benchmark chats interleaved over two days, every node built. Some owner
// messages are long, so their leaves are model lines.
func moveFixture(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	store = filepath.Join(data, "pando", "work")
	clk := newClock()
	c := openT(t, store, &fakeSummarizer{}, clk, nil)
	at := time.Date(2026, 11, 23, 22, 0, 0, 0, time.UTC)
	n := 0
	add := func(kind, chat, tag, text string) {
		t.Helper()
		n++
		at = at.Add(17 * time.Minute)
		if _, err := c.AppendLive(ctx, Live{Kind: kind, Text: tag + ": " + text, At: at,
			Act: fmt.Sprintf("%s:%d", chat, n), Meta: Meta{Src: "x", Chat: chat, Tag: tag}}); err != nil {
			t.Fatal(err)
		}
	}
	add(KindUser, "own-1", "claude-code user", "we chose sqlite for the reader. "+strings.Repeat("pad ", 75))
	add(KindSteward, "own-1", "claude-code assistant", "noted: sqlite. "+strings.Repeat("long reply ", 70))
	for k := 0; k < 6; k++ {
		add(KindUser, fmt.Sprintf("agy:bench-%d", k), "agy user", benchAsk+fmt.Sprintf(" Item %d.", k))
		add(KindSteward, fmt.Sprintf("agy:bench-%d", k), "agy assistant", "ANSWER: B")
		if k%2 == 0 {
			add(KindUser, "agy:own-2", "agy user", fmt.Sprintf("Please fix the parser, step %d. %s", k, strings.Repeat("pad ", 75)))
			add(KindSteward, "agy:own-2", "agy assistant", "fixed the parser. "+strings.Repeat("detail ", 90))
		}
		add(KindUser, fmt.Sprintf("agy:judge-%d", k), "agy user", benchJudge+fmt.Sprintf(" Case %d.", k))
		add(KindSteward, fmt.Sprintf("agy:judge-%d", k), "agy assistant", "SCORE: 4")
		if k == 3 {
			// A later turn of a benchmark chat that starts with other words.
			add(KindUser, "agy:bench-3", "agy user", "And the next item")
		}
	}
	add(KindUser, "own-1", "claude-code user", "and the payments epub parser")
	add(KindSteward, "own-1", "claude-code assistant", "the epub parser reads spine order")
	if err := drainT(t, c); err != nil {
		t.Fatal(err)
	}
	if p := c.Pending(); p != 0 {
		t.Fatalf("fixture pending = %d", p)
	}
	c.Close()
	return data, store
}

// benchArgs selects the two benchmark chat kinds of the fixture.
func benchArgs(data string, extra ...string) []string {
	a := []string{"--data-dir", data, "move", "--chat", "agy:*",
		"--first-user-starts", "You are answering items", "--first-user-starts", "You are an expert evaluator",
		"--to", "bench"}
	return append(a, extra...)
}

// logLines is every message line of a store's log, in id order, raw.
func logLines(t *testing.T, store string) [][]byte {
	t.Helper()
	files, err := dayFiles(filepath.Join(store, "main"))
	if err != nil {
		t.Fatal(err)
	}
	type ln struct {
		i   int64
		raw []byte
	}
	var all []ln
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(store, "main", f))
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) {
			var m Message
			if err := json.Unmarshal(l, &m); err != nil {
				t.Fatal(err)
			}
			all = append(all, ln{m.I, append([]byte(nil), l...)})
		}
	}
	out := make([][]byte, len(all))
	for _, l := range all {
		if l.i < 0 || l.i >= int64(len(all)) || out[l.i] != nil {
			t.Fatalf("log ids are not dense: %d", l.i)
		}
		out[l.i] = l.raw
	}
	return out
}

var idPrefix = regexp.MustCompile(`^\{"i":[0-9]+,`)

// noID is a log line without its id, which a move renumbers.
func noID(l []byte) string { return idPrefix.ReplaceAllString(string(l), `{"i":_,`) }

func msgOf(t *testing.T, l []byte) Message {
	t.Helper()
	var m Message
	if err := json.Unmarshal(l, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func isBenchChat(chat string) bool {
	return strings.HasPrefix(chat, "agy:bench-") || strings.HasPrefix(chat, "agy:judge-")
}

// storeFiles is every file under dir, by relative path.
func storeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || fi.Name() == "lock" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func noBenchWords(t *testing.T, s string) {
	t.Helper()
	for _, w := range []string{"knowledge", "ANSWER", "SCORE", "evaluator", "parser", "sqlite", "Item"} {
		if strings.Contains(s, w) {
			t.Errorf("output holds chat text %q:\n%s", w, s)
		}
	}
}

func TestMoveDryRunCountsOnly(t *testing.T) {
	data, store := moveFixture(t)
	before := storeFiles(t, filepath.Join(data, "pando"))
	code, out, errs := cliEnv(t, "", nil, benchArgs(data, "--dry-run")...)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	noBenchWords(t, out+errs)
	for _, want := range []string{
		"from: work (", "chats: 12", "messages: 25",
		"  2026-11-23\t", "  2026-11-24\t",
		"  user\t13", "  steward\t12",
		"kept: ", "nothing was changed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run lacks %q:\n%s", want, out)
		}
	}
	if after := storeFiles(t, filepath.Join(data, "pando")); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("the dry run changed a file")
	}
	if _, err := os.Stat(filepath.Join(data, "pando", "bench")); err == nil {
		t.Fatal("the dry run made the bench store")
	}
	_ = store
}

func TestMoveKeepsEveryOtherMessageAndMovesChatsWhole(t *testing.T) {
	data, store := moveFixture(t)
	old := logLines(t, store)
	oldFiles := storeFiles(t, store)
	var keep, moved []string
	for _, l := range old {
		if isBenchChat(msgOf(t, l).Chat) {
			moved = append(moved, noID(l))
		} else {
			keep = append(keep, noID(l))
		}
	}
	code, out, errs := cliEnv(t, "", nil, benchArgs(data)...)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	noBenchWords(t, out+errs)

	// Every kept message, byte for byte but its id, in order.
	now := logLines(t, store)
	if len(now) != len(keep) {
		t.Fatalf("work holds %d messages, want %d", len(now), len(keep))
	}
	for k, l := range now {
		if noID(l) != keep[k] {
			t.Fatalf("message %d differs:\n got %s\nwant %s", k, noID(l), keep[k])
		}
	}
	// The moved chats are whole in bench, in order, with their acts and dates.
	got := logLines(t, filepath.Join(data, "pando", "bench"))
	if len(got) != len(moved) {
		t.Fatalf("bench holds %d messages, want %d", len(got), len(moved))
	}
	for k, l := range got {
		if noID(l) != moved[k] {
			t.Fatalf("bench message %d differs:\n got %s\nwant %s", k, noID(l), moved[k])
		}
	}
	// The old log, tree and view are in the attic, unchanged.
	attics, _ := filepath.Glob(filepath.Join(store, "attic-*-move"))
	if len(attics) != 1 {
		t.Fatalf("attics: %v", attics)
	}
	for rel, body := range oldFiles {
		if !(strings.HasPrefix(rel, "main/") || strings.HasPrefix(rel, "tree/") || rel == "view.json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(attics[0], rel))
		if err != nil || string(b) != body {
			t.Fatalf("attic %s: %v (same: %v)", rel, err, string(b) == body)
		}
	}
	// The moved chats are on the skip list, so an import never brings them back.
	skip := LoadSkip(SkipListPath(store))
	for _, ch := range []string{"agy:bench-0", "agy:judge-5"} {
		if !skip[ch] {
			t.Errorf("skip list lacks %s", ch)
		}
	}
	if skip["agy:own-2"] || skip["own-1"] {
		t.Error("skip list names a kept chat")
	}
	if !strings.Contains(out, "moved: 12 chats, 25 messages") {
		t.Errorf("no moved line:\n%s", out)
	}
}

func TestMoveLeavesAWorkingStore(t *testing.T) {
	data, store := moveFixture(t)
	oc, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	oldNodes := map[NodeID]Node{}
	for id, n := range oc.nodes {
		oldNodes[id] = n
	}
	// The id map: old id -> new id, -1 for a moved message.
	var newID []int64
	var k int64
	for _, l := range logLines(t, store) {
		if isBenchChat(msgOf(t, l).Chat) {
			newID = append(newID, -1)
		} else {
			newID = append(newID, k)
			k++
		}
	}
	code, out, errs := cliEnv(t, "", nil, benchArgs(data)...)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	c, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Notice(); n != "" {
		t.Fatalf("notice after move: %s", n)
	}
	// A node over a moved message is gone and pending again; a node over
	// kept messages that lines up again keeps its line at its new id.
	over, kept := 0, 0
	for id, n := range oldNodes {
		hasMoved := false
		for i := id.First(); i <= id.Last(); i++ {
			hasMoved = hasMoved || newID[i] < 0
		}
		if hasMoved {
			over++
			continue
		}
		f := newID[id.First()]
		if f%id.Count() != 0 {
			continue
		}
		nid := NodeID{L: id.L, I: f >> id.L}
		got, ok := c.nodes[nid]
		if !ok || got.Text != n.Text || got.H != n.H {
			t.Errorf("node %s (now %s) lost its line", id.Name(), nid.Name())
		}
		kept++
	}
	if over == 0 || kept == 0 {
		t.Fatalf("fixture too small: over %d kept %d", over, kept)
	}
	if !strings.Contains(out, fmt.Sprintf("over a moved message %d", over)) {
		t.Errorf("no count of nodes over moved messages (%d):\n%s", over, out)
	}
	pend := c.Pending()
	if pend == 0 || !strings.Contains(out, fmt.Sprintf("pending now: %d", pend)) {
		t.Errorf("pending %d not reported:\n%s", pend, out)
	}
	// view, recall, zoom and pending answer, and name no moved message.
	for _, argv := range [][]string{{"view"}, {"status"}, {"pending"}, {"recall", "epub"}, {"zoom", "0", "1"}} {
		code, o, e := cliEnv(t, "", nil, append([]string{"--data-dir", data}, argv...)...)
		if code != 0 {
			t.Fatalf("%v: exit %d %s", argv, code, e)
		}
		if strings.Contains(o, "knowledge") || strings.Contains(o, "ANSWER") {
			t.Fatalf("%v still shows a moved message:\n%s", argv, o)
		}
		if argv[0] == "recall" && !strings.Contains(o, "epub") {
			t.Fatalf("recall lost a kept message:\n%s", o)
		}
		if argv[0] == "zoom" && !strings.Contains(o, "sqlite") {
			t.Fatalf("zoom 0 1 is not the first kept message:\n%s", o)
		}
	}
	if _, err := os.Stat(filepath.Join(store, "view.json")); err != nil {
		t.Fatalf("view.json was not rebuilt: %v", err)
	}
	// tend builds the rest.
	w := openT(t, store, &fakeSummarizer{}, newClock(), nil)
	if err := drainT(t, w); err != nil {
		t.Fatal(err)
	}
	if w.Pending() != 0 {
		t.Fatalf("pending after tend: %d", w.Pending())
	}
}

func TestMoveRebuildsTheTailIndex(t *testing.T) {
	data, store := moveFixture(t)
	files, _ := dayFiles(filepath.Join(store, "main"))
	for _, f := range files {
		if _, err := BuildSegIndex(filepath.Join(store, "main", f)); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, errs := cliEnv(t, "", nil, benchArgs(data)...); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	files, _ = dayFiles(filepath.Join(store, "main"))
	for _, f := range files {
		p := filepath.Join(store, "main", f)
		n, ok := InspectSegIndex(p)
		if !ok {
			t.Fatalf("%s: the tail index is stale after the move", f)
		}
		b, _ := os.ReadFile(p)
		if int(n) != bytes.Count(b, []byte("\n")) {
			t.Fatalf("%s: index %d lines, file %d", f, n, bytes.Count(b, []byte("\n")))
		}
	}
}

func TestMoveRefusesAHeldLock(t *testing.T) {
	data, store := moveFixture(t)
	old := LockWait
	LockWait = 50 * time.Millisecond
	t.Cleanup(func() { LockWait = old })
	f, err := lockDir(filepath.Join(store, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before := storeFiles(t, filepath.Join(data, "pando"))
	code, out, errs := cliEnv(t, "", nil, benchArgs(data)...)
	if code != 1 || !strings.Contains(errs, "busy") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if after := storeFiles(t, filepath.Join(data, "pando")); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("a refused move changed a file")
	}
}

func TestMoveRefusesARunningWriter(t *testing.T) {
	data, store := moveFixture(t)
	otherData := t.TempDir()
	otherStore := filepath.Join(otherData, "pando", "work")
	if err := os.MkdirAll(otherStore, 0o700); err != nil {
		t.Fatal(err)
	}
	homeStore := filepath.Join(data, "pando", "home")
	if err := os.MkdirAll(homeStore, 0o700); err != nil {
		t.Fatal(err)
	}

	// Writers on another data home or another store do not block this store.
	l1, err := AcquireWriterLease(otherStore, "pando follow")
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Close()
	l2, err := AcquireWriterLease(homeStore, "pando follow")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()

	// A stale unlocked lease file (from a crashed writer) is pruned and ignored.
	staleDir := filepath.Join(store, writersDirName)
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(staleDir, "stale-99999-1.lock")
	if err := os.WriteFile(stalePath, []byte(`{"pid":99999,"verb":"pando tend"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ws := pandoWriters(data, "work"); len(ws) != 0 {
		t.Fatalf("stale unlocked lease was treated as active: %v", ws)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("stale unlocked lease file was not pruned: %v", err)
	}

	// An active flock lease on this store blocks move, while dry-run still works.
	active, err := AcquireWriterLease(store, "pando tend")
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := cliEnv(t, "", nil, benchArgs(data)...)
	if code != 1 || !strings.Contains(errs, "busy") || !strings.Contains(errs, "pando tend") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if code, _, errs := cliEnv(t, "", nil, benchArgs(data, "--dry-run")...); code != 0 {
		t.Fatalf("dry run refused while writer active: %s", errs)
	}
	active.Close()

	// Even an active lease file with non-JSON contents fails closed.
	rawPath := filepath.Join(staleDir, "corrupt-1.lock")
	f, err := lockDir(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		f.Close()
		os.Remove(rawPath)
	}()
	if code, _, errs := cliEnv(t, "", nil, benchArgs(data)...); code != 1 || !strings.Contains(errs, "busy") {
		t.Fatalf("corrupt active lease did not fail closed: %d %s", code, errs)
	}
}

func TestMoveRefusesBadTargets(t *testing.T) {
	data, _ := moveFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--data-dir", data, "move", "--chat", "agy:*", "--to", "work"}, "never into work"},
		{[]string{"--data-dir", data, "move", "--chat", "agy:*", "--to", "home", "--from", "home"}, "differ"},
		{[]string{"--data-dir", data, "move", "--to", "bench"}, "--chat"},
		{[]string{"--data-dir", data, "move", "--chat", "agy:*"}, "--to"},
		{[]string{"--data-dir", data, "move", "--chat", "agy:*", "--to", "Bad/Name"}, "store"},
		{[]string{"--data-dir", data, "tend", "--to", "bench"}, "--to goes with move"},
		{[]string{"--data-dir", data, "log", "--first-user-starts", "x"}, "go with move"},
	} {
		code, out, errs := cliEnv(t, "", nil, tc.args...)
		if code != 2 || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: exit %d, want 2 and %q: %s%s", tc.args, code, tc.want, out, errs)
		}
	}
	// A marked process moves nothing.
	code, _, errs := cliEnv(t, "", map[string]string{SkipVar: "1"}, benchArgs(data)...)
	if code != 1 || errs == "" {
		t.Fatalf("a worker ran move: %d %s", code, errs)
	}
}

func TestMoveNothingMatches(t *testing.T) {
	data, store := moveFixture(t)
	before := storeFiles(t, store)
	code, out, errs := cliEnv(t, "", nil, "--data-dir", data, "move", "--chat", "nope:*", "--to", "bench")
	if code != 0 || !strings.Contains(out, "chats: 0") || !strings.Contains(out, "nothing was changed") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if fmt.Sprint(storeFiles(t, store)) != fmt.Sprint(before) {
		t.Fatal("an empty move changed the store")
	}
}

// A move that stopped after it wrote bench and before it rewrote work is
// run again: bench gets no second copy.
func TestMoveAgainAfterAStopCopiesOnce(t *testing.T) {
	data, store := moveFixture(t)
	saved := filepath.Join(t.TempDir(), "work")
	if out, err := exec.Command("cp", "-a", store, saved).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	if code, out, errs := cliEnv(t, "", nil, benchArgs(data)...); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	want := len(logLines(t, filepath.Join(data, "pando", "bench")))
	if err := os.Rename(store, store+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, store); err != nil {
		t.Fatal(err)
	}
	code, out, errs := cliEnv(t, "", nil, benchArgs(data)...)
	if code != 0 {
		t.Fatalf("again: exit %d: %s%s", code, out, errs)
	}
	if got := len(logLines(t, filepath.Join(data, "pando", "bench"))); got != want {
		t.Fatalf("bench holds %d messages after a second run, want %d", got, want)
	}
	if !strings.Contains(out, "already in bench: 25") {
		t.Errorf("no already line:\n%s", out)
	}
}
