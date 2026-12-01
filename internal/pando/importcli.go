package pando

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

// ImportFlags are the words of coppice steward import.
type ImportFlags struct {
	From, Since                               string
	Dry, Pause, Resume, Status, Tools, chosen bool
	many                                      bool
}

// Set takes one flag word (--tools, --dry-run, --pause, --resume, --status).
func (f *ImportFlags) Set(a string) {
	switch a {
	case "--tools":
		f.Tools = true
		return
	case "--dry-run":
		f.Dry = true
	case "--pause":
		f.Pause = true
	case "--resume":
		f.Resume = true
	case "--status":
		f.Status = true
	}
	if f.chosen {
		f.many = true
	}
	f.chosen = true
}

// RunImport is the old coppice steward import: it queues. It reads transcripts under HOME and
// writes import.json; the running server logs the messages (FM-R-71).
// skip lists dirs whose transcripts are not read (the chair's own).
func RunImport(dir string, skip []string, f ImportFlags, asJSON bool, out, errw io.Writer) int {
	if asJSON && !f.Status {
		// --json alone is not a mode: it must never start an import (IM-R-9).
		fmt.Fprintln(errw, "--json goes with --status")
		return 1
	}
	if f.many {
		fmt.Fprintln(errw, "import takes one of --dry-run, --pause, --resume and --status")
		return 1
	}
	if f.From == SrcAgy {
		return runImportAgy(dir, f, out, errw)
	}
	if f.From != "claude" && f.From != "codex" && f.From != "all" {
		fmt.Fprintf(errw, "--from needs claude, codex or all, not %q\n", f.From)
		return 1
	}
	routed := folderList(dir)
	o := ImportOpts{From: f.From, Tools: f.Tools, Skip: append(append([]string{dir}, skip...), routed...), SkipSessions: LoadSkip(SkipListPath(dir)),
		Routed: routed, LeftOut: &LeftOut{}}
	if f.Since != "" {
		t, err := time.Parse("2006-01-02", f.Since)
		if err != nil {
			fmt.Fprintf(errw, "--since needs a date like 2026-03-01, not %q\n", f.Since)
			return 1
		}
		o.Since = t.UTC()
	}
	switch {
	case f.Pause, f.Resume:
		// Pause stops a running import at its next message. Resume lifts
		// the pause and imports again: a run goes on by message ids, so
		// nothing is logged twice (there is no queue).
		if err := SetPaused(dir, f.Pause); err != nil {
			fmt.Fprintf(errw, "cannot write the import state in %s: %v\n", dir, err)
			return 1
		}
		st, _ := ReadImportState(dir)
		word := "resumed"
		if f.Pause {
			word = "paused"
		}
		line := "import " + word
		if st.Total > 0 {
			line += " (" + st.Progress() + ")"
		}
		fmt.Fprintln(out, line)
		if f.Pause {
			return 0
		}
	case f.Status:
		st, err := ReadImportState(dir)
		if err != nil {
			fmt.Fprintf(errw, "cannot read the import state in %s: %v\n", dir, err)
			return 1
		}
		if asJSON {
			line, _ := encodeLine(StatusOf(st))
			out.Write(line)
			return 0
		}
		fmt.Fprintf(out, "import: %s\n", st.Word())
		if st.Total > 0 {
			fmt.Fprintf(out, "progress: %s\n", st.Progress())
		}
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(errw, "cannot find the home dir: %v\n", err)
		return 1
	}
	st, err := ReadImportState(dir)
	if err != nil {
		fmt.Fprintf(errw, "cannot read the import state in %s: %v\n", dir, err)
		return 1
	}
	ss := Scan(home, o, st, hasActOf(dir))
	fmt.Fprint(out, Describe(ss))
	fmt.Fprint(out, o.LeftOut.Describe())
	if f.Dry {
		fmt.Fprintln(out, "nothing was changed")
		return 0
	}
	if len(ss) == 0 {
		fmt.Fprintln(out, "nothing to import")
		return 0
	}
	res, err := ImportNow(context.Background(), Config{Dir: dir}, o, ss, skip)
	fmt.Fprintf(out, "logged: %s\n", plural(res.Logged, "message"))
	if res.Had > 0 {
		fmt.Fprintf(out, "already in the store: %s\n", plural(res.Had, "message"))
	}
	if res.Left > 0 {
		fmt.Fprintf(out, "left out: %s (their chats were skipped or unreadable)\n", plural(res.Left, "message"))
	}
	if err != nil {
		fmt.Fprintf(errw, "import stopped: %v\nRun the import again: it goes on where it stopped.\n", err)
		return 1
	}
	if res.Stopped {
		fmt.Fprintln(out, "paused: run coppice steward import --resume to go on")
	}
	return 0
}

// ImportStatus is the import state as floor.import and --status --json
// give it.
type ImportStatus struct {
	State   string `json:"state"`
	Offered bool   `json:"offered"`
	Paused  bool   `json:"paused"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Had     int    `json:"had"`
	Left    int    `json:"left"`
}

// StatusOf is the status of a state.
func StatusOf(s ImportState) ImportStatus {
	return ImportStatus{State: s.Word(), Offered: s.Offered, Paused: s.Paused, Done: s.Done, Total: s.Total, Had: s.Had, Left: s.Left}
}

func runImportAgy(dir string, f ImportFlags, out, errw io.Writer) int {
	var since time.Time
	if f.Since != "" {
		t, err := time.Parse("2006-01-02", f.Since)
		if err != nil {
			fmt.Fprintf(errw, "--since needs a date like 2026-03-01, not %q\n", f.Since)
			return 1
		}
		since = t.UTC()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(errw, "cannot find the home dir: %v\n", err)
		return 1
	}
	src := &AgySource{Root: AgyBrainDir(home, os.Getenv)}
	if f.Dry {
		chats, msgs, err := src.ScanDry(context.Background(), since, LoadSkip(SkipListPath(dir)), hasActOf(dir))
		if err != nil {
			fmt.Fprintln(errw, err)
			return 1
		}
		fmt.Fprintf(out, "agy: %s (%s)\n", plural(chats, "chat"), plural(msgs, "new message"))
		fmt.Fprintln(out, "nothing was changed")
		return 0
	}
	ctx := context.Background()
	c, err := OpenWait(ctx, Config{Dir: dir}, 20*time.Second)
	if err != nil {
		fmt.Fprintln(errw, err)
		return 1
	}
	defer c.Close()
	n, err := src.Poll(ctx, c, since)
	fmt.Fprintf(out, "agy: %d messages logged\n", n)
	if err != nil {
		fmt.Fprintln(errw, err)
		return 1
	}
	return 0
}
