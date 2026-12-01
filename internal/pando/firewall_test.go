package pando

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// Universal hygiene patterns (always active, including in external CI).
// Brackets inside literals prevent this test file from matching itself.
var (
	reCoAuthoredBy = regexp.MustCompile(`(?i)\bco[-]authored[-]by:`)
	reHomePath     = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])/(?:home|Users)/([A-Za-z0-9._-]+)/`)
	reStringSplice = regexp.MustCompile("[\"'`]" + `(?:\s|//[^\n]*\n|#[^\n]*\n)*` + `(?:\+|\.\.?|&|~)?` + `(?:\s|//[^\n]*\n|#[^\n]*\n)*` + `[rbfuRBFU]{0,2}` + "[\"'`]")
)

// Synthetic placeholder usernames allowed solely inside *_test.go fixtures.
var syntheticTestUsers = map[string]bool{
	"u":       true,
	"user":    true,
	"old":     true,
	"new":     true,
	"olden":   true,
	"alice":   true,
	"bob":     true,
	"example": true,
	"test":    true,
}

type firewallTerm struct {
	lower  string
	re     *regexp.Regexp
	isWord bool
	label  string
}

type firewallAllow struct {
	termLower string
	prefix    string
	re        *regexp.Regexp
}

type firewallScanner struct {
	terms  []firewallTerm
	allows []firewallAllow
}

func resolveFirewallTermsPath() string {
	if env := strings.TrimSpace(os.Getenv("PANDO_FIREWALL_TERMS")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "opendaisugi", "firewall-terms.txt")
}

func loadFirewallScanner(path string) (*firewallScanner, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sc := &firewallScanner{}
	section := ""
	wordIdx := 0
	litIdx := 0

	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		switch section {
		case "word":
			wordIdx++
			pat, err := regexp.Compile(`(?i)\b` + regexp.QuoteMeta(line) + `\b`)
			if err != nil {
				return nil, fmt.Errorf("compile [word] entry %d: %w", wordIdx, err)
			}
			sc.terms = append(sc.terms, firewallTerm{
				lower:  strings.ToLower(line),
				re:     pat,
				isWord: true,
				label:  fmt.Sprintf("[word] entry %d", wordIdx),
			})
		case "literal":
			litIdx++
			pat, err := regexp.Compile(`(?i)` + regexp.QuoteMeta(line))
			if err != nil {
				return nil, fmt.Errorf("compile [literal] entry %d: %w", litIdx, err)
			}
			sc.terms = append(sc.terms, firewallTerm{
				lower:  strings.ToLower(line),
				re:     pat,
				isWord: false,
				label:  fmt.Sprintf("[literal] entry %d", litIdx),
			})
		case "allow":
			parts := strings.SplitN(line, "|", 3)
			if len(parts) != 3 {
				continue
			}
			rx, err := regexp.Compile(parts[2])
			if err != nil {
				return nil, fmt.Errorf("compile [allow] regex: %w", err)
			}
			sc.allows = append(sc.allows, firewallAllow{
				termLower: strings.ToLower(strings.TrimSpace(parts[0])),
				prefix:    strings.TrimSpace(parts[1]),
				re:        rx,
			})
		}
	}
	return sc, nil
}

func (sc *firewallScanner) isAllowed(rel, line, matched string) bool {
	low := strings.ToLower(matched)
	for _, a := range sc.allows {
		if a.termLower == low && strings.HasPrefix(rel, a.prefix) && a.re.MatchString(line) {
			return true
		}
	}
	return false
}

type joinMark struct {
	joinedPos int
	origPos   int
}

func joinSplitStrings(text string) (string, []joinMark) {
	locs := reStringSplice.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return text, nil
	}
	var b strings.Builder
	b.Grow(len(text))
	marks := make([]joinMark, 0, len(locs))
	at := 0
	for _, loc := range locs {
		if loc[0] < at {
			continue
		}
		b.WriteString(text[at:loc[0]])
		marks = append(marks, joinMark{joinedPos: b.Len(), origPos: loc[1]})
		at = loc[1]
	}
	b.WriteString(text[at:])
	return b.String(), marks
}

func lineAt(text string, offset int) string {
	start := strings.LastIndexByte(text[:offset], '\n') + 1
	end := strings.IndexByte(text[offset:], '\n')
	if end < 0 {
		return text[start:]
	}
	return text[start : offset+end]
}

func (sc *firewallScanner) scanText(rel, text string) []string {
	var hits []string
	low := strings.ToLower(text)
	for _, term := range sc.terms {
		if !strings.Contains(low, term.lower) {
			continue
		}
		for _, loc := range term.re.FindAllStringIndex(text, -1) {
			line := lineAt(text, loc[0])
			if term.isWord && sc.isAllowed(rel, line, text[loc[0]:loc[1]]) {
				continue
			}
			lineNo := 1 + strings.Count(text[:loc[0]], "\n")
			hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, lineNo, term.label))
		}
	}

	joined, marks := joinSplitStrings(text)
	if len(marks) > 0 {
		joinedLow := strings.ToLower(joined)
		for _, term := range sc.terms {
			if !strings.Contains(joinedLow, term.lower) {
				continue
			}
			for _, loc := range term.re.FindAllStringIndex(joined, -1) {
				origOffset := -1
				for _, m := range marks {
					if m.joinedPos > loc[0] && m.joinedPos < loc[1] {
						origOffset = m.origPos
						break
					}
				}
				if origOffset < 0 {
					continue
				}
				line := lineAt(text, origOffset)
				if term.isWord && sc.isAllowed(rel, line, joined[loc[0]:loc[1]]) {
					continue
				}
				lineNo := 1 + strings.Count(text[:origOffset], "\n")
				hits = append(hits, fmt.Sprintf("%s:%d: %s, split into string pieces", rel, lineNo, term.label))
			}
		}
	}
	return hits
}

func (sc *firewallScanner) maskPath(rel string) (string, []string) {
	shown := rel
	var pathHits []string
	for _, term := range sc.terms {
		if term.re.MatchString(rel) {
			shown = term.re.ReplaceAllString(shown, "***")
			pathHits = append(pathHits, fmt.Sprintf("%s in file path (%s)", term.label, shown))
		}
	}
	return shown, pathHits
}

func scanUniversalHygiene(rel, text string) []string {
	var hits []string
	isTestFile := strings.HasSuffix(rel, "_test.go")

	localUser := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		localUser = strings.ToLower(filepath.Base(filepath.Clean(home)))
	}

	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lineNo := i + 1
		if reCoAuthoredBy.MatchString(line) {
			hits = append(hits, fmt.Sprintf("%s:%d: forbidden AI attribution trailer", rel, lineNo))
		}
		for _, sub := range reHomePath.FindAllStringSubmatch(line, -1) {
			if len(sub) < 2 {
				continue
			}
			user := strings.ToLower(sub[1])
			if isTestFile && syntheticTestUsers[user] && user != localUser {
				continue
			}
			hits = append(hits, fmt.Sprintf("%s:%d: hardcoded local home path", rel, lineNo))
		}
	}
	return hits
}

func isBinary(raw []byte) bool {
	n := len(raw)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(raw[:n], 0) >= 0
}

func walkRepoFiles(repoRoot string, fn func(rel string, text string)) (int, error) {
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
		if isBinary(raw) {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		scanned++
		fn(rel, string(raw))
		return nil
	})
	return scanned, err
}

// TestRepoProjectFirewall verifies universal public-repo hygiene (no AI
// attribution trailers, no hardcoded local home paths) and, when a local
// private terms file is present via $PANDO_FIREWALL_TERMS or
// ~/.config/opendaisugi/firewall-terms.txt, verifies zero private-term leaks.
func TestRepoProjectFirewall(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate caller path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	t.Run("universal_hygiene", func(t *testing.T) {
		var violations []string
		scanned, err := walkRepoFiles(repoRoot, func(rel, text string) {
			violations = append(violations, scanUniversalHygiene(rel, text)...)
		})
		if err != nil {
			t.Fatalf("walk repo: %v", err)
		}
		if scanned == 0 {
			t.Fatal("firewall scanned 0 files")
		}
		for _, v := range violations {
			t.Errorf("universal hygiene leak: %s", v)
		}
	})

	t.Run("private_terms", func(t *testing.T) {
		termsPath := resolveFirewallTermsPath()
		if termsPath == "" {
			t.Skip("no private firewall terms path resolved")
		}
		if _, err := os.Stat(termsPath); err != nil {
			t.Skip("no private firewall terms file on this machine")
		}
		sc, err := loadFirewallScanner(termsPath)
		if err != nil {
			t.Fatalf("load private firewall terms: %v", err)
		}
		if len(sc.terms) == 0 {
			t.Skip("private firewall terms file has 0 entries")
		}
		var violations []string
		_, err = walkRepoFiles(repoRoot, func(rel, text string) {
			shown, pathHits := sc.maskPath(rel)
			violations = append(violations, pathHits...)
			for _, hit := range sc.scanText(rel, text) {
				violations = append(violations, strings.Replace(hit, rel, shown, 1))
			}
		})
		if err != nil {
			t.Fatalf("walk repo: %v", err)
		}
		for _, v := range violations {
			t.Errorf("private firewall leak: %s", v)
		}
	})
}

func TestFirewallScannerUnit(t *testing.T) {
	dir := t.TempDir()
	termsFile := filepath.Join(dir, "terms.txt")
	termsContent := "[word]\nzorbly\n[literal]\n/srv/quuxbox\n[allow]\nzorbly|docs/|cloth zorbly\n"
	if err := os.WriteFile(termsFile, []byte(termsContent), 0o600); err != nil {
		t.Fatal(err)
	}
	sc, err := loadFirewallScanner(termsFile)
	if err != nil {
		t.Fatalf("load scanner: %v", err)
	}

	// Whole word, literal, and split-string hits are caught and never echoed.
	cases := []string{
		"a zorbly b",
		"ZORBLY",
		`x = "/srv/quuxbox/y"`,
		`x = "zor" + "bly"`,
		"x := \"/srv/qu\" + `uxbox`",
	}
	for _, sample := range cases {
		hits := sc.scanText("src/a.go", "first line\n"+sample)
		if len(hits) == 0 {
			t.Errorf("expected leak hit for %q, got none", sample)
		}
		joined := strings.ToLower(strings.Join(hits, "\n"))
		if strings.Contains(joined, "zorbly") || strings.Contains(joined, "quuxbox") {
			t.Errorf("violation output must never print the secret term: %v", hits)
		}
	}

	// Folder-scoped allow rule works only under docs/.
	if hits := sc.scanText("docs/a.md", "a cloth zorbly"); len(hits) != 0 {
		t.Errorf("expected allowed docs hit to pass, got %v", hits)
	}
	if hits := sc.scanText("src/a.md", "a cloth zorbly"); len(hits) == 0 {
		t.Errorf("expected src/a.md hit outside allow prefix to fail")
	}

	// Universal hygiene flags real home paths and AI trailers, allows synthetic test fixtures.
	trailer := "Co-Authored-" + "By: Bot <bot@example.com>\n"
	if hits := scanUniversalHygiene("README.md", trailer); len(hits) != 1 {
		t.Errorf("expected 1 trailer hit, got %v", hits)
	}
	sampleHome := `path := "` + filepath.Join(string(os.PathSeparator)+"home", "realdev", "secret") + `"`
	if hits := scanUniversalHygiene("cmd/app.go", sampleHome); len(hits) != 1 {
		t.Errorf("expected 1 home path hit, got %v", hits)
	}
	if hits := scanUniversalHygiene("internal/pando/foo_test.go", `path := "/home/u/repo"`); len(hits) != 0 {
		t.Errorf("expected synthetic test user /home/u/ to pass in *_test.go, got %v", hits)
	}
}
