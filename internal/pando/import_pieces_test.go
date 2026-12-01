package pando

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pieceLine(kind, ts, session, text string) string {
	return `{"kind":"` + kind + `","ts":"` + ts + `","project":"demo","session":"` + session + `","n":1,"text":"` + text + `"}`
}

// piecesFile holds three pieces, the oldest last, so an import must sort them.
func piecesFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pieces.jsonl")
	writeLines(t, p,
		pieceLine("assistant", "2026-03-01T10:05:00.000Z", "s1", "the lattice parser is chosen"),
		pieceLine("summary", "2026-03-02T09:00:00Z", "s1", "a day on the lattice parser"),
		"",
		pieceLine("owner", "2026-03-01T10:00:00.000Z", "s1", "which parser reads the lattice file"))
	return p
}

func runPieces(t *testing.T, vars map[string]string, argv ...string) (int, string, string) {
	t.Helper()
	return cliEnv(t, "", vars, append([]string{"import"}, argv...)...)
}

func TestPiecesGoIntoABranchWithTheirOwnDates(t *testing.T) {
	data := t.TempDir()
	code, out, errs := runPieces(t, nil, "--pieces", piecesFile(t), "--branch", "history.demo", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "logged: 3 messages in branch history.demo\n") {
		t.Fatalf("import: %d %q %q", code, out, errs)
	}
	store, _ := StoreDir(data, DefaultStore)
	if hasMain(store) {
		t.Fatal("the store above the branch took a message")
	}
	d, err := ExistingBranch(store, "history.demo")
	if err != nil {
		t.Fatal(err)
	}
	c, err := OpenReadOnly(d)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 3 {
		t.Fatalf("the branch holds %d messages, want 3", c.Count())
	}
	want := []struct{ date, text string }{
		{"2026-03-01T10:00:00Z", "past owner in demo: which parser reads the lattice file"},
		{"2026-03-01T10:05:00Z", "past assistant in demo: the lattice parser is chosen"},
		{"2026-03-02T09:00:00Z", "past summary in demo: a day on the lattice parser"},
	}
	for i, w := range want {
		m, err := c.Message(int64(i))
		if err != nil {
			t.Fatal(err)
		}
		if m.Kind != KindPast || m.Date != w.date || m.Text != w.text {
			t.Errorf("message %d = %s %s %q", i, m.Kind, m.Date, m.Text)
		}
	}
	// Recall from the store finds the words and names the branch.
	code, out, errs = cliEnv(t, "", nil, "recall", "lattice parser", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "history.demo:") {
		t.Fatalf("recall from the store: %d %q %q", code, out, errs)
	}
}

func TestPiecesWithNoBranchGoIntoTheStore(t *testing.T) {
	data := t.TempDir()
	code, out, errs := runPieces(t, nil, "--pieces", piecesFile(t), "--store", "home", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "logged: 3 messages in store home\n") {
		t.Fatalf("import: %d %q %q", code, out, errs)
	}
	store, _ := StoreDir(data, "home")
	c, err := OpenReadOnly(store)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count() != 3 || len(ListBranches(store)) != 0 {
		t.Fatalf("store: %d messages, branches %v", c.Count(), ListBranches(store))
	}
}

func TestAPiecesImportRunTwiceLogsNothingTwice(t *testing.T) {
	data, p := t.TempDir(), piecesFile(t)
	args := []string{"--pieces", p, "--branch", "demo", "--data-dir", data}
	if code, out, errs := runPieces(t, nil, args...); code != 0 {
		t.Fatalf("first run: %d %q %q", code, out, errs)
	}
	code, out, errs := runPieces(t, nil, args...)
	if code != 0 || !strings.Contains(out, "pieces: 3 (new: 0)") || !strings.Contains(out, "nothing to import\n") {
		t.Fatalf("second run: %d %q %q", code, out, errs)
	}
	// The same file with one more piece brings only that piece.
	b, _ := os.ReadFile(p)
	more := string(b) + pieceLine("owner", "2026-03-03T08:00:00Z", "s2", "keep the lattice parser") + "\n"
	if err := os.WriteFile(p, []byte(more), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runPieces(t, nil, args...)
	if code != 0 || !strings.Contains(out, "pieces: 4 (new: 1)") || !strings.Contains(out, "logged: 1 message in branch demo\n") {
		t.Fatalf("third run: %d %q %q", code, out, errs)
	}
}

func TestAPiecesDryRunCountsAndWritesNothing(t *testing.T) {
	data := t.TempDir()
	p := filepath.Join(t.TempDir(), "pieces.jsonl")
	writeLines(t, p,
		pieceLine("owner", "2026-03-01T10:00:00Z", "s1", "short"),
		pieceLine("assistant", "2026-03-04T10:00:00Z", "s1", strings.Repeat("long ", 200)))
	code, out, errs := runPieces(t, nil, "--pieces", p, "--branch", "demo", "--dry-run", "--data-dir", data)
	want := "pieces: 2 (new: 2), 2026-03-01 to 2026-03-04\nover 512 bytes: 1 (each needs a model call when the nodes are built)\nnothing was changed\n"
	if code != 0 || out != want {
		t.Fatalf("dry run: %d %q %q", code, out, errs)
	}
	if ents, _ := os.ReadDir(data); len(ents) != 0 {
		t.Fatalf("the dry run wrote %d entries under the data dir", len(ents))
	}
}

func TestPiecesSinceDropsOlderPieces(t *testing.T) {
	data := t.TempDir()
	code, out, errs := runPieces(t, nil, "--pieces", piecesFile(t), "--since", "2026-03-02", "--data-dir", data)
	if code != 0 || !strings.Contains(out, "pieces: 1 (new: 1)") || !strings.Contains(out, "logged: 1 message in store work\n") {
		t.Fatalf("import: %d %q %q", code, out, errs)
	}
}

func TestABadPieceStopsTheImportBeforeAnyWrite(t *testing.T) {
	good := pieceLine("owner", "2026-03-01T10:00:00Z", "s1", "fine")
	for name, bad := range map[string]string{
		"not JSON":      `{"kind":"owner"`,
		"no time":       `{"kind":"owner","text":"words"}`,
		"a bad time":    `{"kind":"owner","ts":"yesterday","text":"words"}`,
		"no kind":       `{"ts":"2026-03-01T10:00:00Z","text":"words"}`,
		"a bad kind":    `{"kind":"Owner Words","ts":"2026-03-01T10:00:00Z","text":"words"}`,
		"no text":       `{"kind":"owner","ts":"2026-03-01T10:00:00Z","text":"  "}`,
		"a bad project": `{"kind":"owner","ts":"2026-03-01T10:00:00Z","project":"a\nb","text":"words"}`,
	} {
		data := t.TempDir()
		p := filepath.Join(t.TempDir(), "pieces.jsonl")
		writeLines(t, p, good, bad)
		code, out, errs := runPieces(t, nil, "--pieces", p, "--branch", "demo", "--data-dir", data)
		if code != 1 || !strings.Contains(errs, "pieces.jsonl line 2: ") {
			t.Errorf("%s: %d %q %q", name, code, out, errs)
		}
		if ents, _ := os.ReadDir(data); len(ents) != 0 {
			t.Errorf("%s: the refused import wrote under the data dir", name)
		}
	}
}

func TestPiecesUsageErrors(t *testing.T) {
	data, p := t.TempDir(), piecesFile(t)
	for name, c := range map[string]struct {
		argv []string
		code int
		want string
	}{
		"another source":     {[]string{"--pieces", p, "--from", "claude"}, 2, "--pieces is a source of its own"},
		"a folder of chats":  {[]string{"--pieces", p, "--dir", data}, 2, "--pieces is a source of its own"},
		"tend in one run":    {[]string{"--pieces", p, "--tend"}, 2, "run daisugi pando tend after"},
		"a missing file":     {[]string{"--pieces", filepath.Join(data, "none.jsonl")}, 1, "no file "},
		"a bad branch":       {[]string{"--pieces", p, "--branch", "../up"}, 2, "bad branch"},
		"a bad date":         {[]string{"--pieces", p, "--since", "March"}, 2, "--since needs a date"},
		"branch, no pieces":  {[]string{"--branch", "demo", "--dry-run"}, 2, "--branch goes with import --pieces"},
		"branch with hermes": {[]string{"--branch", "demo", "--from", "hermes"}, 2, "--branch goes with import --pieces"},
	} {
		code, out, errs := runPieces(t, nil, append(c.argv, "--data-dir", data)...)
		if code != c.code || !strings.Contains(errs, c.want) {
			t.Errorf("%s: %d %q %q", name, code, out, errs)
		}
	}
	if ents, _ := os.ReadDir(data); len(ents) != 0 {
		t.Fatalf("a refused import wrote %d entries under the data dir", len(ents))
	}
}

func TestAProcessInABranchCannotImportPieces(t *testing.T) {
	data := t.TempDir()
	code, _, errs := runPieces(t, map[string]string{BranchVar: "demo"}, "--pieces", piecesFile(t), "--branch", "demo", "--data-dir", data)
	if code != 1 || errs == "" {
		t.Fatalf("a marked process: %d %q", code, errs)
	}
	if ents, _ := os.ReadDir(data); len(ents) != 0 {
		t.Fatal("a marked process wrote under the data dir")
	}
}

func TestPiecesIntoAClosedBranchLeaveItClosed(t *testing.T) {
	data, p := t.TempDir(), piecesFile(t)
	store, _ := StoreDir(data, DefaultStore)
	if _, err := EnsureBranch(store, "demo", newClock().now); err != nil {
		t.Fatal(err)
	}
	if err := CloseBranch(store, "demo", newClock().now); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := runPieces(t, nil, "--pieces", p, "--branch", "demo", "--data-dir", data); code != 0 {
		t.Fatalf("import: %d %q %q", code, out, errs)
	}
	d, _ := ExistingBranch(store, "demo")
	if bi, err := ReadBranch(d); err != nil || bi.State != BranchClosed {
		t.Fatalf("the branch is %q after the import (%v), want closed", bi.State, err)
	}
}

func TestAPieceLongerThanOneMessageIsLoggedOnceInParts(t *testing.T) {
	data := t.TempDir()
	p := filepath.Join(t.TempDir(), "pieces.jsonl")
	writeLines(t, p, pieceLine("summary", "2026-03-01T10:00:00Z", "s1", strings.Repeat("word ", 8000)))
	args := []string{"--pieces", p, "--data-dir", data}
	code, out, errs := runPieces(t, nil, args...)
	if code != 0 || !strings.Contains(out, "logged: 2 messages in store work\n") || !strings.Contains(out, "nodes to build: ") {
		t.Fatalf("import: %d %q %q", code, out, errs)
	}
	code, out, errs = runPieces(t, nil, args...)
	if code != 0 || !strings.Contains(out, "nothing to import\n") {
		t.Fatalf("second run: %d %q %q", code, out, errs)
	}
}
