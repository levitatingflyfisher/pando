package pando

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// HookUsageName is the file in the store dir where each hook call adds one
// line: the view it gave, the messages it saved, or the miss and its cause.
// It holds counts only, never store text.
const HookUsageName = "hook-usage.jsonl"

// HookUsage is one line of hook-usage.jsonl.
type HookUsage struct {
	At    string `json:"at"`
	Event string `json:"event"`
	// ViewBytes is the size of the view a SessionStart gave the agent.
	ViewBytes int `json:"view_bytes,omitempty"`
	// Saved is how many new messages a save logged. A save that found
	// nothing new still counts as a save, with Saved 0.
	Saved int `json:"saved"`
	// Miss says why the hook gave no view or saved nothing: "locked" (the
	// store was held past the wait), "error", or "" for none.
	Miss string `json:"miss,omitempty"`
}

// HookUsageSummary sums hook-usage lines.
type HookUsageSummary struct {
	Views      int `json:"views"`
	ViewBytes  int `json:"view_bytes"`
	Saves      int `json:"saves"`
	Saved      int `json:"messages_saved"`
	Misses     int `json:"misses"`
	MissLocked int `json:"misses_locked"`
}

// AvgViewBytes is the mean view size of the views given, 0 when none.
func (s HookUsageSummary) AvgViewBytes() int {
	if s.Views == 0 {
		return 0
	}
	return s.ViewBytes / s.Views
}

// SummarizeHookUsage adds up lines.
func SummarizeHookUsage(lines []HookUsage) HookUsageSummary {
	var s HookUsageSummary
	for _, u := range lines {
		switch {
		case u.Miss != "":
			s.Misses++
			if u.Miss == "locked" {
				s.MissLocked++
			}
		case u.Event == "SessionStart":
			if u.ViewBytes > 0 {
				s.Views++
				s.ViewBytes += u.ViewBytes
			}
		default:
			s.Saves++
			s.Saved += u.Saved
		}
	}
	return s
}

// ReadHookUsage reads the lines of the store at dir dated at or after since
// (the zero time reads all). A torn line is skipped.
func ReadHookUsage(dir string, since time.Time) ([]HookUsage, error) {
	f, err := os.Open(filepath.Join(dir, HookUsageName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []HookUsage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var u HookUsage
		if json.Unmarshal(sc.Bytes(), &u) != nil {
			continue
		}
		if !since.IsZero() {
			t, err := time.Parse(DateLayout, u.At)
			if err != nil || t.Before(since) {
				continue
			}
		}
		out = append(out, u)
	}
	return out, sc.Err()
}

// recordHookUsage appends one line. One short write with O_APPEND, so lines
// from hooks that run at once do not interleave. A failure is ignored: the
// count must never fail the chat.
func recordHookUsage(dir string, u HookUsage) {
	if u.At == "" {
		u.At = time.Now().UTC().Format(DateLayout)
	}
	b, err := json.Marshal(u)
	if err != nil {
		return
	}
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, HookUsageName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// missOf names the cause of a hook's miss.
func missOf(err error) string {
	if errors.Is(err, ErrLocked) {
		return "locked"
	}
	return "error"
}
