package pando

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestRepoProjectFirewall verifies that no private paths, sibling-project names,
// private persona names, internal IPs, or AI attribution markers leak into any
// tracked or untracked file in the repository.
func TestRepoProjectFirewall(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate caller path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	// Construct forbidden tokens via concatenation so this test file itself
	// contains none of the literal leak strings.
	forbidden := []string{
		"/home/" + "office",
		"trel" + "lis",
		"open" + "hea" + "rth",
		"gl" + "ean",
		"lan" + "tern",
		"omar" + "chy",
		"ban" + "to",
		"kita" + "yama",
		"ten" + "jin",
		"iro" + "ri",
		"kumi" + "ko",
		"100.93." + "154.31",
		"co-authored-" + "by:",
		"anti" + "gravity",
		"sto" + "ve",
		"hea" + "rth",
		"hea" + "rthdrop",
		"oh" + "c2",
		"oh_" + "courier",
		"hea" + "rthkey",
		"media" + "vault",
		"domo" + "voi",
	}

	var scanned int
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		lower := strings.ToLower(string(raw))
		rel, _ := filepath.Rel(repoRoot, path)
		for _, tok := range forbidden {
			if idx := strings.Index(lower, tok); idx >= 0 {
				line := 1 + strings.Count(lower[:idx], "\n")
				t.Errorf("firewall leak in %s:%d: matched forbidden token %q", rel, line, tok)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if scanned == 0 {
		t.Fatal("firewall scanned 0 files")
	}
}
