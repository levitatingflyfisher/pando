package pando

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Import of pieces: chats that were cut up and sorted before they come here.
//
// The other sources read a harness's own transcript and take all of it. A
// pieces file holds only what someone chose to keep: one JSON object on each
// line, with the time it was said. So it can hold one project's part of a
// chat that mixed several, and it can go into a branch, which the other
// sources cannot name.
//
// The import logs at once and keeps no queue: a file is small next to a
// transcript tree, and a run that stops is safe to run again.

// SrcPieces names the source in an act id.
const SrcPieces = "pieces"

// pieceWait is how long the import waits for another writer of the same
// store or branch (the follow service holds it for one poll at a time).
const pieceWait = 20 * time.Second

// Piece is one line of a pieces file. A field the file adds beyond these is
// not read.
type Piece struct {
	// Kind says whose words these are: owner, assistant, summary, or another
	// lower-case word. It is written into the message text, not its kind:
	// every piece is logged as kind past.
	Kind string `json:"kind"`
	// TS is when it was said, RFC 3339.
	TS string `json:"ts"`
	// Project is a short name for what the piece is about. Optional.
	Project string `json:"project"`
	// Session names the chat the piece came from. Optional.
	Session string `json:"session"`
	Text    string `json:"text"`
}

var pieceKind = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// ReadPieces reads a pieces file into messages, oldest first. One bad line
// refuses the whole file, with its line number: a file made by hand or by a
// script is fixed and read again, never half taken. Pieces before since are
// left out.
func ReadPieces(path string, since time.Time) ([]ImportMsg, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	name := filepath.Base(path)
	var out []ImportMsg
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for n := 1; sc.Scan(); n++ {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" {
			continue
		}
		bad := func(why string) error { return fmt.Errorf("%s line %d: %s", name, n, why) }
		var p Piece
		if json.Unmarshal([]byte(ln), &p) != nil {
			return nil, bad("not a JSON object")
		}
		ts, ok := ParseImportTime(p.TS)
		if !ok {
			return nil, bad(`"ts" needs a time like 2026-03-01T10:00:00Z`)
		}
		if !pieceKind.MatchString(p.Kind) {
			return nil, bad(`"kind" needs a lower-case word such as owner, assistant or summary`)
		}
		if strings.TrimSpace(p.Text) == "" {
			return nil, bad(`"text" is empty`)
		}
		if strings.ContainsAny(p.Project, "\n\r\t") || len(p.Project) > 64 {
			return nil, bad(`"project" needs a short name on one line`)
		}
		if !since.IsZero() && ts.Before(since) {
			continue
		}
		head := "past " + p.Kind
		if p.Project != "" {
			head += " in " + p.Project
		}
		out = append(out, ImportMsg{Tag: head, Text: head + ": " + p.Text, TS: ts, Act: pieceAct(p, ts)})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// The log keeps the order of the appends, so the oldest piece goes first.
	sort.SliceStable(out, func(a, b int) bool { return out[a].TS.Before(out[b].TS) })
	return out, nil
}

// pieceAct names a piece by its chat, its time and its words, so a file that
// was made again with its lines in another order or under other counters
// still brings each piece once.
func pieceAct(p Piece, ts time.Time) string {
	h := sha256.New()
	for _, s := range []string{p.Session, ts.Format(DateLayout), p.Kind, p.Text} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return "imp:" + SrcPieces + ":" + hex.EncodeToString(h.Sum(nil)[:12])
}

// piecesClash names the import options that do not go with --pieces, or "".
func piecesClash(f cliFlags) string {
	switch {
	case f.from != "" && f.from != SrcPieces, f.dir != "", f.web != "", f.propose != "", f.accept != "", len(f.maps) > 0, f.tools:
		return "--pieces is a source of its own: it takes --branch, --since and --dry-run, and no other import option"
	case f.tend:
		return "--pieces only logs: run daisugi pando tend after it"
	}
	return ""
}

func cliImportPieces(env CLIEnv, dir string, f cliFlags) int {
	if why := piecesClash(f); why != "" {
		return usageErr(env, "%s", why)
	}
	var since time.Time
	if f.since != "" {
		t, err := time.Parse("2006-01-02", f.since)
		if err != nil {
			return usageErr(env, "--since needs a date like 2026-03-01, not %q", f.since)
		}
		since = t.UTC()
	}
	target, where := dir, "store "+f.store
	if f.branch != "" {
		d, err := BranchDir(dir, f.branch)
		if err != nil {
			return usageErr(env, "%v", err)
		}
		target, where = d, "branch "+f.branch
	}
	if st, err := os.Stat(f.pieces); err != nil || !st.Mode().IsRegular() {
		fmt.Fprintf(env.Err, "no file %s\n", f.pieces)
		return 1
	}
	msgs, err := ReadPieces(f.pieces, since)
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	fresh := msgs
	if ro, err := OpenReadOnly(target); err == nil {
		fresh = nil
		for _, m := range msgs {
			if !ro.importDone(m) {
				fresh = append(fresh, m)
			}
		}
	}
	type piecesJSONResult struct {
		Pieces  int    `json:"pieces"`
		New     int    `json:"new"`
		Logged  int    `json:"logged"`
		Already int    `json:"already"`
		Pending int    `json:"pending"`
		DryRun  bool   `json:"dry_run"`
		Target  string `json:"target"`
	}
	emitJSON := func(res piecesJSONResult) {
		line, _ := encodeLine(res)
		env.Out.Write(line)
	}
	if !f.asJSON {
		fmt.Fprintf(env.Out, "pieces: %d (new: %d)", len(msgs), len(fresh))
		if len(fresh) > 0 {
			fmt.Fprintf(env.Out, ", %s to %s", fresh[0].TS.Format("2006-01-02"), fresh[len(fresh)-1].TS.Format("2006-01-02"))
		}
		fmt.Fprintln(env.Out)
	}
	if len(fresh) == 0 {
		if f.asJSON {
			emitJSON(piecesJSONResult{Pieces: len(msgs), New: 0, Already: len(msgs), DryRun: f.dry, Target: where})
			return 0
		}
		fmt.Fprintln(env.Out, "nothing to import")
		return 0
	}
	if f.dry {
		if f.asJSON {
			emitJSON(piecesJSONResult{Pieces: len(msgs), New: len(fresh), Already: len(msgs) - len(fresh), DryRun: true, Target: where})
			return 0
		}
		long := 0
		for _, m := range fresh {
			if len(m.Text) > DefaultNodeBytes {
				long++
			}
		}
		fmt.Fprintf(env.Out, "over %d bytes: %d (each needs a model call when the nodes are built)\nnothing was changed\n", DefaultNodeBytes, long)
		return 0
	}
	if f.branch != "" {
		// A new branch is made open, as for a long-running agent; a closed
		// one stays closed.
		if _, err := EnsureBranch(dir, f.branch, env.Now); err != nil {
			fmt.Fprintln(env.Err, err)
			return 1
		}
	}
	ctx := context.Background()
	c, err := OpenWait(ctx, Config{Dir: target, Now: env.Now}, pieceWait)
	if errors.Is(err, ErrLocked) {
		fmt.Fprintf(env.Err, "%v: nothing was logged. Run the import again.\n", err)
		return 1
	}
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 1
	}
	defer c.Close()
	if n := c.Notice(); n != "" {
		fmt.Fprintln(env.Err, "note: "+n)
	}
	logged := 0
	for _, m := range fresh {
		before := c.Count()
		_, err := c.AppendImported(ctx, m)
		logged += int(c.Count() - before)
		if err != nil {
			fmt.Fprintf(env.Err, "import stopped after %s: %v\nRun it again: a piece in the log is not logged twice.\n", plural(logged, "message"), err)
			return 1
		}
	}
	if f.asJSON {
		emitJSON(piecesJSONResult{
			Pieces:  len(msgs),
			New:     len(fresh),
			Logged:  logged,
			Already: len(msgs) - len(fresh),
			Pending: c.Pending(),
			DryRun:  false,
			Target:  where,
		})
		return 0
	}
	fmt.Fprintf(env.Out, "logged: %s in %s\nnodes to build: %d. Run: daisugi pando tend\n", plural(logged, "message"), where, c.Pending())
	return 0
}
