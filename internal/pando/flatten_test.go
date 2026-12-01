package pando

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// oldStore lays out a store in the old shape, as round 8b wrote it:
//
//	work                    2 messages
//	  branch.sessions       dir routes, session lines, a root claim
//	  children/w1/          a worker's transcript
//	  branches/trefoil/     3 messages, children/t1/
//	    branches/ui/        1 message
//	      branches/deep/    2 messages
//	  branches/other/       1 message
func oldStore(t *testing.T) (data, store string) {
	t.Helper()
	data = t.TempDir()
	store = seedStore(t, data, "work", "root one", "root two")
	put := func(rel string, texts ...string) {
		d := filepath.Join(store, rel)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		c, err := Open(ctx, Config{Dir: d, Now: newClock().now})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range texts {
			if _, err := c.Append(ctx, KindUser, x); err != nil {
				t.Fatal(err)
			}
		}
		c.Close()
	}
	branch := func(rel, path string, texts ...string) {
		put(rel, texts...)
		b, _ := json.Marshal(BranchInfo{Path: path, Created: "2026-11-01T00:00:00Z", State: BranchOpen})
		if err := os.WriteFile(filepath.Join(store, rel, BranchFile), append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("children/w1", "a worker's line")
	branch("branches/trefoil", "trefoil", "t one", "t two", "t three")
	put("branches/trefoil/children/t1", "a trefoil worker's line")
	branch("branches/trefoil/branches/ui", "trefoil/ui", "ui one")
	branch("branches/trefoil/branches/ui/branches/deep", "trefoil/ui/deep", "deep one", "deep two")
	branch("branches/other", "other", "other one")
	routes := "dir:/home/u/code/Trefoil\ttrefoil\n" +
		"sess-1\ttrefoil\n" +
		"dir:/home/u/code/ui-a\ttrefoil/ui\n" +
		"dir:/home/u/code/ui-b\ttrefoil/ui\n" +
		"own-1\t-\n"
	if err := os.WriteFile(filepath.Join(store, "branch.sessions"), []byte(routes), 0o600); err != nil {
		t.Fatal(err)
	}
	return data, store
}

// treeOf lists every file under dir with its size, for a before and after.
func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		info, _ := d.Info()
		if d.IsDir() {
			out = append(out, rel+"/")
		} else {
			out = append(out, rel+" "+string(rune('0'+info.Size()%10)))
		}
		return nil
	})
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func TestFlattenMovesNestedBranchesWhole(t *testing.T) {
	data, store := oldStore(t)
	before := map[string]string{}
	for _, rel := range []string{"branches/trefoil/branches/ui", "branches/trefoil/branches/ui/branches/deep"} {
		b, _ := os.ReadFile(filepath.Join(store, rel, "main", "2026-10-08.jsonl"))
		before[rel] = string(b)
	}
	code, out, errs := cli(t, "", "flatten", "--data-dir", data)
	if code != 0 {
		t.Fatalf("flatten: %d %s %s", code, out, errs)
	}
	// The nested branches are top level now, their files byte for byte.
	for old, now := range map[string]string{"branches/trefoil/branches/ui": "branches/trefoil.ui", "branches/trefoil/branches/ui/branches/deep": "branches/trefoil.ui.deep"} {
		b, err := os.ReadFile(filepath.Join(store, now, "main", "2026-10-08.jsonl"))
		if err != nil || string(b) != before[old] {
			t.Errorf("%s -> %s: %v", old, now, err)
		}
		if _, err := os.Stat(filepath.Join(store, old)); err == nil {
			t.Errorf("%s is still there", old)
		}
	}
	if got := ListBranches(store); strings.Join(got, ",") != "other,trefoil,trefoil.ui,trefoil.ui.deep" {
		t.Fatalf("branches: %v", got)
	}
	// The worker transcripts and the session map are in the attic.
	attic := filepath.Join(store, "attic-2026-10-08")
	for _, p := range []string{"children/w1/main/2026-10-08.jsonl", "branches/trefoil/children/t1/main/2026-10-08.jsonl", "branch.sessions"} {
		if _, err := os.Stat(filepath.Join(attic, p)); err != nil {
			t.Errorf("not in the attic: %s", p)
		}
	}
	for _, p := range []string{"children", "branches/trefoil/children", "branch.sessions"} {
		if _, err := os.Stat(filepath.Join(store, p)); err == nil {
			t.Errorf("%s stayed", p)
		}
	}
	// A folder from a lone dir route; ui had two, so it is unset and named.
	if got := BranchFolder(store, "trefoil"); got != "/home/u/code/Trefoil" {
		t.Fatalf("trefoil folder: %q", got)
	}
	if got := BranchFolder(store, "trefoil.ui"); got != "" {
		t.Fatalf("ui folder: %q", got)
	}
	for _, want := range []string{"folder unset: trefoil.ui", "folder unset: other", "folder unset: trefoil.ui.deep",
		"(store)\t2", "trefoil\t3", "trefoil/ui\t1", "trefoil.ui\t1", "trefoil.ui.deep\t2", "other\t1", "counts match"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// The flat store reads: recall finds a moved branch, zoom opens it.
	_, rec, _ := cli(t, "", "recall", "deep two", "--data-dir", data)
	if !strings.Contains(rec, "trefoil.ui.deep:1+1") {
		t.Fatalf("recall: %s", rec)
	}
	code, z, _ := cli(t, "", "zoom", "1", "1", "--branch", "trefoil.ui.deep", "--data-dir", data)
	if code != 0 || !strings.Contains(z, "deep two") {
		t.Fatalf("zoom: %d %s", code, z)
	}
	// A second run finds nothing to move.
	code, out, _ = cli(t, "", "flatten", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "nothing to move") || !strings.Contains(out, "counts match") {
		t.Fatalf("second run: %d %s", code, out)
	}
}

func TestFlattenDryRunWritesNothing(t *testing.T) {
	data, store := oldStore(t)
	before := treeOf(t, filepath.Dir(store))
	code, out, errs := cli(t, "", "flatten", "--dry-run", "--data-dir", data)
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if after := treeOf(t, filepath.Dir(store)); after != before {
		t.Fatalf("a dry run wrote:\n%s\n---\n%s", before, after)
	}
	for _, want := range []string{"would move: branches/trefoil/branches/ui -> branches/trefoil.ui", "would set folder: trefoil /home/u/code/Trefoil",
		"would put aside: children", "nothing was changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestFlattenRefusesANameThatIsTaken(t *testing.T) {
	data, store := oldStore(t)
	if _, err := EnsureBranch(store, "trefoil.ui", nil); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, store)
	code, _, errs := cli(t, "", "flatten", "--data-dir", data)
	if code != 1 || !strings.Contains(errs, "trefoil.ui") {
		t.Fatalf("%d %s", code, errs)
	}
	if treeOf(t, store) != before {
		t.Fatal("a refused flatten wrote")
	}
}

func TestFlattenWaitsForNoWriter(t *testing.T) {
	data, store := oldStore(t)
	for _, d := range []string{store, filepath.Join(store, "branches/trefoil/branches/ui")} {
		let := holdLock(t, d)
		before := treeOf(t, store)
		code, _, errs := cli(t, "", "flatten", "--data-dir", data)
		let()
		if code != 1 || !strings.Contains(errs, "busy") {
			t.Fatalf("a held lock in %s: %d %s", d, code, errs)
		}
		if treeOf(t, store) != before {
			t.Fatal("a flatten that could not lock wrote")
		}
	}
}

func TestFlattenIsTheOwners(t *testing.T) {
	data, _ := oldStore(t)
	code, _, errs := cliEnv(t, "", map[string]string{BranchVar: "trefoil"}, "flatten", "--data-dir", data)
	if code != 1 || !strings.Contains(errs, "a branch of the memory") {
		t.Fatalf("%d %s", code, errs)
	}
}
