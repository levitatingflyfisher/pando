package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// branchFixture lays out a store with root messages and three flat
// branches:
//
//	work            "the household budget sheet lives in the attic"
//	  trefoil       "trefoil reader uses the epub parser"
//	  trefoil.ui    "the ui pane uses a lattice icon"
//	  other         "the other project keeps a secret ledger"
func branchFixture(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	store = seedStore(t, data, "work", "the household budget sheet lives in the attic")
	put := func(path, text string) {
		d, err := EnsureBranch(store, path, newClock().now)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Open(ctx, Config{Dir: d, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Append(ctx, KindUser, text); err != nil {
			t.Fatal(err)
		}
	}
	put("trefoil", "trefoil reader uses the epub parser")
	put("trefoil.ui", "the ui pane uses a lattice icon")
	put("other", "the other project keeps a secret ledger")
	return data, store
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func cliEnv(t *testing.T, stdin string, vars map[string]string, argv ...string) (int, string, string) {
	t.Helper()
	var out, errw strings.Builder
	if h, ok := vars["HOME"]; ok {
		useWardenHome(t, h) // the transcript check takes its home from the password database
	}
	code := Run(argv, CLIEnv{Stdin: strings.NewReader(stdin), Out: &out, Err: &errw, Now: newClock().now, Getenv: envOf(vars), Home: vars["HOME"]})
	return code, out.String(), errw.String()
}

func mcpCall(name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	return string(b)
}

func serveOnce(t *testing.T, data string, vars map[string]string, lines ...string) string {
	t.Helper()
	_, out, errs := cliEnv(t, strings.Join(lines, "\n")+"\n", vars, "serve", "--data-dir", data)
	if errs != "" {
		t.Logf("stderr: %s", errs)
	}
	return out
}

func TestParseBranchRefusesEscapes(t *testing.T) {
	for _, bad := range []string{"", "/abs", "/", "..", "a/..", "a/../b", ".", "a/./b", "a//b", "a/", "/a", "a b", "a\\b",
		"a/b/c/d/e/f/g/h/i", "trefoil/ui"} {
		if _, err := ParseBranch(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	for _, good := range []string{"trefoil", "trefoil.ui", "a.b-c_d"} {
		if _, err := ParseBranch(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}

func TestBranchDirRefusesALinkAtEveryLevel(t *testing.T) {
	data, store := branchFixture(t)
	_ = data
	// A link as a branch: branches/evil -> the store itself.
	if err := os.Symlink(store, filepath.Join(store, BranchesDir, "evil")); err != nil {
		t.Fatal(err)
	}
	if _, err := BranchDir(store, "evil"); err == nil {
		t.Fatal("a branch that is a link was taken")
	}
	// The branches dir itself as a link.
	if err := os.Rename(filepath.Join(store, BranchesDir), filepath.Join(store, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(store, "moved"), filepath.Join(store, BranchesDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := BranchDir(store, "trefoil"); err == nil {
		t.Fatal("a branches dir that is a link was taken")
	}
	if got := ListBranches(store); len(got) != 0 {
		t.Fatalf("branches listed through a link: %v", got)
	}
}

func TestScopeFailsClosed(t *testing.T) {
	_, store := branchFixture(t)
	if sc := ScopeOf(store, envOf(nil)); sc.Closed || sc.Dir != store {
		t.Fatalf("no marker: %+v", sc)
	}
	if sc := ScopeOf(store, envOf(map[string]string{SkipVar: "1"})); !sc.Closed {
		t.Fatalf("a worker with no branch was open: %+v", sc)
	}
	for _, bad := range []string{"..", "../work", "/etc", "nope", "trefoil/../other", "trefoil/nope", "trefoil/ui"} {
		sc := ScopeOf(store, envOf(map[string]string{BranchVar: bad}))
		if !sc.Closed || sc.Dir == store {
			t.Errorf("marker %q: %+v", bad, sc)
		}
	}
	sc := ScopeOf(store, envOf(map[string]string{BranchVar: "trefoil", SkipVar: "1"}))
	if sc.Closed || !sc.Worker || sc.Dir != filepath.Join(store, BranchesDir, "trefoil") {
		t.Fatalf("a worker of trefoil: %+v", sc)
	}
}

func TestBranchServeSeesItsBranchOnly(t *testing.T) {
	data, _ := branchFixture(t)
	lead := map[string]string{BranchVar: "trefoil"}
	out := serveOnce(t, data, lead,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		mcpCall("recall", map[string]any{"query": "household budget sheet"}),
		mcpCall("recall", map[string]any{"query": "secret ledger"}),
		mcpCall("recall", map[string]any{"query": "epub parser lattice icon", "k": 8}),
		mcpCall("view", map[string]any{}),
	)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d lines: %s", len(lines), out)
	}
	if !strings.Contains(lines[0], `"view"`) || !strings.Contains(lines[0], `"branch"`) {
		t.Fatalf("tools: %s", lines[0])
	}
	if strings.Contains(lines[1], "budget") || strings.Contains(lines[2], "ledger") {
		t.Fatalf("a branch saw the store above or a sibling: %s / %s", lines[1], lines[2])
	}
	if !strings.Contains(lines[3], `0+1\t`) || strings.Contains(lines[3], `ui:0+1\t`) || strings.Contains(lines[3], "lattice") {
		t.Fatalf("recall of the branch: %s", lines[3])
	}
	if !strings.Contains(lines[4], "epub parser") || strings.Contains(lines[4], "budget") ||
		strings.Contains(lines[4], "- trefoil.ui: ") || strings.Contains(lines[4], "- other") {
		t.Fatalf("view: %s", lines[4])
	}
}

func TestBranchToolsRefuseEveryEscape(t *testing.T) {
	data, store := branchFixture(t)
	lead := map[string]string{BranchVar: "trefoil"}
	calls := []map[string]any{
		{"id": 0, "n": 1, "branch": ".."},
		{"id": 0, "n": 1, "branch": "../other"},
		{"id": 0, "n": 1, "branch": "/" + filepath.Join(store, BranchesDir, "other")},
		{"id": 0, "n": 1, "branch": "other"},
		{"id": 0, "n": 1, "branch": "trefoil.ui"},
		{"id": 0, "n": 1, "branch": "trefoil/ui"},
		{"id": 0, "n": 1, "branch": "ui/../../other"},
		{"id": 0, "n": 1, "child": "../../other"},
		{"id": 0, "n": 1, "child": "w-9"},
		{"id": 0, "n": 1, "child": "/" + store},
	}
	var lines []string
	for _, a := range calls {
		lines = append(lines, mcpCall("zoom", a))
	}
	lines = append(lines, mcpCall("date", map[string]any{"id": 0, "branch": ".."}))
	out := serveOnce(t, data, lead, lines...)
	got := strings.Split(strings.TrimSpace(out), "\n")
	if len(got) != len(calls)+1 {
		t.Fatalf("got %d answers: %s", len(got), out)
	}
	for i, l := range got {
		if !strings.Contains(l, `"isError":true`) || strings.Contains(l, "ledger") || strings.Contains(l, "budget") {
			t.Errorf("call %d was not refused: %s", i, l)
		}
	}
	// And the good ones read: the branch, by no name and by its own.
	out = serveOnce(t, data, lead, mcpCall("zoom", map[string]any{"id": 0, "n": 1}),
		mcpCall("zoom", map[string]any{"id": 0, "n": 1, "branch": "trefoil"}))
	if strings.Count(out, "epub parser") != 2 || strings.Contains(out, "lattice icon") {
		t.Fatalf("the branch: %s", out)
	}
}

func TestBadMarkerServesClosedNeverTheStore(t *testing.T) {
	data, store := branchFixture(t)
	if err := os.Symlink(store, filepath.Join(store, BranchesDir, "loop")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"..", "/tmp", "nope", "loop", "trefoil/../other"} {
		out := serveOnce(t, data, map[string]string{BranchVar: bad},
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			mcpCall("recall", map[string]any{"query": "household budget sheet"}))
		if !strings.Contains(out, `"tools":[]`) || strings.Contains(out, "budget") {
			t.Errorf("marker %q: %s", bad, out)
		}
		code, text, _ := cliEnv(t, "", map[string]string{BranchVar: bad}, "context", "--data-dir", data)
		if code != 0 || text != "" {
			t.Errorf("context with marker %q: %d %q", bad, code, text)
		}
		code, text, _ = cliEnv(t, "", map[string]string{BranchVar: bad}, "recall", "budget", "--data-dir", data)
		if code == 0 || strings.Contains(text, "budget") {
			t.Errorf("recall with marker %q: %d %q", bad, code, text)
		}
	}
}

func TestBranchWorkerGetsSearchAndZoomButNoView(t *testing.T) {
	data, _ := branchFixture(t)
	w := map[string]string{BranchVar: "trefoil", SkipVar: "1"}
	out := serveOnce(t, data, w,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		mcpCall("recall", map[string]any{"query": "epub parser"}),
		mcpCall("view", map[string]any{}),
		mcpCall("recall", map[string]any{"query": "household budget sheet"}))
	got := strings.Split(strings.TrimSpace(out), "\n")
	if len(got) != 4 || strings.Contains(got[0], `"view"`) || !strings.Contains(got[1], "epub") ||
		!strings.Contains(got[2], `"error"`) || strings.Contains(got[3], "budget") {
		t.Fatalf("worker: %s", out)
	}
	code, text, _ := cliEnv(t, "", w, "context", "--data-dir", data)
	if code != 0 || text != "" {
		t.Fatalf("a worker got a view: %d %q", code, text)
	}
	// Its hooks log nothing and push nothing.
	code, text, _ = cliEnv(t, `{"hook_event_name":"SessionStart","session_id":"w1"}`, w, "hook", "--data-dir", data)
	if code != 0 || text != "" {
		t.Fatalf("a worker's SessionStart: %d %q", code, text)
	}
}

func TestRootRecallSeesEveryBranchWithItsLabel(t *testing.T) {
	data, _ := branchFixture(t)
	code, out, errs := cliEnv(t, "", nil, "recall", "secret ledger epub lattice budget", "-k", "8", "--data-dir", data)
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	for _, want := range []string{"0+1\t", "trefoil:0+1\t", "trefoil.ui:0+1\t", "other:0+1\t"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	// Then zoom follows the label down.
	code, out, _ = cliEnv(t, "", nil, "zoom", "0", "1", "--branch", "trefoil.ui", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "lattice icon") {
		t.Fatalf("zoom into a branch: %d %s", code, out)
	}
	// The steward's tools over the root scope.
	sc := Scope{Store: filepath.Join(data, "pando", "work"), Dir: filepath.Join(data, "pando", "work")}
	text, err := ToolZoomScope(sc, map[string]any{"id": float64(0), "n": float64(1), "branch": "other"})
	if err != nil || !strings.Contains(text, "ledger") {
		t.Fatalf("root zoom into other: %q %v", text, err)
	}
}

func TestRootViewNamesLiveBranchesAndTheFastReadAgrees(t *testing.T) {
	data, store := branchFixture(t)
	if err := CloseBranch(store, "other", newClock().now); err != nil {
		t.Fatal(err)
	}
	text, err := ViewContextOf(store)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, BranchLinesHead) || !strings.Contains(text, "- trefoil: trefoil reader uses the epub parser") ||
		strings.Contains(text, "- other:") || !strings.Contains(text, "- trefoil.ui: the ui pane") {
		t.Fatalf("root view: %s", text)
	}
	c, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	if c.ViewContext() != text {
		t.Fatalf("the fast read and the full read differ:\n%s\n---\n%s", c.ViewContext(), text)
	}
	// A closed branch stays searchable from above.
	_, out, _ := cliEnv(t, "", nil, "recall", "secret ledger", "--data-dir", data)
	if !strings.Contains(out, "other:0+1") {
		t.Fatalf("closed branch not searched: %s", out)
	}
	_, out, _ = cliEnv(t, "", nil, "branches", "--data-dir", data)
	if !strings.Contains(out, "other\tclosed\t1\t-\t") || !strings.Contains(out, "trefoil.ui\topen\t1\t-\t") {
		t.Fatalf("branches: %s", out)
	}
}

func TestABranchSeesItselfNotItsNeighbours(t *testing.T) {
	data, _ := branchFixture(t)
	ui := map[string]string{BranchVar: "trefoil.ui"}
	_, out, _ := cliEnv(t, "", ui, "recall", "epub parser lattice icon budget ledger", "--data-dir", data)
	if !strings.Contains(out, "lattice") || strings.Contains(out, "epub") || strings.Contains(out, "budget") || strings.Contains(out, "ledger") {
		t.Fatalf("branch recall: %s", out)
	}
	_, out, _ = cliEnv(t, "", map[string]string{BranchVar: "trefoil"}, "context", "--data-dir", data)
	if !strings.Contains(out, "the branch trefoil") || strings.Contains(out, "the ui pane") || strings.Contains(out, BranchLinesHead) {
		t.Fatalf("lead view: %s", out)
	}
}

func TestBranchProcessCannotWriteByHand(t *testing.T) {
	data, _ := branchFixture(t)
	for _, verb := range [][]string{{"append", "x"}, {"tend"}, {"stores"}, {"close", "trefoil"}, {"import"}, {"migrate"},
		{"branch", "x"}, {"flatten"}} {
		code, _, errs := cliEnv(t, "", map[string]string{BranchVar: "trefoil"}, append(verb, "--data-dir", data)...)
		if code != 1 || !strings.Contains(errs, "a branch of the memory") {
			t.Errorf("%v: %d %s", verb, code, errs)
		}
	}
}

func claudeTranscript(t *testing.T, dir, sid string, lines ...[2]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, sid+".jsonl")
	var b strings.Builder
	for k, l := range lines {
		b.WriteString(strings.Replace(liveLine(l[0], sid+"-"+string(rune('a'+k)), "2026-11-05T10:00:00Z", l[1]), `"sess1"`, `"`+sid+`"`, 1) + "\n")
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func messagesOf(t *testing.T, dir string) string {
	t.Helper()
	if !hasMain(dir) {
		return ""
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := int64(0); i < c.Count(); i++ {
		m, _ := c.Message(i)
		b.WriteString(m.Text + "\n")
	}
	return b.String()
}

func TestBranchHookLogsIntoTheBranchNeverTheStore(t *testing.T) {
	data, store := branchFixture(t)
	home := t.TempDir() // a hook reads a transcript only under $HOME/.claude/projects (O42)
	proj := filepath.Join(home, ".claude", "projects", "-p")
	tr := claudeTranscript(t, proj, "lead1", [2]string{"user", "lead brief: build the reader"}, [2]string{"assistant", "reader plan ready"})
	lead := map[string]string{BranchVar: "trefoil", "HOME": home}
	ev := func(name string) string {
		b, _ := json.Marshal(map[string]string{"hook_event_name": name, "session_id": "lead1", "transcript_path": tr})
		return string(b)
	}
	code, out, _ := cliEnv(t, ev("SessionStart"), lead, "hook", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "epub parser") || strings.Contains(out, "budget") {
		t.Fatalf("SessionStart view: %d %s", code, out)
	}
	cliEnv(t, ev("Stop"), lead, "hook", "--data-dir", data)
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "reader plan ready") {
		t.Fatalf("branch log: %s", got)
	}
	if got := messagesOf(t, store); strings.Contains(got, "reader") {
		t.Fatalf("the store above got the branch chat: %s", got)
	}
	// The owner's own hook (no marker) in the branch's folder routes it too.
	folder := t.TempDir()
	if err := SetBranchFolder(store, "trefoil", folder); err != nil {
		t.Fatal(err)
	}
	tr2 := claudeTranscript(t, proj, "lead1", [2]string{"user", "lead brief: build the reader"}, [2]string{"assistant", "reader plan ready"},
		[2]string{"user", "resumed from a plain terminal"})
	b, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "session_id": "lead1", "transcript_path": tr2, "cwd": folder})
	cliEnv(t, string(b), map[string]string{"HOME": home}, "hook", "--data-dir", data)
	if got := messagesOf(t, store); strings.Contains(got, "resumed") {
		t.Fatalf("a mapped session reached the store: %s", got)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "resumed") {
		t.Fatalf("branch log: %s", got)
	}
}

func TestFollowRoutesAFolderSessionFromItsFirstLine(t *testing.T) {
	data, store := branchFixture(t)
	_ = data
	proj := filepath.Join(t.TempDir(), "projects", "-p")
	// coppice sets the folder before the lead starts.
	folder := filepath.Join(t.TempDir(), "ui-clone")
	if err := SetBranchFolder(store, "trefoil.ui", folder); err != nil {
		t.Fatal(err)
	}
	transcriptIn(t, proj, "uilead", folder, "first words of the ui lead")
	claudeTranscript(t, proj, "owner1", [2]string{"user", "the owner speaks at the root"})
	o := &FollowOpts{Dir: store, Log: &bytes.Buffer{}, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}},
		Now: func() time.Time { return time.Now() }}
	if _, _, _, err := FollowOnce(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	root := messagesOf(t, store)
	if strings.Contains(root, "ui lead") || !strings.Contains(root, "owner speaks") {
		t.Fatalf("root: %s", root)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil.ui")); !strings.Contains(got, "first words of the ui lead") {
		t.Fatalf("ui branch: %s", got)
	}
}

func TestFollowTendsBranchNodesInTheBackground(t *testing.T) {
	_, store := branchFixture(t)
	fs := &fakeSummarizer{}
	o := &FollowOpts{Dir: store, Log: &bytes.Buffer{}, Summarizer: fs}
	for i := 0; i < 20; i++ {
		if _, _, more, err := FollowOnce(context.Background(), o); err != nil {
			t.Fatal(err)
		} else if !more {
			break
		}
	}
	for _, p := range []string{"trefoil", "trefoil.ui", "other"} {
		d, _ := ExistingBranch(store, p)
		c, _ := OpenReadOnly(d)
		if c.Pending() != 0 {
			t.Errorf("%s: %d pending", p, c.Pending())
		}
	}
}

func TestTendCoversEveryBranch(t *testing.T) {
	data, store := branchFixture(t)
	for _, p := range []string{"", "trefoil", "trefoil.ui", "other"} {
		d := store
		if p != "" {
			d, _ = ExistingBranch(store, p)
		}
		c, err := Open(ctx, Config{Dir: d, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		c.Append(ctx, KindUser, bigText(300))
		c.Close()
	}
	_, out, _ := cliEnv(t, "", nil, "tend", "--dry-run", "--data-dir", data)
	for _, want := range []string{"branches/trefoil/1+1", "branches/trefoil.ui/1+1", "branches/other/1+1"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %s", want, out)
		}
	}
	n, err := TendBranches(ctx, store, &fakeSummarizer{}, 0, newClock().now)
	if err != nil || n < 3 {
		t.Fatalf("built %d %v", n, err)
	}
}

func TestRouterAppendsToTheFoldersBranch(t *testing.T) {
	_, store := branchFixture(t)
	folder := t.TempDir()
	if err := SetBranchFolder(store, "other", folder); err != nil {
		t.Fatal(err)
	}
	c, err := Open(ctx, Config{Dir: store, Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRouter(c)
	if rt.Target("") != "" || rt.Target("rel") != "" {
		t.Fatal("a chat with no absolute cwd was routed")
	}
	target, err := rt.Chat(ctx, rt.Target(filepath.Join(folder, "src")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.AppendLive(ctx, Live{Kind: KindUser, Text: "hermes row of a lead", Act: "hermes:p:s5:1", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rt.Close()
	c.Close()
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "other")); !strings.Contains(got, "hermes row of a lead") {
		t.Fatalf("other: %s", got)
	}
	if got := messagesOf(t, store); strings.Contains(got, "hermes row") {
		t.Fatalf("root: %s", got)
	}
}
