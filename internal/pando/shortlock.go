package pando

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Short-lock writes (the owner's ruling). A writable chat holds
// no lock between writes. Each write takes the store's lock, catches up with
// what other writers added since this chat last looked, adds its lines and
// lets the lock go. So a hook, the follow service, coppice and an import
// share one store, and none waits for another's model call.
//
// The files and their format do not change. Readers take no lock, as
// before: a half-written last line reads as not there yet. Only a writer,
// under the lock, ever cuts a torn line off.

// LockWait is how long a write waits for the store's lock before it gives
// up with ErrLocked. A write holds it for milliseconds, so a wait this long
// means a writer is stuck.
var LockWait = 30 * time.Second

const lockPoll = 5 * time.Millisecond

// neverLoaded is the signature of a chat that has not read the store yet:
// its first write loads it.
const neverLoaded = "\x00"

var errNotWritable = errors.New("pando: the chat is not open for writing")

// begin starts a write. It takes the store's lock (a write inside a write
// keeps the one it has) and reloads the store when another writer changed
// it since this chat last saw it. Call the returned end when the write is
// done.
func (c *Chat) begin() (end func(), err error) {
	return c.beginCtx(context.Background(), c.cfg.LockWait)
}

func (c *Chat) beginCtx(ctx context.Context, wait time.Duration) (end func(), err error) {
	if c.readOnly || !c.writable {
		return nil, errNotWritable
	}
	if c.depth > 0 {
		c.depth++
		return c.end, nil
	}
	if err := c.acquireCtx(ctx, wait); err != nil {
		return nil, err
	}
	c.depth = 1
	if c.storeSig() != c.sig {
		if err := c.reload(); err != nil {
			c.depth = 0
			c.release()
			return nil, err
		}
	}
	return c.end, nil
}

func (c *Chat) end() {
	if c.depth == 0 {
		return
	}
	c.depth--
	if c.depth == 0 {
		c.sig = c.storeSig()
		c.release()
	}
}

// acquireCtx takes the lock file, waiting up to wait (or LockWait when <= 0)
// and aborting immediately if ctx is cancelled.
func (c *Chat) acquireCtx(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		wait = LockWait
	}
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := lockDir(filepath.Join(c.cfg.Dir, "lock"))
		if err == nil {
			c.lock = f
			return nil
		}
		if !errors.Is(err, ErrLocked) || !time.Now().Before(deadline) {
			return err
		}
		timer := time.NewTimer(lockPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Chat) release() {
	if c.lock != nil {
		c.lock.Close()
		c.lock = nil
	}
}

// reload reads the whole store again under the lock, as a writer opening
// it does, repairs included. What lives only in memory is kept: a failed
// node's retry wait, a held line (dropped if another writer wrote that
// node), the redo model and the torn-line hook.
func (c *Chat) reload() error {
	keep := *c
	if keep.sig == neverLoaded {
		if err := tightenFiles(c.cfg.Dir); err != nil {
			return err
		}
	}
	*c = Chat{cfg: keep.cfg, writable: true, lock: keep.lock, depth: keep.depth,
		wait: keep.wait, held: keep.held, redoModel: keep.redoModel, onTorn: keep.onTorn}
	notice, err := c.loadWritable()
	if err != nil {
		c.broken = err
		if keep.sig == neverLoaded {
			return err
		}
		return fmt.Errorf("pando: another writer changed the store and it could not be read again: %w", err)
	}
	c.notice = strings.TrimSpace(keep.notice + " " + notice)
	if c.held != nil {
		if _, written := c.nodes[c.held.id]; written {
			c.held = nil
		}
	}
	return nil
}

// storeSig names the store's files as they are: each main and tree file
// with its size and time, and view.json. It reads no file.
func (c *Chat) storeSig() string {
	var parts []string
	for _, d := range []string{c.mainDir(), c.treeDir()} {
		ents, err := os.ReadDir(d)
		if err != nil {
			parts = append(parts, filepath.Base(d)+"!")
			continue
		}
		for _, e := range ents {
			if fi, err := e.Info(); err == nil {
				parts = append(parts, fmt.Sprintf("%s/%s:%d:%d", filepath.Base(d), e.Name(), fi.Size(), fi.ModTime().UnixNano()))
			}
		}
	}
	if fi, err := os.Stat(filepath.Join(c.cfg.Dir, "view.json")); err == nil {
		parts = append(parts, fmt.Sprintf("view:%d:%d", fi.Size(), fi.ModTime().UnixNano()))
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// Refresh brings a writer that keeps the store open up to date with what
// other writers added, under the short lock, and writes nothing. A write
// does this by itself; a reader of the open chat (a list for the floor)
// calls Refresh first.
func (c *Chat) Refresh() error {
	end, err := c.begin()
	if err != nil {
		return err
	}
	end()
	return nil
}
