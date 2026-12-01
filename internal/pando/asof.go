package pando

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// The as-of bound. A replay of an old message (the steward's shadow run)
// must not read what was logged after that message: by then the store
// holds the answer the replay is meant to make. A scope with AsOf answers
// the view and recall from the messages logged wholly before AsOf, and
// from the summary lines whose every message is such a message.
//
// A summary line that covers any later message is never shown, not even
// cut: its text mixes both sides and cannot be split. The view goes down
// the tree in its place and shows the largest built nodes below it that
// are wholly before AsOf, so the view keeps its shape: coarse in the past,
// fine near AsOf. An earlier message under no shown node is shown word for
// word and clipped, the newest asOfRaw of them, as the live view shows
// messages not in a line yet. Recall still ranks every earlier message.

// asOfRaw is how many raw messages an as-of view shows at most.
const asOfRaw = 20

// bound says which messages and nodes of one chat are before a time.
// A nil bound holds everything.
type bound struct {
	ok []bool
	// later[i] is how many of the messages before i are not before the
	// time, so a span is checked in one step.
	later []int64
}

// boundOf is the bound of c at t; nil when t is zero. A message is before
// t when its stamp plus one second is at or before t: a stamp is cut to
// the second, so the same second may be later than t. A stamp that does
// not read is not before (fail closed).
func boundOf(c *Chat, t time.Time) *bound {
	if t.IsZero() {
		return nil
	}
	b := &bound{ok: make([]bool, len(c.msgs)), later: make([]int64, len(c.msgs)+1)}
	for i, m := range c.msgs {
		d, err := time.Parse(DateLayout, m.date)
		b.ok[i] = err == nil && !d.Add(time.Second).After(t)
		b.later[i+1] = b.later[i]
		if !b.ok[i] {
			b.later[i+1]++
		}
	}
	return b
}

func (b *bound) msg(i int64) bool {
	if b == nil {
		return true
	}
	return i >= 0 && i < int64(len(b.ok)) && b.ok[i]
}

// node says whether every message of id's span is before the time.
func (b *bound) node(id NodeID) bool {
	if b == nil {
		return true
	}
	first, last := id.First(), id.Last()
	if first < 0 || last >= int64(len(b.ok)) {
		return false
	}
	return b.later[last+1]-b.later[first] == 0
}

// asOfStamp is t as the view names it.
func asOfStamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// viewAsOf is the view of the store or branch in dir as it could be read
// at t: the view's lines wholly before t, then the earlier messages no
// shown line covers (the newest asOfRaw), then the live branches, each
// with its newest message before t. "" when nothing was logged before t.
func viewAsOf(dir string, t time.Time) (string, error) {
	var lines []string
	var raw []string
	if hasMain(dir) {
		c, err := OpenReadOnly(dir)
		if err != nil {
			return "", err
		}
		b := boundOf(c, t)
		covered := make([]bool, c.Count())
		var walk func(id NodeID)
		walk = func(id NodeID) {
			if b.node(id) {
				if _, built := c.nodes[id]; built {
					lines = append(lines, c.line(id))
					for i := id.First(); i <= id.Last(); i++ {
						covered[i] = true
					}
					return
				}
			}
			if id.L > 0 {
				walk(NodeID{L: id.L - 1, I: 2 * id.I})
				walk(NodeID{L: id.L - 1, I: 2*id.I + 1})
			}
		}
		for _, id := range c.view.Lines {
			walk(id)
		}
		var left []int64
		for i := int64(0); i < c.Count(); i++ {
			if b.msg(i) && !covered[i] {
				left = append(left, i)
			}
		}
		if len(left) > asOfRaw {
			left = left[len(left)-asOfRaw:]
		}
		for _, i := range left {
			if m, err := c.Message(i); err == nil {
				raw = append(raw, fmt.Sprintf("%d: %s\n", i, clip(flat(m.Text), 300)))
			}
		}
	}
	branches := branchLinesAsOf(dir, t)
	if len(lines) == 0 && len(raw) == 0 && branches == "" {
		return "", nil
	}
	var sb strings.Builder
	viewHead(&sb, dir)
	fmt.Fprintf(&sb, " This view is as of %s: it holds only what was logged before then.\n\n", asOfStamp(t))
	sb.WriteString("<chat>\n")
	for _, l := range lines {
		sb.WriteString(l)
	}
	sb.WriteString("</chat>\n")
	if len(raw) > 0 {
		sb.WriteString("Logged before then and in no line above (newest " + fmt.Sprint(asOfRaw) + " at most; recall finds the rest):\n")
		for _, r := range raw {
			sb.WriteString(r)
		}
	}
	sb.WriteString(branches)
	sb.WriteString("\n" + LineAsk + "\n")
	return sb.String(), nil
}

// branchLinesAsOf is BranchLines at t: each branch open now that logged a
// message before t, with the newest such message, clipped. A branch's
// summary nodes are not used: the newest one may cover later messages.
func branchLinesAsOf(dir string, t time.Time) string {
	var sb strings.Builder
	for _, name := range ListBranches(dir) {
		d := filepath.Join(dir, BranchesDir, name)
		bi, err := ReadBranch(d)
		if err != nil || bi.State != BranchOpen || !hasMain(d) {
			continue
		}
		c, err := OpenReadOnly(d)
		if err != nil {
			continue
		}
		b := boundOf(c, t)
		for i := c.Count() - 1; i >= 0; i-- {
			if !b.msg(i) {
				continue
			}
			m, err := c.Message(i)
			if err != nil {
				break
			}
			if sb.Len() == 0 {
				sb.WriteString(BranchLinesHead)
			}
			fmt.Fprintf(&sb, "- %s: %s\n", name, clip(flat(m.Text), BranchLineBytes))
			break
		}
	}
	return sb.String()
}
