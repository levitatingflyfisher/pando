package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F3: a folder sends every session whose cwd is under the lead's worktree
// to its branch, a `claude -p` of the lead's included.
func TestAFolderSendsTheWorktreesSessionsToTheBranch(t *testing.T) {
	_, store := branchFixture(t)
	wt := filepath.Join(t.TempDir(), "trefoil-worktrees", "lead-trefoil")
	if err := SetBranchFolder(store, "trefoil", wt); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(t.TempDir(), "projects", "-wt")
	p := filepath.Join(proj, "cp1.jsonl")
	os.MkdirAll(proj, 0o700)
	line := strings.Replace(strings.Replace(liveLine("user", "cp1-a", "2026-11-05T10:00:00Z", "draft the release notes"), `"sess1"`, `"cp1"`, 1),
		`"cwd":"/work/proj"`, `"cwd":`+strings.ReplaceAll(jsonQ(filepath.Join(wt, "sub")), `\`, `\\`), 1)
	os.WriteFile(p, []byte(line+"\n"), 0o600)
	claudeTranscript(t, proj, "owner2", [2]string{"user", "the owner elsewhere"})
	o := &FollowOpts{Dir: store, Log: &bytes.Buffer{}, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	if _, _, _, err := FollowOnce(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if got := messagesOf(t, store); strings.Contains(got, "release notes") || !strings.Contains(got, "owner elsewhere") {
		t.Fatalf("root: %s", got)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "release notes") {
		t.Fatalf("branch: %s", got)
	}
	if BranchForCwd(store, wt+"-other") != "" {
		t.Fatal("a sibling dir matched the folder")
	}
}

func jsonQ(s string) string { b, _ := json.Marshal(s); return string(b) }

// F5: a message, a worker or a row never opens a closed branch; only
// ReopenBranch does.
func TestAClosedBranchStaysClosed(t *testing.T) {
	_, store := branchFixture(t)
	CloseBranch(store, "trefoil", nil)
	if _, err := EnsureBranch(store, "trefoil", nil); err != nil {
		t.Fatal(err)
	}
	d, _ := ExistingBranch(store, "trefoil")
	if bi, _ := ReadBranch(d); bi.State != BranchClosed {
		t.Fatalf("EnsureBranch opened it: %+v", bi)
	}
	if _, err := ReopenBranch(store, "trefoil", nil); err != nil {
		t.Fatal(err)
	}
	if bi, _ := ReadBranch(d); bi.State != BranchOpen || bi.Closed != "" {
		t.Fatalf("ReopenBranch: %+v", bi)
	}
}

// F6 and F7.
func TestWorkerRefusalAndViewBranchLines(t *testing.T) {
	data, _ := branchFixture(t)
	_, _, errs := cliEnv(t, "", map[string]string{SkipVar: "1"}, "stores", "--data-dir", data)
	if !strings.Contains(errs, "this process is a worker of the memory; stores") || strings.Contains(errs, "()") {
		t.Fatalf("worker refusal: %q", errs)
	}
	_, out, _ := cliEnv(t, "", nil, "view", "--data-dir", data)
	if !strings.Contains(out, BranchLinesHead) || !strings.Contains(out, "- trefoil: ") {
		t.Fatalf("view: %s", out)
	}
	_, out, _ = cliEnv(t, "", nil, "view", "--json", "--data-dir", data)
	if strings.Contains(out, "Branches below") {
		t.Fatalf("view --json carries the text lines: %s", out)
	}
}

// J5: a session under a branch's folder is that branch's for every hook:
// the owner's unmarked Stop and the lead's marked Stop both log into the
// branch.
func TestASessionInAFolderIsTheBranchsForEveryHook(t *testing.T) {
	data, store := branchFixture(t)
	wt := filepath.Join(t.TempDir(), "lead-trefoil")
	if err := SetBranchFolder(store, "trefoil", wt); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir() // a hook reads a transcript only under $HOME/.claude/projects (O42)
	proj := filepath.Join(home, ".claude", "projects", "-wt")
	os.MkdirAll(proj, 0o700)
	tr := filepath.Join(proj, "lead8.jsonl")
	write := func(texts ...string) {
		var b strings.Builder
		for k, x := range texts {
			l := strings.Replace(strings.Replace(liveLine("user", fmt.Sprintf("l8-%d", k), "2026-11-05T10:00:00Z", x), `"sess1"`, `"lead8"`, 1),
				`"cwd":"/work/proj"`, `"cwd":`+jsonQ(filepath.Join(wt, "x")), 1)
			b.WriteString(l + "\n")
		}
		os.WriteFile(tr, []byte(b.String()), 0o600)
	}
	write("LEAD8 WORDS")
	ev := func(name string) string {
		b, _ := json.Marshal(map[string]string{"hook_event_name": name, "session_id": "lead8", "transcript_path": tr, "cwd": filepath.Join(wt, "x")})
		return string(b)
	}
	cliEnv(t, ev("SessionStart"), map[string]string{"HOME": home}, "hook", "--data-dir", data)
	cliEnv(t, ev("Stop"), map[string]string{"HOME": home}, "hook", "--data-dir", data)
	write("LEAD8 WORDS", "MORE WORDS")
	cliEnv(t, ev("Stop"), map[string]string{BranchVar: "trefoil", "HOME": home}, "hook", "--data-dir", data)
	if got := messagesOf(t, store); strings.Contains(got, "WORDS") {
		t.Fatalf("root: %s", got)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "LEAD8 WORDS") || !strings.Contains(got, "MORE WORDS") {
		t.Fatalf("branch: %s", got)
	}
}

// J5: a folder covers its dir and below, never a sibling that only shares
// a string prefix.
func TestAFolderIsComponentAware(t *testing.T) {
	_, store := branchFixture(t)
	base := t.TempDir()
	wt := filepath.Join(base, "lead-trefoil")
	os.MkdirAll(wt, 0o700)
	os.MkdirAll(wt+"-other", 0o700)
	if err := SetBranchFolder(store, "trefoil", wt); err != nil {
		t.Fatal(err)
	}
	if BranchForCwd(store, wt) != "trefoil" || BranchForCwd(store, filepath.Join(wt, "src")) != "trefoil" {
		t.Fatal("the dir itself is not under its folder")
	}
	for _, c := range []string{wt + "-other", wt + "x", base, wt + "-other/src", "", "rel/x"} {
		if BranchForCwd(store, c) != "" {
			t.Errorf("%s is under %s", c, wt)
		}
	}
	// A sibling folder that only shares a prefix is not a nest.
	if err := SetBranchFolder(store, "other", wt+"-other"); err != nil {
		t.Fatalf("a sibling folder was refused: %v", err)
	}
}
