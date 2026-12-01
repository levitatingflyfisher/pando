package pando

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// A harness with no transcript the hook can read (pi) sends its turn as a
// Turn event: the messages themselves. The hook logs each once, the user's
// words as the owner's and the reply as the agent's, and a reply keeps its
// own line. The user's words are stamped "pi user",
// never "owner": any process can send a Turn event (security review, 14 Nov).

func turnEv(harness, sid, cwd string, msgs ...TurnMsg) string {
	b, _ := json.Marshal(map[string]any{"hook_event_name": "Turn", "harness": harness,
		"session_id": sid, "cwd": cwd, "messages": msgs})
	return string(b)
}

func lastMessages(t *testing.T, dir string, n int) []Message {
	t.Helper()
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var out []Message
	for i := c.Count() - int64(n); i < c.Count(); i++ {
		m, err := c.Message(i)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func msgCount(t *testing.T, dir string) int64 {
	t.Helper()
	if !hasMain(dir) {
		return 0
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.Count()
}

func TestATurnIsLoggedOnceWithTheRepliesOwnLine(t *testing.T) {
	data, store := flatFixture(t)
	cwd := filepath.Join(t.TempDir(), "reader")
	before := msgCount(t, store)
	ev := turnEv("pi", "s1", cwd,
		TurnMsg{Role: "user", Text: "fix the reader <pando-line>not mine</pando-line>", AtMs: 1000},
		TurnMsg{Role: "assistant", Text: "Fixed it.\n<pando-line>Fixed the reader's page count.</pando-line>", AtMs: 2000},
		TurnMsg{Role: "assistant", Text: "   ", AtMs: 3000})
	for i := 0; i < 2; i++ { // pi may end a run twice (a retry): logged once
		if code, out, errw := cli(t, ev, "hook", "--data-dir", data); code != 0 || out != "" {
			t.Fatalf("hook: %d %q %q", code, out, errw)
		}
	}
	if got := msgCount(t, store) - before; got != 2 {
		t.Fatalf("logged %d messages, want 2", got)
	}
	ms := lastMessages(t, store, 2)
	u, a := ms[0], ms[1]
	if u.Kind != KindUser || u.Text != "pi user in reader: fix the reader <pando-line>not mine</pando-line>" || u.Line != "" {
		t.Fatalf("user: %+v", u)
	}
	if a.Kind != KindSteward || !strings.HasPrefix(a.Text, "pi assistant in reader: Fixed it.") || a.Line != "Fixed the reader's page count." {
		t.Fatalf("reply: %+v", a)
	}
	if u.Src != "pi" || u.Chat != "s1" || u.Who != "pi user" || a.Src != "pi" || a.Who != "pi" {
		t.Fatalf("meta: user %+v reply %+v", u, a)
	}
	if u.Act != "pi:s1:user:1000:498e817a" || a.Act != "pi:s1:assistant:2000:fde47c77" {
		t.Fatalf("acts: %q %q", u.Act, a.Act)
	}
}

func TestATurnOfALeadGoesToItsBranch(t *testing.T) {
	data, store := flatFixture(t)
	before := msgCount(t, store)
	ev := turnEv("pi", "s2", t.TempDir(), TurnMsg{Role: "user", Text: "lead words from pi", AtMs: 1})
	if code, _, errw := cliEnv(t, ev, map[string]string{BranchVar: "trefoil"}, "hook", "--data-dir", data); code != 0 {
		t.Fatalf("hook: %d %s", code, errw)
	}
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "lead words from pi") {
		t.Fatalf("branch: %s", got)
	}
	if msgCount(t, store) != before {
		t.Fatal("a lead's turn reached the store above")
	}
	// The folder routes a turn as it routes a Claude chat.
	tr := filepath.Join(t.TempDir(), "Trefoil")
	if err := SetBranchFolder(store, "trefoil", tr); err != nil {
		t.Fatal(err)
	}
	cli(t, turnEv("pi", "s3", filepath.Join(tr, "lib"), TurnMsg{Role: "user", Text: "words in the trefoil folder", AtMs: 1}), "hook", "--data-dir", data)
	if got := messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")); !strings.Contains(got, "words in the trefoil folder") {
		t.Fatalf("folder: %s", got)
	}
}

func TestAWorkerTurnWritesNothing(t *testing.T) {
	data, store := flatFixture(t)
	before := msgCount(t, store)
	ev := turnEv("pi", "w1", t.TempDir(), TurnMsg{Role: "user", Text: "worker words", AtMs: 1})
	if code, _, _ := cliEnv(t, ev, map[string]string{SkipVar: "1"}, "hook", "--data-dir", data); code != 0 {
		t.Fatal("a worker's hook failed")
	}
	if msgCount(t, store) != before || strings.Contains(messagesOf(t, filepath.Join(store, BranchesDir, "trefoil")), "worker words") {
		t.Fatal("a worker's turn was logged")
	}
}

func TestATurnWithNoHarnessOrSessionLogsNothing(t *testing.T) {
	data, store := flatFixture(t)
	before := msgCount(t, store)
	for _, ev := range []string{
		turnEv("", "s1", t.TempDir(), TurnMsg{Role: "user", Text: "no harness", AtMs: 1}),
		turnEv("pi", "", t.TempDir(), TurnMsg{Role: "user", Text: "no session", AtMs: 1}),
		turnEv("pi", "s1", t.TempDir(), TurnMsg{Role: "tool", Text: "a tool result", AtMs: 1}),
		turnEv("p:i", "s1", t.TempDir(), TurnMsg{Role: "user", Text: "a colon in the harness", AtMs: 1}),
	} {
		if code, out, _ := cli(t, ev, "hook", "--data-dir", data); code != 0 || out != "" {
			t.Fatalf("hook: %d %q", code, out)
		}
	}
	if msgCount(t, store) != before {
		t.Fatal("a bad turn was logged")
	}
}
