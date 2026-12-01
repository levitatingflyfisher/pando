package pando

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// writersDirName holds per-writer flock lease files inside a store directory
// (<store>/writers/<verb>-<pid>-<seq>.lock). Each active background writer
// (pando follow, pando tend, hook auto-tend) holds an exclusive flock on its
// lease file for its lifetime while still releasing the store's short-lock
// between writes. On process crash the OS kernel releases the flock at once,
// so stale files are detected and pruned cleanly on any OS without scraping
// /proc.
const writersDirName = "writers"

var writerLeaseSeq atomic.Uint64

type writerLeaseMeta struct {
	PID       int    `json:"pid"`
	Verb      string `json:"verb"`
	StartedAt string `json:"started_at"`
}

// WriterLease represents a live background writer registered on a store.
type WriterLease struct {
	path string
	file *os.File
}

// AcquireWriterLease registers an active background writer on storeDir by
// holding an exclusive non-blocking flock on a dedicated lease file under
// <storeDir>/writers/.
func AcquireWriterLease(storeDir, verb string) (*WriterLease, error) {
	if strings.TrimSpace(storeDir) == "" {
		return nil, errors.New("pando: writer lease requires a store directory")
	}
	if err := noLink(storeDir, writersDirName); err != nil {
		return nil, err
	}
	wdir := filepath.Join(storeDir, writersDirName)
	if err := os.MkdirAll(wdir, dirMode); err != nil {
		return nil, err
	}
	slug := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, strings.TrimSpace(verb))
	if slug == "" {
		slug = "writer"
	}
	seq := writerLeaseSeq.Add(1)
	name := fmt.Sprintf("%s-%d-%d.lock", slug, os.Getpid(), seq)
	path := filepath.Join(wdir, name)
	f, err := lockDir(path)
	if err != nil {
		return nil, err
	}
	meta := writerLeaseMeta{
		PID:       os.Getpid(),
		Verb:      strings.TrimSpace(verb),
		StartedAt: time.Now().UTC().Format(DateLayout),
	}
	if raw, merr := json.Marshal(meta); merr == nil {
		_ = f.Truncate(0)
		_, _ = f.Seek(0, 0)
		_, _ = f.Write(append(raw, '\n'))
		_ = f.Sync()
	}
	return &WriterLease{path: path, file: f}, nil
}

// Close releases the flock and removes the lease file.
func (l *WriterLease) Close() error {
	if l == nil {
		return nil
	}
	var err error
	if l.path != "" {
		_ = os.Remove(l.path)
	}
	if l.file != nil {
		err = l.file.Close()
		l.file = nil
	}
	return err
}

// pandoWriters lists active background writers holding flock leases on store
// under dataDir. Unlocked stale lease files from crashed writers are pruned
// automatically. Any actively locked lease file (even if unreadable) counts as
// an active writer so move fails closed.
func pandoWriters(dataDir, store string) []string {
	storeDir, err := StoreDir(dataDir, store)
	if err != nil {
		return nil
	}
	wdir := filepath.Join(storeDir, writersDirName)
	ents, err := os.ReadDir(wdir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		path := filepath.Join(wdir, e.Name())
		f, lerr := lockDir(path)
		if lerr == nil {
			// Unlocked: the writer that created this file has exited.
			_ = os.Remove(path)
			_ = f.Close()
			continue
		}
		if !errors.Is(lerr, ErrLocked) {
			// Unreadable or unexpected error on a lease file: fail closed.
			out = append(out, fmt.Sprintf("active writer (%s)", e.Name()))
			continue
		}
		raw, rerr := os.ReadFile(path)
		var meta writerLeaseMeta
		if rerr == nil && json.Unmarshal(raw, &meta) == nil && meta.PID > 0 {
			verb := meta.Verb
			if verb == "" {
				verb = "pando writer"
			}
			out = append(out, fmt.Sprintf("PID %d: daisugi %s", meta.PID, verb))
		} else {
			out = append(out, fmt.Sprintf("active writer (%s)", e.Name()))
		}
	}
	return out
}
