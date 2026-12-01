package pando

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fullLines makes lines of n bytes, so two of them never join into one
// node and their parent needs the model.
type fullLines struct{ n int }

func (f fullLines) Compress(_ context.Context, m Message, limit int) (string, error) {
	return strings.Repeat("c", f.n), nil
}

func (f fullLines) Merge(_ context.Context, _ NodeID, l, r string, limit int) (string, error) {
	return strings.Repeat("m", f.n), nil
}

// pendingFixture is a store with two built leaves whose parent waits for
// the model, two leaves that wait, and a branch with one waiting leaf.
func pendingFixture(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	store = seedStore(t, data, "work", "alpha "+bigText(300), "bravo "+bigText(300), "charlie "+bigText(300), "delta "+bigText(300))
	c, err := Open(ctx, Config{Dir: store, Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := Tend(ctx, c, fullLines{300}, 2); err != nil || n != 2 {
		t.Fatalf("built %d %v", n, err)
	}
	c.Close()
	d, err := EnsureBranch(store, "trefoil", newClock().now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, Config{Dir: d, Now: newClock().now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Append(ctx, KindUser, "echo "+bigText(300)); err != nil {
		t.Fatal(err)
	}
	b.Close()
	return data, store
}

// snapshot is every file under dir and its bytes.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		out[p] = string(b)
		return nil
	})
	return out
}

func TestPendingWithoutExportPrintsCounts(t *testing.T) {
	data, _ := pendingFixture(t)
	code, stdout, stderr := cli(t, "", "pending", "--data-dir", data)
	if code != 0 {
		t.Fatal(stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if !strings.Contains(stdout, "branches/trefoil/") || strings.Contains(stdout, "word") {
		t.Fatalf("%q", stdout)
	}
}

// The export of the summarizer's questions is gone: nothing read it once
// tend --trial asked the profile itself, and it wrote chat text to disk.
// Its flags are unknown options now, and nothing is written.
func TestPendingExportIsGone(t *testing.T) {
	data, _ := pendingFixture(t)
	out := filepath.Join(t.TempDir(), "x")
	for _, args := range [][]string{{"pending", "--export", out}, {"pending", "--n", "3"}} {
		code, _, stderr := cli(t, "", append(args, "--data-dir", data)...)
		if code != 2 || !strings.Contains(stderr, "No such option: "+args[1]) {
			t.Fatalf("%v: code %d %q", args, code, stderr)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("the export dir was made")
	}
}
