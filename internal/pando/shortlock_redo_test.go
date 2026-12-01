package pando

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// lockGrabber is a summarizer whose first call takes the store's lock and
// keeps it: another writer is in the middle of a write when the redo's line
// is ready.
type lockGrabber struct {
	dir  string
	held *os.File
}

func (g *lockGrabber) grab() {
	if g.held == nil {
		f, err := lockDir(filepath.Join(g.dir, "lock"))
		if err == nil {
			g.held = f
		}
	}
}

func (g *lockGrabber) Compress(_ context.Context, m Message, limit int) (string, error) {
	g.grab()
	return "again " + clip(m.Text, 40), nil
}

func (g *lockGrabber) Merge(_ context.Context, id NodeID, left, right string, limit int) (string, error) {
	g.grab()
	return "again " + clip(left, 20), nil
}

// A redo writes its new line under the store's lock, like every write: not
// while another writer holds it (found by the Rust port's review).
func TestARedoLineWaitsForTheStoresLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 2; i++ {
		if _, err := c.Append(context.Background(), KindUser, bigText(300)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Tend(context.Background(), c, &fakeSummarizer{}, 0); err != nil || c.Pending() != 0 {
		t.Fatalf("tend: %v, pending %d", err, c.Pending())
	}
	treeLines := func() int {
		n := 0
		ents, _ := os.ReadDir(filepath.Join(dir, "tree"))
		for _, e := range ents {
			if filepath.Ext(e.Name()) != ".jsonl" {
				continue
			}
			data, _ := os.ReadFile(filepath.Join(dir, "tree", e.Name()))
			n += len(splitLines(data))
		}
		return n
	}
	before := treeLines()
	old := LockWait
	LockWait = 100 * time.Millisecond
	defer func() { LockWait = old }()
	g := &lockGrabber{dir: dir}
	defer func() {
		if g.held != nil {
			g.held.Close()
		}
	}()
	err = redoCalls(context.Background(), c, g, RedoSet{FromLevel: 0, HasLevel: true}, 0, &tendRun{})
	if g.held == nil {
		t.Fatal("the summarizer never took the lock")
	}
	if after := treeLines(); after != before {
		t.Fatalf("a redo wrote %d tree lines while another writer held the lock (err %v)", after-before, err)
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("redo = %v, want ErrLocked past a stuck writer", err)
	}
}
