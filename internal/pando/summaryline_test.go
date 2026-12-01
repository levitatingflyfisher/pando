package pando

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The owner's way: the model that is talking writes the
// bottom line for its own reply, so no model loads to summarize it. The
// reply ends with <pando-line>...</pando-line>; the hook keeps the line on
// the message, and the reply's node is that line, with no model call.

func TestAReplysOwnLineIsItsNodeWithNoModelCall(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	reply := bigText(300) + "\n\n<pando-line>Fixed the import queue; 3 tests added.</pando-line>"
	writeTranscript(t, tr, liveLine("user", "u1", ts, "fix it"), liveLine("assistant", "a1", ts, reply))
	RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Message(1)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "claude assistant in proj: "+reply {
		t.Fatalf("the reply was not kept word for word: %q", m.Text)
	}
	if m.Line != "Fixed the import queue; 3 tests added." {
		t.Fatalf("line = %q", m.Line)
	}
	w, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fs := &fakeSummarizer{}
	if _, err := Tend(context.Background(), w, fs, 0); err != nil {
		t.Fatal(err)
	}
	if fs.compress != 0 {
		t.Fatalf("the model was asked to compress %d times", fs.compress)
	}
	n, ok := w.Node(NodeID{L: 0, I: 1})
	if !ok || n.Text != "Fixed the import queue; 3 tests added." {
		t.Fatalf("node 1 = %+v %v", n, ok)
	}
}

func TestAReplyWithNoLineOrALongOneStillGoesToTheModel(t *testing.T) {
	for name, tail := range map[string]string{
		"no line":         "",
		"a line too long": "\n<pando-line>" + strings.Repeat("x", DefaultNodeBytes+1) + "</pando-line>",
	} {
		dir, proj := followFixture(t)
		ts := time.Now().UTC().Format(DateLayout)
		tr := filepath.Join(proj, "s.jsonl")
		writeTranscript(t, tr, liveLine("assistant", "a1", ts, bigText(300)+tail))
		RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
		w, err := Open(context.Background(), Config{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		fs := &fakeSummarizer{}
		if _, err := Tend(context.Background(), w, fs, 0); err != nil {
			t.Fatal(err)
		}
		w.Close()
		if fs.compress != 1 {
			t.Errorf("%s: compress calls %d, want 1", name, fs.compress)
		}
	}
}

// The hook's first context asks the agent for the line.
func TestTheSessionContextAsksForTheLine(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	writeTranscript(t, tr, liveLine("user", "u1", ts, "hello"))
	RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	out := RunHook(context.Background(), dir, HookEvent{Event: "SessionStart"}, nil, nil)
	var got struct {
		H struct {
			Ctx string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || !strings.Contains(got.H.Ctx, "<pando-line>") {
		t.Fatalf("SessionStart context: %v %q", err, out)
	}
}

// `daisugi pando context` is how Hermes, pi and OpenCode get the memory:
// the ask is in the view itself, once.
func TestTheViewContextAsksForTheLineOnce(t *testing.T) {
	c, err := Open(context.Background(), Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Append(context.Background(), KindUser, "hello"); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(c.ViewContext(), lineOpen); n != 1 {
		t.Fatalf("the ask is in the view %d times", n)
	}
}

// An import keeps a reply's own line too (pi, OpenCode, Codex and Claude
// sessions logged by `daisugi pando import`); a user's words never carry one.
func TestAnImportKeepsAReplysOwnLine(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, ".claude", "projects", "-work-proj")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC().Add(-time.Hour).Format(DateLayout)
	writeTranscript(t, filepath.Join(proj, "s9.jsonl"),
		liveLine("user", "u1", ts, "quote <pando-line>not mine</pando-line>"),
		liveLine("assistant", "a1", ts, "done <pando-line>Moved the backup to Sunday.</pando-line>"))
	r := newImportRig(t, home)
	r.accept(ImportOpts{})
	var lines []string
	for i := int64(0); i < r.c.Count(); i++ {
		m, _ := r.c.Message(i)
		lines = append(lines, m.Line)
	}
	if len(lines) != 2 || lines[0] != "" || lines[1] != "Moved the backup to Sunday." {
		t.Fatalf("lines = %q", lines)
	}
}
