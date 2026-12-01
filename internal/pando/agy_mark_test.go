package pando

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var noTime time.Time

// A harness that runs agy for its own work (a benchmark) writes the hash of
// each request to <brain>/.transcript-skip before agy starts. The agy
// source never logs a conversation whose first request has a listed hash,
// from its first poll: the line is there before the transcript is.
func TestAgySourceSkipsAMarkedRequest(t *testing.T) {
	brain := t.TempDir()
	store := filepath.Join(t.TempDir(), "pando", "work")
	ask := "You are answering items on a written knowledge assessment.\n\nQ1. Which?\nA) x\nB) y"
	// agy wraps the request and adds its own metadata; the line in the
	// file is the request as the harness sent it.
	mark := AgyRequestKey(ask)
	if !strings.HasPrefix(mark, "sha256:") || len(mark) != len("sha256:")+64 {
		t.Fatalf("key %q", mark)
	}
	if err := os.WriteFile(filepath.Join(brain, AgyMarkFile), []byte("# a comment\n"+mark+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAgyTranscript(t, brain, "bench-1",
		agyJSONLine(t, map[string]any{"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-24T00:00:00Z",
			"content": "<USER_REQUEST>\r\n" + strings.ReplaceAll(ask, "\n", "\r\n") + "  \n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: now.\n</ADDITIONAL_METADATA>"}),
		agyJSONLine(t, map[string]any{"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-24T00:00:02Z", "content": "ANSWER: B"}),
	)
	writeAgyTranscript(t, brain, "owner-1",
		agyJSONLine(t, map[string]any{"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-24T00:01:00Z",
			"content": "<USER_REQUEST>\nPlease fix the parser\n</USER_REQUEST>"}),
		agyJSONLine(t, map[string]any{"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": "2026-11-24T00:01:02Z", "content": "Fixed."}),
	)
	src := &AgySource{Root: brain}
	chats, msgs, err := src.ScanDry(context.Background(), noTime, nil, nil)
	if err != nil || chats != 1 || msgs != 2 {
		t.Fatalf("dry scan: %d chats %d msgs %v", chats, msgs, err)
	}
	c := openT(t, store, &fakeSummarizer{}, newClock(), nil)
	n, err := src.Poll(context.Background(), c, noTime)
	if err != nil || n != 2 {
		t.Fatalf("poll: %d %v", n, err)
	}
	// The benchmark's reply, appended later, is not logged either.
	p := filepath.Join(brain, "bench-1", ".system_generated", "logs", "transcript.jsonl")
	appendAgyRaw(t, p, agyJSONLine(t, map[string]any{"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": "2026-11-24T00:00:09Z", "content": "ANSWER: C"})+"\n")
	if n, err := src.Poll(context.Background(), c, noTime); err != nil || n != 0 {
		t.Fatalf("second poll: %d %v", n, err)
	}
	for i := int64(0); i < c.Count(); i++ {
		m, _ := c.Message(i)
		if strings.Contains(m.Text, "ANSWER") || strings.Contains(m.Text, "knowledge") {
			t.Fatalf("a marked chat was logged: %s", m.Text)
		}
	}
	// A request that is not listed is logged: the same words with one more
	// line are another request.
	writeAgyTranscript(t, brain, "owner-2",
		agyJSONLine(t, map[string]any{"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-24T00:02:00Z",
			"content": "<USER_REQUEST>\n" + ask + "\nC) z\n</USER_REQUEST>"}))
	if n, err := src.Poll(context.Background(), c, noTime); err != nil || n != 1 {
		t.Fatalf("an unlisted request: %d %v", n, err)
	}
}

// The key is the SHA-256 of the request with every run of white space made
// one space and the ends trimmed. A harness in another language computes the same
// key in Python; this pins the value both sides must give.
func TestAgyRequestKeyIsPinned(t *testing.T) {
	a := AgyRequestKey("  You are answering.\r\n\r\nQ1\tWhich?  ")
	b := AgyRequestKey("You are answering. Q1 Which?")
	if a != b {
		t.Fatalf("%s != %s", a, b)
	}
	if b != "sha256:df66a95a6a0f1aac389f06ec3d468fac1adcf4cd603005e6c34a58a5d27cbbea" {
		t.Fatalf("key: %s", b)
	}
	if got := AgyRequestKey("x"); got != "sha256:2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881" {
		t.Fatalf("key of x: %s", got)
	}
}
