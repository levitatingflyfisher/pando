package pando

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// lockProbe is a summarizer that, inside each model call and inside the
// admission, tries to take the store the way a hook does. A model call can wait
// minutes for the shared graphics card; a hook waits 3 s. So follow must
// hold no lock while admission is asked or the model runs (96
// hooks on 13 Nov were turned away with "another process has this pando
// store open").
type lockProbe struct {
	dir            string
	calls, blocked atomic.Int32
	admitBlocked   atomic.Int32
	during         func() // runs inside the call, once
}

func (p *lockProbe) probe(n *atomic.Int32) {
	c, err := Open(context.Background(), Config{Dir: p.dir})
	if errors.Is(err, ErrLocked) {
		n.Add(1)
		return
	}
	if err == nil {
		c.Close()
	}
}

func (p *lockProbe) Proceed(ctx context.Context) bool {
	p.probe(&p.admitBlocked)
	return true
}

func (p *lockProbe) Compress(_ context.Context, m Message, limit int) (string, error) {
	p.calls.Add(1)
	p.probe(&p.blocked)
	if p.during != nil {
		f := p.during
		p.during = nil
		f()
	}
	return "c " + clip(m.Text, 60), nil
}

func (p *lockProbe) Merge(_ context.Context, id NodeID, left, right string, limit int) (string, error) {
	p.calls.Add(1)
	p.probe(&p.blocked)
	return "m " + clip(left, 40) + " | " + clip(right, 40), nil
}

func TestFollowHoldsNoLockWhileTheModelRuns(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	writeTranscript(t, filepath.Join(proj, "s.jsonl"),
		liveLine("user", "u1", ts, bigText(300)),
		liveLine("assistant", "a1", ts, bigText(300)))
	p := &lockProbe{dir: dir}
	var log bytes.Buffer
	o := &FollowOpts{Dir: dir, Log: &log, Summarizer: p, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	for i := 0; i < 6; i++ {
		if _, _, _, err := FollowOnce(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if p.calls.Load() == 0 {
		t.Fatal("the model was never called")
	}
	if n := p.blocked.Load(); n != 0 {
		t.Fatalf("a hook was locked out during %d of %d model calls", n, p.calls.Load())
	}
	if n := p.admitBlocked.Load(); n != 0 {
		t.Fatalf("a hook was locked out while admission was asked (%d times)", n)
	}
	c, err := OpenReadOnly(dir)
	if err != nil || c.Pending() != 0 {
		t.Fatalf("pending %d, %v, log %q", c.Pending(), err, log.String())
	}
}

// A hook that saves while the model works must keep its messages, and the
// node the model was asked for must still be written once, with the line
// the model gave.
func TestAHookSavesDuringAModelCallAndTheNodeIsStillWritten(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	writeTranscript(t, tr, liveLine("user", "u1", ts, bigText(300)))
	p := &lockProbe{dir: dir}
	p.during = func() {
		writeTranscript(t, tr, liveLine("user", "u1", ts, bigText(300)), liveLine("assistant", "a1", ts, "said during the call"))
		RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	}
	o := &FollowOpts{Dir: dir, Summarizer: p, Sources: []Source{&ClaudeSource{Root: filepath.Dir(proj)}}}
	for i := 0; i < 6; i++ {
		if _, _, _, err := FollowOnce(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, HookLogName)); err == nil {
		b, _ := os.ReadFile(filepath.Join(dir, HookLogName))
		t.Fatalf("the hook logged an error: %s", b)
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 2 || c.Pending() != 0 {
		t.Fatalf("count %d pending %d", c.Count(), c.Pending())
	}
	n, ok := c.Node(NodeID{L: 0, I: 0})
	if !ok || n.Text[:2] != "c " {
		t.Fatalf("the first node is not the model's line: %+v %v", n, ok)
	}
}

// Every hook call adds one line to hook-usage.jsonl: the view given (and its
// bytes), a save (and how many messages), or a miss (and why).
func TestTheHookCountsViewsSavesAndMisses(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	writeTranscript(t, tr, liveLine("user", "u1", ts, "hello"), liveLine("assistant", "a1", ts, "hi"))
	ctx := context.Background()
	RunHook(ctx, dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	out := RunHook(ctx, dir, HookEvent{Event: "SessionStart"}, nil, nil)
	if out == "" {
		t.Fatal("no view")
	}
	let := holdLock(t, dir) // a writer stuck in a write
	RunHook(ctx, dir, HookEvent{Event: "UserPromptSubmit", TranscriptPath: tr}, nil, nil)
	let()

	b, err := os.ReadFile(filepath.Join(dir, HookUsageName))
	if err != nil {
		t.Fatal(err)
	}
	var lines []HookUsage
	for _, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var u HookUsage
		if err := json.Unmarshal(l, &u); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		lines = append(lines, u)
	}
	if len(lines) != 3 {
		t.Fatalf("lines %+v", lines)
	}
	if lines[0].Event != "Stop" || lines[0].Saved != 2 || lines[0].Miss != "" {
		t.Fatalf("save line %+v", lines[0])
	}
	if lines[1].Event != "SessionStart" || lines[1].ViewBytes == 0 || lines[1].Miss != "" {
		t.Fatalf("view line %+v", lines[1])
	}
	if lines[2].Event != "UserPromptSubmit" || lines[2].Miss != "locked" {
		t.Fatalf("miss line %+v", lines[2])
	}
	s := SummarizeHookUsage(lines)
	if s.Views != 1 || s.Saves != 1 || s.Misses != 1 || s.MissLocked != 1 || s.ViewBytes != lines[1].ViewBytes {
		t.Fatalf("summary %+v", s)
	}
}

func TestPandoUsagePrintsTheCounts(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	writeTranscript(t, tr, liveLine("user", "u1", ts, "hello"))
	RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	RunHook(context.Background(), dir, HookEvent{Event: "SessionStart"}, nil, nil)
	var out, errb bytes.Buffer
	data := filepath.Dir(filepath.Dir(dir))
	code := Run([]string{"usage", "--data-dir", data, "--json"}, CLIEnv{Out: &out, Err: &errb})
	if code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	var got map[string]int
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	if got["views"] != 1 || got["saves"] != 1 || got["messages_saved"] != 1 || got["misses"] != 0 || got["view_bytes_mean"] == 0 {
		t.Fatalf("%v", got)
	}
}

func TestPandoUsageSinceTakesADayLikeImport(t *testing.T) {
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	tr := filepath.Join(proj, "s.jsonl")
	writeTranscript(t, tr, liveLine("user", "u1", ts, "hello"))
	RunHook(context.Background(), dir, HookEvent{Event: "Stop", TranscriptPath: tr}, nil, nil)
	data := filepath.Dir(filepath.Dir(dir))
	var out, errb bytes.Buffer
	if code := Run([]string{"usage", "--data-dir", data, "--since", "2000-01-01"}, CLIEnv{Out: &out, Err: &errb}); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("saves:  1")) {
		t.Fatalf("%q", out.String())
	}
	out.Reset()
	if code := Run([]string{"usage", "--data-dir", data, "--since", "2999-01-01"}, CLIEnv{Out: &out, Err: &errb}); code != 0 || !bytes.Contains(out.Bytes(), []byte("saves:  0")) {
		t.Fatalf("code %d %q", code, out.String())
	}
	errb.Reset()
	if code := Run([]string{"usage", "--data-dir", data, "--since", "soon"}, CLIEnv{Out: &out, Err: &errb}); code != 2 || !bytes.Contains(errb.Bytes(), []byte("--since needs a date like 2026-03-01")) {
		t.Fatalf("code %d %q", code, errb.String())
	}
}
