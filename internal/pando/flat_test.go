package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Branches are flat, one per lead; a branch is the
// lead's folder; workers keep nothing in the memory.

// flatFixture is branchFixture with flat branches only:
//
//	work      "the household budget sheet lives in the attic"
//	  trefoil "trefoil reader uses the epub parser"
//	  other   "the other project keeps a secret ledger"
func flatFixture(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	store = seedStore(t, data, "work", "the household budget sheet lives in the attic")
	for _, b := range [][2]string{{"trefoil", "trefoil reader uses the epub parser"}, {"other", "the other project keeps a secret ledger"}} {
		d, err := EnsureBranch(store, b[0], newClock().now)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Open(ctx, Config{Dir: d, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Append(ctx, KindUser, b[1]); err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	return data, store
}

func TestABranchIsOneLabel(t *testing.T) {
	_, store := flatFixture(t)
	for _, bad := range []string{"trefoil/ui", "a/b", "a/", "/a"} {
		if _, err := ParseBranch(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
		if _, err := EnsureBranch(store, bad, nil); err == nil {
			t.Errorf("EnsureBranch made %q", bad)
		}
	}
	_, err := ParseBranch("trefoil/ui")
	if err == nil || !strings.Contains(err.Error(), "one level") {
		t.Fatalf("the refusal does not say why: %v", err)
	}
	// An escape is a bad label, not a nested branch.
	if _, err := ParseBranch("../x"); err == nil || strings.Contains(err.Error(), "one level") {
		t.Fatalf("../x: %v", err)
	}
	for _, good := range []string{"trefoil", "trefoil.ui", "a.b-c_d"} {
		if _, err := ParseBranch(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	// The CLI refuses a nested --branch with the same line.
	data := filepath.Dir(filepath.Dir(store))
	code, _, errs := cli(t, "", "view", "--branch", "trefoil/ui", "--data-dir", data)
	if code != 2 || !strings.Contains(errs, "one level") {
		t.Fatalf("view --branch trefoil/ui: %d %q", code, errs)
	}
}

func TestBranchVerbSetsTheFolder(t *testing.T) {
	data, store := flatFixture(t)
	root := t.TempDir()
	tr := filepath.Join(root, "Trefoil")
	code, out, errs := cli(t, "", "branch", "trefoil", "--folder", tr+"/", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "trefoil") {
		t.Fatalf("branch: %d %q %q", code, out, errs)
	}
	if got := BranchFolder(store, "trefoil"); got != tr {
		t.Fatalf("folder: %q", got)
	}
	b, err := os.ReadFile(filepath.Join(store, BranchesDir, "trefoil", FolderFile))
	if err != nil || strings.TrimSpace(string(b)) != tr {
		t.Fatalf("the folder file: %q %v", b, err)
	}
	// A new branch is made with its folder.
	code, _, errs = cli(t, "", "branch", "app-a", "--folder", filepath.Join(root, "AppA"), "--data-dir", data)
	if code != 0 || !IsBranch(filepath.Join(store, BranchesDir, "app-a")) {
		t.Fatalf("a new branch: %d %q", code, errs)
	}
	// Folders that nest are refused, either way round, and the same one too.
	for _, bad := range [][2]string{{"other", filepath.Join(tr, "ui")}, {"other", root}, {"other", tr}} {
		code, _, errs := cli(t, "", "branch", bad[0], "--folder", bad[1], "--data-dir", data)
		if code != 1 || !strings.Contains(errs, "nests with") {
			t.Errorf("%v: %d %q", bad, code, errs)
		}
	}
	if BranchFolder(store, "other") != "" {
		t.Fatal("a refused folder was written")
	}
	// A relative folder, and a nested name, are refused.
	if code, _, _ := cli(t, "", "branch", "other", "--folder", "rel/dir", "--data-dir", data); code != 2 {
		t.Fatalf("a relative folder: %d", code)
	}
	if code, _, _ := cli(t, "", "branch", "trefoil/ui", "--folder", filepath.Join(root, "x"), "--data-dir", data); code != 2 {
		t.Fatalf("a nested name: %d", code)
	}
	// Moving a branch's own folder is fine.
	if code, _, errs := cli(t, "", "branch", "trefoil", "--folder", filepath.Join(root, "Trefoil2"), "--data-dir", data); code != 0 {
		t.Fatalf("a new folder for trefoil: %d %q", code, errs)
	}
	// It reopens a closed branch, as a new lead does.
	CloseBranch(store, "other", nil)
	cli(t, "", "branch", "other", "--data-dir", data)
	if bi, _ := ReadBranch(filepath.Join(store, BranchesDir, "other")); bi.State != BranchOpen {
		t.Fatalf("not reopened: %+v", bi)
	}
	// A process in a branch cannot set one.
	code, _, errs = cliEnv(t, "", map[string]string{BranchVar: "trefoil"}, "branch", "other", "--folder", filepath.Join(root, "o"), "--data-dir", data)
	if code != 1 || !strings.Contains(errs, "a branch of the memory") {
		t.Fatalf("marked: %d %q", code, errs)
	}
	// branches shows the folder.
	_, out, _ = cli(t, "", "branches", "--data-dir", data)
	if !strings.Contains(out, filepath.Join(root, "Trefoil2")) {
		t.Fatalf("branches: %s", out)
	}
}

// transcriptIn writes a Claude transcript whose lines carry cwd.
func transcriptIn(t *testing.T, proj, sid, cwd string, texts ...string) string {
	t.Helper()
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for k, text := range texts {
		l := strings.Replace(liveLine("user", sid+"-"+string(rune('a'+k)), "2026-11-05T10:00:00Z", text), `"sess1"`, jsonQ(sid), 1)
		l = strings.Replace(l, `"cwd":"/work/proj"`, `"cwd":`+jsonQ(cwd), 1)
		b.WriteString(l + "\n")
	}
	p := filepath.Join(proj, sid+".jsonl")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func hookEv(name, sid, path, cwd string) string {
	b, _ := json.Marshal(map[string]string{"hook_event_name": name, "session_id": sid, "transcript_path": path, "cwd": cwd})
	return string(b)
}

func TestASessionGoesToTheBranchOfItsFolder(t *testing.T) {
	data, store := flatFixture(t)
	tr := filepath.Join(t.TempDir(), "Trefoil")
	if err := SetBranchFolder(store, "trefoil", tr); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir() // a hook reads a transcript only under $HOME/.claude/projects (O42)
	hv := map[string]string{"HOME": home}
	proj := filepath.Join(home, ".claude", "projects", "-p")
	lead := transcriptIn(t, proj, "lead1", filepath.Join(tr, "lib"), "lead words in the trefoil folder")
	owner := transcriptIn(t, proj, "own1", tr+"-other", "owner words next door")
	// The hook of an unmarked session: the folder decides.
	code, out, _ := cliEnv(t, hookEv("SessionStart", "lead1", lead, filepath.Join(tr, "lib")), hv, "hook", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "epub parser") || strings.Contains(out, "budget") {
		t.Fatalf("SessionStart in the folder: %d %s", code, out)
	}
	cliEnv(t, hookEv("Stop", "lead1", lead, filepath.Join(tr, "lib")), hv, "hook", "--data-dir", data)
	cliEnv(t, hookEv("Stop", "own1", owner, tr+"-other"), hv, "hook", "--data-dir", data)
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "lead words") || strings.Contains(got, "owner words") {
		t.Fatalf("branch: %s", got)
	}
	if got := messagesOf(t, store); strings.Contains(got, "lead words") || !strings.Contains(got, "owner words") {
		t.Fatalf("store: %s", got)
	}
	// The follow service agrees.
	transcriptIn(t, proj, "lead2", tr, "a second lead chat")
	o := &FollowOpts{Dir: store, Log: &bytes.Buffer{}, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	if _, _, _, err := FollowOnce(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "second lead chat") {
		t.Fatalf("branch after follow: %s", got)
	}
	if got := messagesOf(t, store); strings.Contains(got, "second lead chat") {
		t.Fatalf("store after follow: %s", got)
	}
	// Nothing wrote a session map.
	for _, f := range []string{"branch.sessions", filepath.Join(BranchesDir, "trefoil", "branch.sessions")} {
		if _, err := os.Stat(filepath.Join(store, f)); err == nil {
			t.Errorf("%s was written", f)
		}
	}
}

func TestTheMarkerWinsOverTheFolder(t *testing.T) {
	data, store := flatFixture(t)
	tr := filepath.Join(t.TempDir(), "Trefoil")
	SetBranchFolder(store, "trefoil", tr)
	home := t.TempDir() // a hook reads a transcript only under $HOME/.claude/projects (O42)
	proj := filepath.Join(home, ".claude", "projects", "-p")
	p := transcriptIn(t, proj, "o1", tr, "other lead visits the trefoil folder")
	code, _, _ := cliEnv(t, hookEv("Stop", "o1", p, tr), map[string]string{BranchVar: "other", "HOME": home}, "hook", "--data-dir", data)
	if code != 0 {
		t.Fatal(code)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "other")); !strings.Contains(got, "visits the trefoil folder") {
		t.Fatalf("other: %s", got)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); strings.Contains(got, "visits") {
		t.Fatalf("trefoil: %s", got)
	}
}

func TestImportSkipsABranchFolder(t *testing.T) {
	data, store := flatFixture(t)
	home := t.TempDir()
	tr := filepath.Join(home, "code", "Trefoil")
	SetBranchFolder(store, "trefoil", tr)
	transcriptIn(t, filepath.Join(home, ".claude", "projects", "-t"), "lead9", tr, "a lead's words")
	var out, errw strings.Builder
	Run([]string{"import", "--from", "claude", "--data-dir", data}, CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errw,
		Now: newClock().now, Home: home})
	if got := messagesOf(t, store); strings.Contains(got, "lead's words") {
		t.Fatalf("import took a branch chat into the store: %s %s", got, errw.String())
	}
}

func TestChildIsGone(t *testing.T) {
	data, _ := flatFixture(t)
	code, _, errs := cli(t, "", "zoom", "0", "1", "--child", "w1", "--data-dir", data)
	if code != 2 || !strings.Contains(errs, ChildGone) {
		t.Fatalf("--child: %d %q", code, errs)
	}
	out := serveOnce(t, data, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		mcpCall("zoom", map[string]any{"id": 0, "n": 1, "child": "w1"}),
		mcpCall("zoom", map[string]any{"id": 0, "n": 1, "branch": "trefoil"}))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("%s", out)
	}
	if strings.Contains(lines[0], `"child"`) || strings.Contains(lines[0], "worker's report") {
		t.Fatalf("tools/list still offers child: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"isError":true`) || !strings.Contains(lines[1], ChildGone) {
		t.Fatalf("zoom with child: %s", lines[1])
	}
	if !strings.Contains(lines[2], "epub parser") {
		t.Fatalf("zoom with branch: %s", lines[2])
	}
}

func TestAWorkerHookWritesNothing(t *testing.T) {
	data, store := flatFixture(t)
	proj := filepath.Join(t.TempDir(), "projects", "-p")
	p := transcriptIn(t, proj, "w1", "/work/proj", "worker words")
	for _, vars := range []map[string]string{{SkipVar: "1"}, {SkipVar: "1", BranchVar: "trefoil"}} {
		for _, ev := range []string{"SessionStart", "Stop"} {
			code, out, _ := cliEnv(t, hookEv(ev, "w1", p, "/work/proj"), vars, "hook", "--data-dir", data)
			if code != 0 || out != "" {
				t.Fatalf("%v %s: %d %q", vars, ev, code, out)
			}
		}
	}
	for _, d := range []string{store, filepath.Join(store, BranchesDir, "trefoil")} {
		if strings.Contains(messagesOf(t, d), "worker words") {
			t.Fatalf("a worker was logged in %s", d)
		}
		if _, err := os.Stat(filepath.Join(d, "children")); err == nil {
			t.Fatalf("children/ was made in %s", d)
		}
	}
}

func TestTheRoutesVerbsAreGone(t *testing.T) {
	data, _ := flatFixture(t)
	for _, verb := range [][]string{{"routes"}, {"unroute", "x"}} {
		if code, _, _ := cli(t, "", append(verb, "--data-dir", data)...); code != 2 {
			t.Errorf("%v: %d", verb, code)
		}
	}
}
