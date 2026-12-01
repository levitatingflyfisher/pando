package pando

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The merges run once a night (the auto tend), so the
// local model loads once a day, not during work. `pando follow` logs only;
// it builds nodes with a model only when given --tend.
func TestFollowLogsOnlyAndBuildsNodesOnlyWithTend(t *testing.T) {
	for _, withTend := range []bool{false, true} {
		dir, proj := followFixture(t)
		ts := time.Now().UTC().Format(DateLayout)
		writeTranscript(t, filepath.Join(proj, "s.jsonl"), liveLine("user", "u1", ts, bigText(300)))
		fs := &fakeSummarizer{}
		var out, errw bytes.Buffer
		env := CLIEnv{Out: &out, Err: &errw, Now: time.Now, Home: filepath.Dir(filepath.Dir(proj)),
			Getenv:        func(string) string { return "" },
			NewSummarizer: func(string) (Summarizer, error) { return fs, nil }}
		args := []string{"follow", "--once", "--profile", "local", "--claude-dir", filepath.Dir(proj),
			"--data-dir", filepath.Dir(filepath.Dir(dir))}
		if withTend {
			args = append(args, "--tend")
		}
		if code := Run(args, env); code != 0 {
			t.Fatalf("tend %v: exit %d %q", withTend, code, errw.String())
		}
		if !strings.HasPrefix(out.String(), "logged: 1,") {
			t.Fatalf("tend %v: %q", withTend, out.String())
		}
		if withTend && fs.compress != 1 {
			t.Errorf("--tend built %d nodes, want 1", fs.compress)
		}
		if !withTend && fs.compress != 0 {
			t.Errorf("follow without --tend called the model %d times", fs.compress)
		}
		if !withTend && !strings.Contains(errw.String(), "built at night") {
			t.Errorf("follow did not say where the nodes are built: %q", errw.String())
		}
	}
}

// followOnceLog runs `follow --once` twice over one transcript with a node
// to build, and returns what it said on stderr. profile "" sets none.
func followOnceLog(t *testing.T, profile string) string {
	t.Helper()
	dir, proj := followFixture(t)
	ts := time.Now().UTC().Format(DateLayout)
	writeTranscript(t, filepath.Join(proj, "s.jsonl"), liveLine("user", "u1", ts, bigText(300)))
	var out, errw bytes.Buffer
	env := CLIEnv{Out: &out, Err: &errw, Now: time.Now, Home: filepath.Dir(filepath.Dir(proj)),
		Getenv:        func(string) string { return "" },
		NewSummarizer: func(string) (Summarizer, error) { return &fakeSummarizer{}, nil }}
	args := []string{"follow", "--once", "--claude-dir", filepath.Dir(proj), "--data-dir", filepath.Dir(filepath.Dir(dir))}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	if code := Run(args, env); code != 0 {
		t.Fatalf("exit %d %q", code, errw.String())
	}
	return errw.String()
}

// With a profile and no --tend, follow says once where the nodes are built,
// and never asks for a profile it has.
func TestFollowWithAProfileSaysTheNightBuildsTheNodes(t *testing.T) {
	log := followOnceLog(t, "local")
	want := "follow: logs only; summary nodes are built at night by the auto tend (pass --tend to build them now)\n"
	if strings.Count(log, want) != 1 {
		t.Errorf("want the night line once, got %q", log)
	}
	if strings.Contains(log, "wait for a profile") {
		t.Errorf("follow asked for a profile it has: %q", log)
	}
}

// With no profile, follow asks for one, and does not promise a night build
// that would wait for the same profile.
func TestFollowWithNoProfileAsksForOne(t *testing.T) {
	log := followOnceLog(t, "")
	if !strings.Contains(log, "summary nodes wait for a profile") {
		t.Errorf("no profile, and follow did not say so: %q", log)
	}
	if strings.Contains(log, "built at night") {
		t.Errorf("no profile, and follow promised the night: %q", log)
	}
}
