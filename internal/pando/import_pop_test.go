package pando

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// "done, 55 of 55" after 1,501 were queued. A session whose
// messages the store already held was popped with nothing logged, and
// the total shrank, so the status said nothing of where they were. The status must account for every queued
// message: logged now, already in the store, or left out (and why).
func TestAPoppedSessionIsAccountedForNotDroppedFromTheTotal(t *testing.T) {
	home := t.TempDir()
	big := filepath.Join(home, ".claude", "projects", "p", "big.jsonl")
	writeLines(t, big,
		strings.Replace(claudeLine("user", "b1", "2026-11-04T10:00:00.000Z", `"one"`, ""), `"s1"`, `"bigsess"`, 1),
		strings.Replace(claudeLine("user", "b2", "2026-11-04T10:00:01.000Z", `"two"`, ""), `"s1"`, `"bigsess"`, 1),
		strings.Replace(claudeLine("user", "b3", "2026-11-04T10:00:02.000Z", `"three"`, ""), `"s1"`, `"bigsess"`, 1))
	writeLines(t, filepath.Join(home, ".claude", "projects", "q", "small.jsonl"),
		strings.Replace(claudeLine("user", "s1m", "2026-11-04T09:00:00.000Z", `"small"`, ""), `"s1"`, `"smallsess"`, 1))
	dir := filepath.Join(t.TempDir(), "pando", "work")
	os.MkdirAll(dir, 0o700)
	o := ImportOpts{From: "claude"}
	ss := Scan(home, o, ImportState{}, nil)
	// After the scan, before the import logs it, another writer logs the
	// big session.
	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	r, err := readSession(big, SrcClaude, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range r.msgs {
		if _, err := c.AppendImported(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	c.Close()
	if _, err := ImportNow(context.Background(), Config{Dir: dir}, o, ss, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := ReadImportState(dir)
	if st.Total != 4 || st.Done != 1 || st.Had != 3 || st.Left != 0 {
		t.Fatalf("total %d, done %d, had %d, left %d: every queued message must be accounted for", st.Total, st.Done, st.Had, st.Left)
	}
	if got := st.Progress(); got != "4 of 4 messages: 1 logged, 3 already in the store" {
		t.Fatalf("progress %q", got)
	}
}

// A session left out when it is fed (here: on the skip list by then) is
// counted as left out, never as done.
func TestASessionLeftOutAtFeedTimeIsCountedAsLeftOut(t *testing.T) {
	home := t.TempDir()
	writeLines(t, filepath.Join(home, ".claude", "projects", "p", "big.jsonl"),
		strings.Replace(claudeLine("user", "b1", "2026-11-04T10:00:00.000Z", `"one"`, ""), `"s1"`, `"bigsess"`, 1),
		strings.Replace(claudeLine("user", "b2", "2026-11-04T10:00:01.000Z", `"two"`, ""), `"s1"`, `"bigsess"`, 1))
	dir := filepath.Join(t.TempDir(), "pando", "work")
	os.MkdirAll(dir, 0o700)
	o := ImportOpts{From: "claude"}
	ss := Scan(home, o, ImportState{}, nil)
	os.WriteFile(SkipListPath(dir), []byte("bigsess\n"), 0o600)
	if _, err := ImportNow(context.Background(), Config{Dir: dir}, o, ss, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := ReadImportState(dir)
	if st.Total != 2 || st.Done != 0 || st.Left != 2 {
		t.Fatalf("total %d, done %d, left %d", st.Total, st.Done, st.Left)
	}
	if got := st.Progress(); got != "0 of 2 messages: 2 left out (skipped or unreadable when their turn came)" {
		t.Fatalf("progress %q", got)
	}
}

// The scan names a transcript it could not read, never drops it in silence.
func TestTheScanNamesATranscriptItCouldNotRead(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, ".claude", "projects", "p", "locked.jsonl")
	writeLines(t, p, claudeLine("user", "x1", "2026-11-04T10:00:00.000Z", `"x"`, ""))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(p, 0o600) })
	if f, err := os.Open(p); err == nil {
		f.Close()
		t.Skip("running as a user who reads mode-0 files")
	}
	lo := &LeftOut{}
	Scan(home, ImportOpts{From: "claude", LeftOut: lo}, ImportState{}, nil)
	if lo.Unread != 1 || !strings.Contains(lo.Describe(), "left out: 1 chat that could not be read") {
		t.Fatalf("%+v %q", lo, lo.Describe())
	}
}
