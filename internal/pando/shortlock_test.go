package pando

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// The owner's test: two writers add at once, and every line
// lands once. Two chats on one store are two open file descriptions, so
// flock contends between them as it does between two processes.
func TestTwoWritersAddAtOnceAndEveryLineLandsOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	a, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("a second writer could not open the store: %v", err)
	}
	defer b.Close()
	const each = 200
	var wg sync.WaitGroup
	for name, c := range map[string]*Chat{"a": a, "b": b} {
		wg.Add(1)
		go func(name string, c *Chat) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, err := c.AppendAct(context.Background(), KindUser, fmt.Sprintf("%s says %d", name, i), fmt.Sprintf("%s-%d", name, i)); err != nil {
					t.Errorf("%s %d: %v", name, i, err)
					return
				}
			}
		}(name, c)
	}
	wg.Wait()
	everyLineOnce(t, dir, map[string]int{"a": each, "b": each})
	// Each writer now sees the other's lines.
	if a.Count() != 2*each {
		// a's view is as of its last write; a write brings it up to date.
		if _, err := a.Append(context.Background(), KindNote, "sync"); err != nil {
			t.Fatal(err)
		}
		if a.Count() != 2*each+1 {
			t.Fatalf("writer a sees %d messages after its write, want %d", a.Count(), 2*each+1)
		}
	}
}

// The same between two processes: the test binary runs twice as a writer.
func TestTwoProcessesAddAtOnceAndEveryLineLandsOnce(t *testing.T) {
	if os.Getenv("PANDO_WRITER") != "" {
		return
	}
	dir := filepath.Join(t.TempDir(), "work")
	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	const each = 150
	var cmds []*exec.Cmd
	for _, name := range []string{"p", "q"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPandoWriterProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(), "PANDO_WRITER="+name, "PANDO_DIR="+dir, "PANDO_EACH="+strconv.Itoa(each))
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("a writer process failed: %v", err)
		}
	}
	everyLineOnce(t, dir, map[string]int{"p": each, "q": each})
}

// TestPandoWriterProcess is the writer the test above starts.
func TestPandoWriterProcess(t *testing.T) {
	name := os.Getenv("PANDO_WRITER")
	if name == "" {
		t.Skip("started by TestTwoProcessesAddAtOnceAndEveryLineLandsOnce")
	}
	each, _ := strconv.Atoi(os.Getenv("PANDO_EACH"))
	c, err := Open(context.Background(), Config{Dir: os.Getenv("PANDO_DIR")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < each; i++ {
		if _, err := c.AppendAct(context.Background(), KindUser, fmt.Sprintf("%s says %d", name, i), fmt.Sprintf("%s-%d", name, i)); err != nil {
			t.Fatalf("%s %d: %v", name, i, err)
		}
	}
}

// A node another writer built while this one called the model is not
// written twice: the late line is dropped.
func TestACommitAfterAnotherWriterBuiltTheNodeWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	a, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Append(context.Background(), KindUser, bigText(300)); err != nil {
		t.Fatal(err)
	}
	b, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ja, oka, err := a.Next()
	if err != nil || !oka {
		t.Fatalf("a has no job: %v", err)
	}
	jb, okb, err := b.Next()
	if err != nil || !okb || jb.ID != ja.ID {
		t.Fatalf("b has another job: %v %+v", err, jb)
	}
	if err := b.Commit(jb, "b's line"); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(ja, "a's line"); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	n, ok := r.Node(ja.ID)
	if !ok || n.Text != "b's line" {
		t.Fatalf("node %v = %+v, want b's line written once", ja.ID, n)
	}
	lines := 0
	ents, _ := os.ReadDir(filepath.Join(dir, "tree"))
	for _, e := range ents {
		data, _ := os.ReadFile(filepath.Join(dir, "tree", e.Name()))
		for _, l := range splitLines(data) {
			if containsID(l, ja.ID) {
				lines++
			}
		}
	}
	if lines != 1 {
		t.Fatalf("node %v has %d tree lines, want 1", ja.ID, lines)
	}
}

func everyLineOnce(t *testing.T, dir string, want map[string]int) {
	t.Helper()
	r, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range want {
		total += n
	}
	if r.Count() != int64(total) {
		t.Fatalf("the store holds %d messages, want %d", r.Count(), total)
	}
	seen := map[string]int{}
	for i := int64(0); i < r.Count(); i++ {
		m, err := r.Message(i)
		if err != nil || m.I != i {
			t.Fatalf("message %d: id %d, %v", i, m.I, err)
		}
		seen[m.Text]++
	}
	for name, n := range want {
		for i := 0; i < n; i++ {
			if k := fmt.Sprintf("%s says %d", name, i); seen[k] != 1 {
				t.Fatalf("%q landed %d times", k, seen[k])
			}
		}
	}
	w, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("a writer could not open the store after: %v", err)
	}
	w.Close()
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i])
			start = i + 1
		}
	}
	return out
}

func containsID(line []byte, id NodeID) bool {
	return bytesContains(line, []byte(fmt.Sprintf(`"l":%d,`, id.L))) && bytesContains(line, []byte(fmt.Sprintf(`"i":%d,`, id.I)))
}

func bytesContains(b, sub []byte) bool {
	return len(sub) <= len(b) && indexOf(b, sub) >= 0
}

func indexOf(b, sub []byte) int {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == string(sub) {
			return i
		}
	}
	return -1
}

// holdLock stands for a writer stuck in the middle of a write: it holds the
// store's lock file itself. LockWait is cut short, so a write that meets it
// gives up quickly. let lets it go; the test's end lets it go too.
func holdLock(t *testing.T, dir string) (let func()) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := lockDir(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	old := LockWait
	LockWait = 100 * time.Millisecond
	var once sync.Once
	let = func() {
		once.Do(func() {
			f.Close()
		})
	}
	t.Cleanup(func() {
		let()
		LockWait = old
	})
	return let
}

// A writer that keeps the store open sees other writers' lines on its next
// write, or at once with Refresh, which writes nothing.
func TestRefreshShowsAnotherWritersLinesAndWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	a, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Append(context.Background(), KindUser, "from b"); err != nil {
		t.Fatal(err)
	}
	if a.Count() != 0 {
		t.Fatalf("a sees %d before a refresh", a.Count())
	}
	sig := a.storeSig()
	if err := a.Refresh(); err != nil {
		t.Fatal(err)
	}
	if a.Count() != 1 {
		t.Fatalf("a sees %d after a refresh, want 1", a.Count())
	}
	if a.storeSig() != sig {
		t.Fatal("Refresh wrote to the store")
	}
}
