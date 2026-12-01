package pando

import (
	"regexp"
	"strings"
	"testing"
)

// A recall hit shows the date of its newest message, so a superseded
// answer can be told from the newer one: id, score, date (UTC, to the
// minute), then the line.
func TestRecallHitShowsItsDate(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "the install head is abc1234", "lunch was late")
	code, out, errs := cli(t, "", "recall", "install head", "-k", "1", "--data-dir", data)
	if code != 0 {
		t.Fatal(errs)
	}
	first := strings.Split(out, "\n")[0]
	if !regexp.MustCompile(`^0\+1\t\d\.\d{3}\t\d{4}-\d{2}-\d{2} \d{2}:\d{2}\tthe install head is abc1234$`).MatchString(first) {
		t.Fatalf("hit %q", first)
	}
}

// Hits tied on the score shown sort newest first, so the latest of two
// equal claims (an install head given twice) leads.
func TestRecallTiesSortNewestFirst(t *testing.T) {
	data := t.TempDir()
	seedStore(t, data, "work", "the install head is ready", "lunch was late", "the install head is ready")
	code, out, errs := cli(t, "", "recall", "install head ready", "-k", "2", "--data-dir", data)
	if code != 0 {
		t.Fatal(errs)
	}
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "2+1\t") || !strings.HasPrefix(lines[1], "0+1\t") {
		t.Fatalf("ties not newest first: %q", out)
	}
}
