package pando

import (
	"fmt"
	"strings"
	"testing"
)

func lines(prefix string, n int) []string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("%s %d", prefix, i))
	}
	return out
}

// A long fenced block keeps its first and last three lines.
func TestPrePassCutsALongFencedBlock(t *testing.T) {
	src := "here is the output:\n```\n" + strings.Join(lines("out line", 20), "\n") + "\n```\nso it failed"
	got := prePass(src)
	want := "here is the output:\n```\nout line 1\nout line 2\nout line 3\n[14 lines cut]\nout line 18\nout line 19\nout line 20\n```\nso it failed"
	if got != want {
		t.Fatalf("\ngot  %q\nwant %q", got, want)
	}
}

// A pasted log, lines that start with a time or a level, is cut the same way.
func TestPrePassCutsAPastedLog(t *testing.T) {
	var log []string
	for i := 0; i < 15; i++ {
		log = append(log, fmt.Sprintf("2026-11-20T03:%02d:00Z INFO step %d done", i, i))
	}
	src := "the night log:\n" + strings.Join(log, "\n") + "\nall green"
	got := prePass(src)
	if !strings.Contains(got, "[9 lines cut]") || !strings.HasPrefix(got, "the night log:\n2026-11-20T03:00:00Z INFO step 0 done\n") ||
		!strings.HasSuffix(got, "2026-11-20T03:14:00Z INFO step 14 done\nall green") {
		t.Fatalf("%q", got)
	}
}

// A long line said again in the same message is cut; short lines stay.
func TestPrePassCutsRepeatedBoilerplate(t *testing.T) {
	boiler := "Reply with the line and nothing else, as before."
	src := strings.Join([]string{"first", boiler, "ok", boiler, boiler, "ok", "end"}, "\n")
	got := prePass(src)
	want := strings.Join([]string{"first", boiler, "ok", "[2 repeated lines cut]", "ok", "end"}, "\n")
	if got != want {
		t.Fatalf("\ngot  %q\nwant %q", got, want)
	}
}

// Prose, and a short block, are left as they are.
func TestPrePassLeavesProseAlone(t *testing.T) {
	src := "We chose sqlite.\n```\na\nb\n```\n" + strings.Join(lines("a plain sentence number", 30), "\n")
	if got := prePass(src); got != src {
		t.Fatalf("%q", got)
	}
}

// The model reads the cut text; a fallback clips the whole source.
func TestTheCompressQuestionReadsTheCutSource(t *testing.T) {
	src := "see:\n```\n" + strings.Join(lines("out line", 20), "\n") + "\n```"
	_, q := compressQuestion(Message{Kind: KindUser, Text: src, Size: len(src)}, 200)
	if !strings.Contains(q, "[14 lines cut]") || strings.Contains(q, "out line 10\n") {
		t.Fatalf("%q", q)
	}
}
