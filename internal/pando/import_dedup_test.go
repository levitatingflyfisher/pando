package pando

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func claudeLineFor(sid, cwd, typ, uuid, ts, content string) string {
	return `{"type":"` + typ + `","uuid":"` + uuid + `","sessionId":"` + sid +
		`","timestamp":"` + ts + `","cwd":"` + cwd + `","message":{"role":"` + typ + `","content":` + content + `}}`
}

// Regression test: cliImportLocal --dry-run must exclude sessions that are on
// the skip list or routed to a branch folder, and report both in LeftOut,
// matching RunImport.
func TestCliImportLocalDryRunExcludesSkippedAndRoutedSessions(t *testing.T) {
	home := t.TempDir()
	data := t.TempDir()
	dir := filepath.Join(data, "pando", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	branchFolder := filepath.Join(home, "code", "alpha")
	if err := SetBranchFolder(dir, "alpha", branchFolder); err != nil {
		t.Fatal(err)
	}
	if err := AppendSkip(SkipListPath(dir), "skip-sess"); err != nil {
		t.Fatal(err)
	}

	// 1. Folder-routed session (belongs to branch alpha).
	writeLines(t, filepath.Join(home, ".claude", "projects", "-alpha", "routed.jsonl"),
		claudeLineFor("routed-sess", branchFolder, "user", "r1", "2026-11-10T09:00:00.000Z", `"branch ask"`))
	// 2. Skip-listed session (e.g. a worker's own session).
	writeLines(t, filepath.Join(home, ".claude", "projects", "-worker", "skip-sess.jsonl"),
		claudeLineFor("skip-sess", filepath.Join(home, "code", "worker"), "user", "sk1", "2026-11-10T09:01:00.000Z", `"worker ask"`))
	// 3. Ordinary root session.
	writeLines(t, filepath.Join(home, ".claude", "projects", "-main", "root.jsonl"),
		claudeLineFor("root-sess", filepath.Join(home, "code", "main"), "user", "m1", "2026-11-10T09:02:00.000Z", `"root ask"`),
		claudeLineFor("root-sess", filepath.Join(home, "code", "main"), "assistant", "m2", "2026-11-10T09:02:30.000Z", `"root answer"`))

	var out, errw strings.Builder
	env := CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errw, Now: newClock().now, Home: home}
	code := Run([]string{"import", "--from", "claude", "--dry-run", "--data-dir", data}, env)
	if code != 0 {
		t.Fatalf("dry-run exit %d: out=%q err=%q", code, out.String(), errw.String())
	}
	got := out.String()
	for _, want := range []string{
		"past chats: 1 (about 2 messages)",
		"left out: 1 chat in a branch's folder (it logs into its branch)",
		"left out: 1 chat on the skip list (a worker's or a lead's own chat)",
		"nothing was changed",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run output missing %q\ngot:\n%s", want, got)
		}
	}
	if hasMain(dir) {
		t.Fatalf("dry-run created main/ in %s", dir)
	}
}

// Regression test: an act already logged in any SubStores branch is treated as
// already imported by both hasActOf (Scan / --dry-run) and ImportNow, so a
// branch without a folder file or with a renamed folder / cwd mismatch can
// never duplicate branch messages into the root store.
func TestBranchActIsNeverDuplicatedIntoRoot(t *testing.T) {
	ts1 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	ts2 := time.Date(2026, 11, 10, 9, 0, 30, 0, time.UTC)

	t.Run("branch with no folder file", func(t *testing.T) {
		home := t.TempDir()
		data := t.TempDir()
		dir := filepath.Join(data, "pando", "work")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Create branch without any folder file and log both acts into it.
		bdir, err := EnsureBranch(dir, "orphan", newClock().now)
		if err != nil {
			t.Fatal(err)
		}
		bc, err := Open(context.Background(), Config{Dir: bdir, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bc.AppendImported(context.Background(), ImportMsg{
			Tag: "claude user in orphan", Text: "claude user in orphan: first", TS: ts1, Act: "imp:claude:u1",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := bc.AppendImported(context.Background(), ImportMsg{
			Tag: "claude assistant in orphan", Text: "claude assistant in orphan: second", TS: ts2, Act: "imp:claude:a1",
		}); err != nil {
			t.Fatal(err)
		}
		bc.Close()

		tr := filepath.Join(home, ".claude", "projects", "-orphan", "s-orphan.jsonl")
		writeLines(t, tr,
			claudeLineFor("s-orphan", filepath.Join(home, "code", "orphan"), "user", "u1", "2026-11-10T09:00:00.000Z", `"first"`),
			claudeLineFor("s-orphan", filepath.Join(home, "code", "orphan"), "assistant", "a1", "2026-11-10T09:00:30.000Z", `"second"`))

		var out, errw strings.Builder
		env := CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errw, Now: newClock().now, Home: home}
		if code := Run([]string{"import", "--from", "claude", "--dry-run", "--data-dir", data}, env); code != 0 {
			t.Fatalf("dry-run exit %d: %q %q", code, out.String(), errw.String())
		}
		if !strings.Contains(out.String(), "past chats: 0 (about 0 messages)") {
			t.Fatalf("dry-run should skip acts already in branch:\n%s", out.String())
		}

		out.Reset()
		if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 {
			t.Fatalf("import exit %d: %q %q", code, out.String(), errw.String())
		}
		if !strings.Contains(out.String(), "nothing to import") {
			t.Fatalf("import should find nothing to import:\n%s", out.String())
		}

		// Even if ImportNow is invoked directly (bypassing Scan's hasActOf),
		// branch acts must never be duplicated into root.
		stale := Scan(home, ImportOpts{From: SrcClaude}, ImportState{}, nil)
		if len(stale) != 1 || stale[0].New != 2 {
			t.Fatalf("expected 1 session with 2 msgs from unguarded Scan, got %+v", stale)
		}
		res, err := ImportNow(context.Background(), Config{Dir: dir, Now: newClock().now}, ImportOpts{From: SrcClaude}, stale, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Logged != 0 || res.Had != 2 {
			t.Fatalf("ImportNow = %+v, want Logged=0 Had=2", res)
		}
		rc, err := OpenReadOnly(dir)
		if err != nil {
			t.Fatal(err)
		}
		if rc.Count() != 0 {
			t.Fatalf("root store has %d messages, want 0", rc.Count())
		}
	})

	t.Run("branch with renamed folder cwd mismatch", func(t *testing.T) {
		home := t.TempDir()
		data := t.TempDir()
		dir := filepath.Join(data, "pando", "work")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Branch folder points to the new path, while the old transcript recorded old-dir.
		if err := SetBranchFolder(dir, "renamed", filepath.Join(home, "code", "new-dir")); err != nil {
			t.Fatal(err)
		}
		bdir := filepath.Join(dir, BranchesDir, "renamed")
		bc, err := Open(context.Background(), Config{Dir: bdir, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bc.AppendImported(context.Background(), ImportMsg{
			Tag: "claude user in old-dir", Text: "claude user in old-dir: already in branch", TS: ts1, Act: "imp:claude:ren1",
		}); err != nil {
			t.Fatal(err)
		}
		bc.Close()

		tr := filepath.Join(home, ".claude", "projects", "-old-dir", "s-ren.jsonl")
		writeLines(t, tr,
			claudeLineFor("s-ren", filepath.Join(home, "code", "old-dir"), "user", "ren1", "2026-11-10T09:00:00.000Z", `"already in branch"`))

		var out, errw strings.Builder
		env := CLIEnv{Stdin: strings.NewReader(""), Out: &out, Err: &errw, Now: newClock().now, Home: home}
		if code := Run([]string{"import", "--from", "claude", "--dry-run", "--data-dir", data}, env); code != 0 {
			t.Fatalf("dry-run exit %d: %q %q", code, out.String(), errw.String())
		}
		if !strings.Contains(out.String(), "past chats: 0 (about 0 messages)") {
			t.Fatalf("dry-run duplicated renamed-cwd branch message:\n%s", out.String())
		}

		out.Reset()
		if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 {
			t.Fatalf("import exit %d: %q %q", code, out.String(), errw.String())
		}
		if !strings.Contains(out.String(), "nothing to import") {
			t.Fatalf("import duplicated renamed-cwd branch message:\n%s", out.String())
		}
		if hasMain(dir) {
			rc, err := OpenReadOnly(dir)
			if err != nil {
				t.Fatal(err)
			}
			if rc.Count() != 0 {
				t.Fatalf("root store has %d messages, want 0", rc.Count())
			}
		}
	})
}
