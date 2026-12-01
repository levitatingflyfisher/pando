package pando

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Dir(filepath.Dir(wd))
}

func TestAgentsMdCompactAndClean(t *testing.T) {
	p := filepath.Join(repoRoot(t), "AGENTS.md")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("AGENTS.md must exist at repo root: %v", err)
	}
	if len(data) > 8192 {
		t.Fatalf("AGENTS.md is %d bytes (cap 8192); keep deep reference outside root AGENTS.md", len(data))
	}
	if strings.Contains(string(data), "\u2014") {
		t.Fatalf("AGENTS.md contains Unicode em-dash U+2014; use plain punctuation")
	}
}

func TestNoPystrPackageAndZeroThirdPartyDeps(t *testing.T) {
	root := repoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "internal", "pystr")); !os.IsNotExist(err) {
		t.Fatalf("internal/pystr must not exist: match spec-level behavior in pure Go without CPython quirk emulation")
	}
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(goMod), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "require") {
			t.Fatalf("go.mod must remain strictly Go standard library only; found %q", trimmed)
		}
	}
}
