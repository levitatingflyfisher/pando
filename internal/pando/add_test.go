package pando

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// The pure steward writes one summary line per event into the memory
// (Add). The same act twice logs once, so a runner that crashed after the
// write and ran the event again leaves one line.
func TestAddLogsTheStewardsLineOnceAndKeepsItAsTheNodeLine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "work")
	ctx := context.Background()
	if err := Add(ctx, dir, "steward:ev-1", "told the Trefoil lead to ship 1a2b3c4d; ledger th-3 closed"); err != nil {
		t.Fatal(err)
	}
	if err := Add(ctx, dir, "steward:ev-1", "told the Trefoil lead to ship 1a2b3c4d; ledger th-3 closed"); err != nil {
		t.Fatal(err)
	}
	c, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Count() != 1 {
		t.Fatalf("count %d, want 1", c.Count())
	}
	m, _ := c.Message(0)
	if m.Kind != KindSteward || m.Src != "steward" || m.Line != "told the Trefoil lead to ship 1a2b3c4d; ledger th-3 closed" ||
		!strings.HasPrefix(m.Text, "steward: ") || m.Act != "steward:ev-1" {
		t.Fatalf("message: %+v", m)
	}
}

func TestAddRefusesAnEmptyLineAndAnEmptyAct(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "work")
	if err := Add(context.Background(), dir, "steward:ev-2", "  "); err == nil {
		t.Fatal("an empty line was taken")
	}
	if err := Add(context.Background(), dir, "", "a line"); err == nil {
		t.Fatal("an empty act was taken")
	}
}

// Writes take a short lock: an add while another writer has
// the store open goes in, and both see it.
func TestAddSharesTheStoreWithAnOpenWriter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "work")
	ctx := context.Background()
	held, err := Open(ctx, Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := Add(ctx, dir, "steward:ev-3", "a line"); err != nil {
		t.Fatal(err)
	}
	if _, err := held.Append(ctx, KindUser, "after the add"); err != nil {
		t.Fatal(err)
	}
	if held.Count() != 2 {
		t.Fatalf("the open writer sees %d messages, want 2", held.Count())
	}
}
