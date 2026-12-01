package pando

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hmsg(date, kind, who, chat, text string) Message {
	return Message{Date: date, Kind: kind, Who: who, Chat: chat, Text: text}
}

// The header is made from the source by rule, never by the model: the time
// span, the speakers, the chat, and the ids and dates the text names, each
// once, in the order they first appear.
func TestHeaderFromTheSource(t *testing.T) {
	msgs := []Message{
		hmsg("2026-11-12T21:00:05Z", KindUser, "", "1a2b3c4d-0000-4000-8000-00000000abcd",
			"merge ad687e9a and board-0241 by 2026-11-20; run cmd-0123456789abcdef. 1234567 is a count, deadbeefcafe is a word"),
		hmsg("2026-11-12T22:14:59Z", KindSteward, "", "1a2b3c4d-0000-4000-8000-00000000abcd",
			"done in d5c019c8, again ad687e9a; the session 1a2b3c4d-0000-4000-8000-00000000abcd is not an id; due 3 Dec"),
	}
	got := headerFrom(msgs)
	want := "[11-12 21:00–22:14 · user, steward · chat 1a2b3c4d · ad687e9a board-0241 2026-11-20 cmd-0123456789abcdef d5c019c8 3 Dec]"
	if got != want {
		t.Fatalf("\ngot  %s\nwant %s", got, want)
	}
}

func TestHeaderSpansDaysAndNamesThePerson(t *testing.T) {
	msgs := []Message{
		hmsg("2026-11-12T23:50:00Z", KindUser, "alice", "", "hi"),
		hmsg("2026-11-13T00:10:00Z", KindSteward, "", "", "ok"),
	}
	if got, want := headerFrom(msgs), "[11-12 23:50–11-13 00:10 · alice, steward]"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := headerFrom(msgs[:1]), "[11-12 23:50 · alice]"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Past the cap the header says how many more ids the source names.
func TestHeaderCapsItsIDs(t *testing.T) {
	var ids []string
	for i := 0; i < HeaderRefs+3; i++ {
		ids = append(ids, fmt.Sprintf("a%06d", i))
	}
	got := headerFrom([]Message{hmsg("2026-11-12T21:00:00Z", KindUser, "", "", strings.Join(ids, " "))})
	want := "[11-12 21:00 · user · " + strings.Join(ids[:HeaderRefs], " ") + " +3 more]"
	if got != want {
		t.Fatalf("\ngot  %s\nwant %s", got, want)
	}
}

// Built nodes carry the header beside their line. The model never sees a
// header: a merge gets the two lines alone. A parent's header is made
// again from every message under it.
func TestBuiltNodesCarryTheHeaderAndTheModelNeverSeesIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	clk := newClock()
	rec := &recordingSummarizer{}
	c := openT(t, dir, rec, clk, func(cfg *Config) { cfg.NodeBytes = 120 })
	for _, text := range []string{"first fix in ad687e9a " + bigText(30), "then board-0241 " + bigText(30)} {
		if _, err := c.Append(ctx, KindUser, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := tendCalls(ctx, c, rec, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	parent := NodeID{L: 1, I: 0}
	n, ok := c.Node(parent)
	if !ok {
		t.Fatal("the parent was not built")
	}
	if want := "[10-08 23:58 · user · ad687e9a board-0241]"; n.H != want {
		t.Fatalf("parent header %q, want %q", n.H, want)
	}
	if strings.Contains(n.Text, "[10-08") {
		t.Fatalf("the header is in the line itself: %q", n.Text)
	}
	for _, q := range rec.merges {
		if strings.Contains(q, "[10-08") {
			t.Fatalf("the model saw a header: %q", q)
		}
	}
	if !strings.Contains(c.Render(), "0+1|[10-08 23:58 · user · ad687e9a] c first fix") || n.Shown() != n.H+" "+n.Text {
		t.Fatalf("the view does not show the header: %s", c.Render())
	}
}

// A node built before headers has none. It reads, shows and is found as
// before, beside nodes that have one: nothing must be built again.
func TestOldNodesWithNoHeaderLiveBesideNewOnes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	clk := newClock()
	c := openT(t, dir, &fakeSummarizer{}, clk, nil)
	for _, w := range []string{"old words about ad687e9a", "and more"} {
		if _, err := c.Append(ctx, KindUser, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := tendCalls(ctx, c, &fakeSummarizer{}, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	c.Close()
	// Take the header off, as a node written before this change has none.
	tree, _ := filepath.Glob(filepath.Join(dir, "*", "tree", "*.jsonl"))
	if len(tree) == 0 {
		tree, _ = filepath.Glob(filepath.Join(dir, "tree", "*.jsonl"))
	}
	if len(tree) != 1 {
		t.Fatalf("tree files %v", tree)
	}
	b, _ := os.ReadFile(tree[0])
	old := strings.Replace(string(b), `,"h":"[10-08 23:58 · user · ad687e9a]"`, "", 1)
	if old == string(b) {
		t.Fatalf("no header in %s", b)
	}
	os.WriteFile(tree[0], []byte(old), 0o600)
	clk.t = clk.t.Add(time.Hour)
	c2 := openT(t, dir, &fakeSummarizer{}, clk, nil)
	if _, err := c2.Append(ctx, KindUser, "new words about board-0241"); err != nil {
		t.Fatal(err)
	}
	if err := tendCalls(ctx, c2, &fakeSummarizer{}, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	old1, _ := c2.Node(NodeID{L: 1, I: 0})
	if old1.H != "" || old1.Shown() != old1.Text || old1.Text != "old words about ad687e9a\nand more" {
		t.Fatalf("the old node does not read as before: %+v", old1)
	}
	if _, err := c2.Append(ctx, KindUser, "and the end"); err != nil {
		t.Fatal(err)
	}
	if err := tendCalls(ctx, c2, &fakeSummarizer{}, 0, &tendRun{}); err != nil {
		t.Fatal(err)
	}
	new1, _ := c2.Node(NodeID{L: 1, I: 1})
	if new1.H != "[10-09 00:58 · user · board-0241]" {
		t.Fatalf("the new node has no header: %+v", new1)
	}
	text, err := c2.Zoom(0, 4)
	if err != nil || !strings.Contains(text, "0+2|old words about ad687e9a and more\n") ||
		!strings.Contains(text, "2+2|[10-09 00:58 · user · board-0241] new words") {
		t.Fatalf("zoom: %q %v", text, err)
	}
	c2.Close()
	hits, _, err := RecallTreeSearched(dir, "board-0241", 8)
	if err != nil || len(hits) == 0 {
		t.Fatalf("recall: %v %v", hits, err)
	}
}

// The prompts ask for what happened and what was decided; the header
// carries the time and the ids, so the model is not asked for them.
func TestThePromptsLeaveTheIDsAndDatesToTheHeader(t *testing.T) {
	for _, p := range []string{promptCompress, promptMerge} {
		if !strings.Contains(p, "header") || strings.Contains(p, "names, paths, numbers") {
			t.Fatalf("prompt:\n%s", p)
		}
	}
	_, q := compressQuestion(Message{Kind: KindUser, Date: "2026-11-12T21:00:05Z", Size: 9, Text: "x"}, 100)
	if strings.Contains(q, "2026-11-12") {
		t.Fatalf("the question still sends the date: %q", q)
	}
}

// recordingSummarizer is a fake that keeps every merge question it got.
type recordingSummarizer struct {
	fakeSummarizer
	merges []string
}

func (r *recordingSummarizer) Merge(c context.Context, id NodeID, left, right string, limit int) (string, error) {
	r.merges = append(r.merges, left+"\n"+right)
	return "merged line", nil
}

// The prompts ask for three things only: what happened, what was decided,
// what is still open. The speaker-tag rule stays: it is the O42 guard that
// keeps who spoke (a note or another harness never reads as the owner),
// and the header's speakers do not carry the harness.
func TestThePromptsAskOnlyWhatHappenedWasDecidedAndIsOpen(t *testing.T) {
	for _, p := range []string{promptCompress, promptMerge} {
		if !strings.Contains(p, "Say only what happened, what was decided and what is still open.") ||
			!strings.Contains(p, SpeakerTagRule) {
			t.Fatalf("prompt:\n%s", p)
		}
	}
}
