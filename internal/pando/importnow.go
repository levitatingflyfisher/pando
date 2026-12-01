package pando

import (
	"context"
	"os"
	"syscall"
	"time"
)

// Import with no queue. An import scans, then logs each
// session's messages at once, every one under the store's short lock, so it
// shares the store with every other writer and never waits for a queue to
// be drained. The status in import.json says how far it is and accounts
// for every counted message: logged, already in the store, or left out.

// ImportResult counts one import run.
type ImportResult struct {
	// Logged were written now; Had were in the store already; Left were
	// left out (the session was skipped or unreadable when its turn came).
	Logged, Had, Left int
	// Stopped says the owner paused the run before the end.
	Stopped bool
}

// importStartHook, when set by a test, runs as an import starts.
var importStartHook func()

// importProgressEvery is how many messages an import logs between two
// writes of its progress to import.json.
const importProgressEvery = 25

// ImportNow logs the sessions the scan found into the store at dir. Each
// session is read outside the lock; each message is checked and logged in
// one short-lock write, so a message another writer logged meanwhile is
// never logged twice. A pause (SetPaused) stops it at the next message; a
// run made again goes on by message ids. skip are the dirs whose sessions
// are never taken, besides the store's own and its branches'.
func ImportNow(ctx context.Context, cfg Config, o ImportOpts, ss []ImportSession, skip []string) (ImportResult, error) {
	dir := cfg.Dir
	var res ImportResult
	total := 0
	for _, s := range ss {
		total += s.New
	}
	if err := UpdateImportState(dir, func(st *ImportState) error {
		st.Decision, st.Offered, st.Paused = "accepted", true, false
		st.From, st.Tools = o.From, o.Tools
		st.Map = nil
		for _, m := range o.Map {
			st.Map = append(st.Map, m.Old+"="+m.New)
		}
		st.Since = ""
		if !o.Since.IsZero() {
			st.Since = o.Since.Format(DateLayout)
		}
		st.Total, st.Done, st.Had, st.Left = total, 0, 0, 0
		st.Running, st.RunPID = true, os.Getpid()
		return nil
	}); err != nil {
		return res, err
	}
	defer func() {
		_ = UpdateImportState(dir, func(st *ImportState) error {
			st.Running, st.RunPID = false, 0
			return nil
		})
	}()
	if importStartHook != nil {
		importStartHook()
	}
	c, err := Open(ctx, cfg)
	if err != nil {
		return res, err
	}
	defer c.Close()
	lo := o
	lo.Skip = append(append([]string{dir}, skip...), folderList(dir)...)
	lo.SkipSessions = LoadSkip(SkipListPath(dir))
	lo.LeftOut = nil
	lo.Dir = ""
	inBranch := branchHasActOf(dir)

	// flush adds what the run did since the last flush to import.json.
	var pend ImportResult
	last := map[string]time.Time{}
	flush := func() error {
		p := pend
		pend = ImportResult{}
		lt := last
		last = map[string]time.Time{}
		return UpdateImportState(dir, func(st *ImportState) error {
			st.Done += p.Logged
			st.Had += p.Had
			st.Left += p.Left
			if st.Last == nil {
				st.Last = map[string]string{}
			}
			for k, t := range lt {
				if old, ok := ParseImportTime(st.Last[k]); !ok || old.Before(t) {
					st.Last[k] = t.UTC().Format(DateLayout)
				}
			}
			return nil
		})
	}
	paused := func() bool {
		st, err := ReadImportState(dir)
		return err == nil && st.Paused
	}
	for _, s := range ss {
		if err := ctx.Err(); err != nil {
			_ = flush()
			return res, err
		}
		if paused() {
			res.Stopped = true
			return res, flush()
		}
		lout := &LeftOut{}
		lo.LeftOut = lout
		r, rerr := readSessionKey(s.Path, s.Src, lo, s.Key)
		lo.LeftOut = nil
		if rerr != nil || lout.Branch+lout.SkipList+lout.Own+lout.Unread > 0 {
			pend.Left += s.New
			res.Left += s.New
			continue
		}
		logged := 0
		for k, m := range r.msgs {
			if k > 0 && k%importProgressEvery == 0 {
				if err := flush(); err != nil {
					return res, err
				}
				if paused() {
					res.Stopped = true
					return res, nil
				}
			}
			if inBranch != nil && inBranch(m.Act) {
				continue
			}
			ok, err := c.appendImportedOnce(ctx, m)
			if err != nil {
				_ = flush()
				return res, err
			}
			if ok {
				logged++
				pend.Logged++
				res.Logged++
				if m.TS.After(last[s.Key]) {
					last[s.Key] = m.TS
				}
			}
		}
		// The scan counted s.New messages the store did not hold; what
		// this run did not log, another writer logged meanwhile.
		if had := s.New - logged; had > 0 {
			pend.Had += had
			res.Had += had
		}
	}
	return res, flush()
}

// branchHasActOf reports whether an act id is already logged in any branch of
// dir, so ImportNow never duplicates branch messages into the root store even
// when a branch has no folder file or its working dir was renamed.
func branchHasActOf(dir string) func(string) bool {
	var branches []*Chat
	for _, ss := range SubStores(dir) {
		if c, err := OpenReadOnly(ss.Dir); err == nil {
			branches = append(branches, c)
		}
	}
	if len(branches) == 0 {
		return nil
	}
	return func(act string) bool {
		for _, b := range branches {
			if b.HasAct(act) {
				return true
			}
		}
		return false
	}
}

// appendImportedOnce logs m unless the store holds it, in one write under
// the lock. It reports whether it logged it.
func (c *Chat) appendImportedOnce(ctx context.Context, m ImportMsg) (bool, error) {
	end, err := c.begin()
	if err != nil {
		return false, err
	}
	defer end()
	if c.importDone(m) {
		return false, nil
	}
	if _, err := c.AppendImported(ctx, m); err != nil {
		return false, err
	}
	return true, nil
}

// processAlive says whether pid is a running process of this user.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}
