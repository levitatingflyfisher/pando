package pando

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session that was imported, and then grew, takes its new
// messages once on the next import, with no repeats.
func TestASessionThatGrowsAfterAnImportTakesItsNewMessagesOnce(t *testing.T) {
	home := t.TempDir()
	tr := filepath.Join(home, ".claude", "projects", "-work-proj", "s1.jsonl")
	first := []string{
		claudeLine("user", "u1", "2026-11-03T19:50:00.000Z", `"first ask"`, ""),
		claudeLine("assistant", "a1", "2026-11-03T19:54:00.000Z", `"first answer"`, ""),
	}
	writeLines(t, tr, first...)
	data := t.TempDir()
	var out, errw strings.Builder
	env := CLIEnv{Out: &out, Err: &errw, Now: newClock().now, Home: home}
	if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 || !strings.Contains(out.String(), "logged: 2 messages") {
		t.Fatalf("first import: %d %q %q", code, out.String(), errw.String())
	}
	// Ten days later the same session holds three more messages.
	writeLines(t, tr, append(first,
		claudeLine("user", "u2", "2026-11-10T09:00:00.000Z", `"second ask"`, ""),
		claudeLine("assistant", "a2", "2026-11-10T09:00:30.000Z", `"second answer"`, ""),
		claudeLine("user", "u3", "2026-11-13T08:00:00.000Z", `"third ask"`, ""))...)
	out.Reset()
	if code := Run([]string{"import", "--from", "claude", "--dry-run", "--data-dir", data}, env); code != 0 ||
		!strings.HasPrefix(out.String(), "past chats: 1 (about 3 messages)\n") {
		t.Fatalf("dry run after growth: %d %q %q", code, out.String(), errw.String())
	}
	out.Reset()
	if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 || !strings.Contains(out.String(), "logged: 3 messages") {
		t.Fatalf("second import: %d %q %q", code, out.String(), errw.String())
	}
	out.Reset()
	if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 || !strings.Contains(out.String(), "nothing to import") {
		t.Fatalf("third import: %d %q %q", code, out.String(), errw.String())
	}
	c, err := OpenReadOnly(filepath.Join(data, "pando", "work"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 5 {
		t.Fatalf("the log holds %d messages, want 5", c.Count())
	}
	for _, act := range []string{"imp:claude:u1", "imp:claude:a1", "imp:claude:u2", "imp:claude:a2", "imp:claude:u3"} {
		if n := len(c.acts[act]); n != 1 {
			t.Fatalf("%s logged %d times", act, n)
		}
	}
}

// An import shares the store with a writer that keeps it open
// all day (coppice in chat mode, the follow service): it logs at once, and
// the writer goes on writing after it. There is no queue to wait in.
func TestAnImportSharesTheStoreWithAWriterThatKeepsItOpen(t *testing.T) {
	home := t.TempDir()
	writeLines(t, filepath.Join(home, ".claude", "projects", "-work-proj", "s1.jsonl"),
		claudeLine("user", "u1", "2026-11-10T09:00:00.000Z", `"an old ask"`, ""),
		claudeLine("assistant", "a1", "2026-11-10T09:00:30.000Z", `"an old answer"`, ""))
	data := t.TempDir()
	dir := filepath.Join(data, "pando", "work")
	w, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var out, errw strings.Builder
	env := CLIEnv{Out: &out, Err: &errw, Now: newClock().now, Home: home}
	if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 || !strings.Contains(out.String(), "logged: 2 messages") {
		t.Fatalf("import beside an open writer: %d %q %q", code, out.String(), errw.String())
	}
	if _, err := w.Append(context.Background(), KindUser, "live after the import"); err != nil {
		t.Fatal(err)
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 3 {
		t.Fatalf("the store holds %d messages, want 3", c.Count())
	}
	st, _ := ReadImportState(dir)
	if st.Word() != "done" || st.Done != 2 || st.Total != 2 || st.Running {
		t.Fatalf("state %s, %d of %d, running %v", st.Word(), st.Done, st.Total, st.Running)
	}
}

// A session the scan leaves out (its project is a branch's folder, or
// it is on the skip list) is counted and named by reason in the dry run,
// never dropped in silence.
func TestTheDryRunSaysWhichChatsItLeftOut(t *testing.T) {
	home := t.TempDir()
	writeLines(t, filepath.Join(home, ".claude", "projects", "-work-proj", "s1.jsonl"),
		claudeLine("user", "u1", "2026-11-10T09:00:00.000Z", `"routed ask"`, ""))
	writeLines(t, filepath.Join(home, ".claude", "projects", "-other", "s2.jsonl"),
		strings.Replace(strings.Replace(claudeLine("user", "v1", "2026-11-10T09:00:00.000Z", `"kept ask"`, ""), `"s1"`, `"s2"`, 1), "/work/proj", "/work/other", 1))
	data := t.TempDir()
	dir := filepath.Join(data, "pando", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SetBranchFolder(dir, "trefoil", "/work/proj"); err != nil {
		t.Fatal(err)
	}
	// coppice steward import is RunImport: it leaves out a branch's routed
	// folders, which daisugi pando import logs into the store.
	t.Setenv("HOME", home)
	var out, errw strings.Builder
	if code := RunImport(dir, nil, ImportFlags{From: "claude", Dry: true}, false, &out, &errw); code != 0 {
		t.Fatalf("%d %q", code, errw.String())
	}
	want := "past chats: 1 (about 1 message)\n  claude: 1 chat, 1 message\nleft out: 1 chat in a branch's folder (it logs into its branch)\n"
	if !strings.HasPrefix(out.String(), want) {
		t.Fatalf("got %q\nwant prefix %q", out.String(), want)
	}
}

// An import that finds the store held for a moment (a follow cycle) waits
// for it and logs at once, in place of leaving everything queued.
func TestImportWaitsForABriefHolder(t *testing.T) {
	home := t.TempDir()
	writeLines(t, filepath.Join(home, ".claude", "projects", "-work-proj", "s1.jsonl"),
		claudeLine("user", "u1", "2026-11-10T09:00:00.000Z", `"an old ask"`, ""))
	data := t.TempDir()
	dir := filepath.Join(data, "pando", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	let := holdLock(t, dir)
	LockWait = 5 * time.Second // the holder lets go after 300 ms
	go func() { time.Sleep(300 * time.Millisecond); let() }()
	var out, errw strings.Builder
	env := CLIEnv{Out: &out, Err: &errw, Now: newClock().now, Home: home}
	if code := Run([]string{"import", "--from", "claude", "--data-dir", data}, env); code != 0 || !strings.Contains(out.String(), "logged: 1 message") {
		t.Fatalf("%d %q %q", code, out.String(), errw.String())
	}
}

// The store nearly always has nodes waiting for a model
// (built by the 02:00 tend, or waiting for a retry). An import logs anyway:
// logging calls no model, and prioritize still builds live nodes before
// import nodes.
func TestAnImportLogsWhileNodesWaitForAModel(t *testing.T) {
	home := t.TempDir()
	writeLines(t, filepath.Join(home, ".claude", "projects", "p", "s.jsonl"),
		claudeLine("user", "u0", "2026-11-04T10:00:00.000Z", `"old ask"`, ""),
		claudeLine("assistant", "a0", "2026-11-04T10:00:05.000Z", `"old answer"`, ""))
	r := newImportRig(t, home)
	if _, err := r.c.Append(ctx, KindUser, "LIVE "+strings.Repeat("x", 700)); err != nil {
		t.Fatal(err)
	}
	if r.c.Pending() == 0 {
		t.Fatal("the live node should wait for the model")
	}
	before := r.c.Count()
	r.accept(ImportOpts{})
	if got := r.c.Count() - before; got != 2 {
		t.Fatalf("logged %d of the 2 messages", got)
	}
	if len(r.sum.calls) != 0 {
		t.Fatalf("logging called the model: %v", r.sum.calls)
	}
	r.pump(nil)
	if len(r.sum.calls) == 0 || !strings.HasPrefix(r.sum.calls[0], "c:user:LIVE") {
		t.Fatalf("calls %v: the live node must still come first", r.sum.calls)
	}
}
