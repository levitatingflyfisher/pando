package pando

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/levitatingflyfisher/pando/internal/embed/lexical"
)

// RecallHit is one answer of recall: a node id (first+count), a score and
// one line of text. It is never a whole raw message: the model zooms next.
type RecallHit struct {
	ID    string
	Score float64
	// Date is when the hit's newest message was logged, UTC to the minute
	// ("2026-11-12 21:00"); "" when unknown.
	Date string
	Line string
}

// hitDate is a logged date (RFC 3339) as a hit shows it: UTC, to the
// minute.
func hitDate(logged string) string {
	if t, err := time.Parse(time.RFC3339Nano, logged); err == nil {
		return t.UTC().Format("2006-01-02 15:04")
	}
	return ""
}

// RecallLineBytes caps the text of one hit.
const RecallLineBytes = 160

// RecallMax is the most hits one recall gives.
const RecallMax = 32

func cosine(a, b []float64, na, nb float64) float64 {
	if na == 0 || nb == 0 {
		return 0
	}
	var d float64
	for i := range a {
		d += a[i] * b[i]
	}
	return d / (na * nb)
}

func norm(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x * x
	}
	return math.Sqrt(s)
}

// Recall ranks the view's summary lines and the raw messages of the chat
// by the lexical matcher (PD-R-5) and gives the best k. A hit with a score
// of 0 is left out. Ties go by id: the older first. A message that is its
// own level-0 view line counts once, as the message.
func (c *Chat) Recall(query string, k int) []RecallHit {
	all := c.recallCands(query, nil)
	if k <= 0 {
		k = 8
	}
	if k > RecallMax {
		k = RecallMax
	}
	if len(all) > k {
		all = all[:k]
	}
	out := make([]RecallHit, len(all))
	for i, a := range all {
		out[i] = a.hit
	}
	return out
}

type recallCand struct {
	branch       string
	first, count int64
	hit          RecallHit
}

// recallCands is every hit of the chat, best first. A bound b leaves out
// each message and summary line it does not hold; nil is no bound.
func (c *Chat) recallCands(query string, b *bound) []recallCand {
	q := lexical.Vector(query)
	nq := norm(q)
	var all []recallCand
	add := func(first, count int64, id, text string) {
		v := lexical.Vector(text)
		s := cosine(q, v, nq, norm(v))
		if s <= 0 {
			return
		}
		line := flat(text)
		if len(line) > RecallLineBytes {
			line = clip(line, RecallLineBytes)
		}
		date := ""
		if last := first + count - 1; last >= 0 && last < int64(len(c.msgs)) {
			date = hitDate(c.msgs[last].date)
		}
		all = append(all, recallCand{"", first, count, RecallHit{ID: id, Score: s, Date: date, Line: line}})
	}
	for _, id := range c.view.Lines {
		if id.L == 0 || !b.node(id) {
			continue
		}
		if n, ok := c.nodes[id]; ok {
			add(id.First(), id.Count(), id.Name(), n.Shown())
		}
	}
	for i := int64(0); i < c.Count(); i++ {
		if !b.msg(i) {
			continue
		}
		m, err := c.Message(i)
		if err != nil {
			continue
		}
		add(i, 1, NodeID{L: 0, I: i}.Name(), m.Text)
	}
	sortCands(all)
	return all
}

// sortCands orders hits: the best score first, then the store itself before
// its branches (by branch path), then the older id, then the smaller node.
func sortCands(all []recallCand) {
	shown := func(s float64) float64 { return math.Round(s * 1000) }
	sort.SliceStable(all, func(a, b int) bool {
		// The score as a hit shows it (three places); a tie goes to the
		// newest, so a superseded claim loses to the later one.
		if sa, sb := shown(all[a].hit.Score), shown(all[b].hit.Score); sa != sb {
			return sa > sb
		}
		if all[a].hit.Date != all[b].hit.Date {
			return all[a].hit.Date > all[b].hit.Date
		}
		if all[a].branch != all[b].branch {
			return all[a].branch < all[b].branch
		}
		if all[a].first != all[b].first {
			return all[a].first > all[b].first
		}
		return all[a].count < all[b].count
	})
}

func nounFor(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Searched is what one recall looked through: the messages and summary
// lines it ranked, and the branches below its top that it opened.
type Searched struct {
	Messages, Lines, Branches int
}

// recallSize is how many messages and summary lines recallCands ranks
// under the bound b (nil: none).
func (c *Chat) recallSize(b *bound) (msgs, lines int) {
	for _, id := range c.view.Lines {
		if id.L == 0 || !b.node(id) {
			continue
		}
		if _, ok := c.nodes[id]; ok {
			lines++
		}
	}
	if b == nil {
		return int(c.Count()), lines
	}
	for i := int64(0); i < c.Count(); i++ {
		if b.msg(i) {
			msgs++
		}
	}
	return msgs, lines
}

// RecallTree is Recall over the store (or branch) in dir and every branch
// below it, open or closed, and never above it. A hit in a branch has the
// id "<branch>:<first>+<count>", the branch named from dir: zoom it with
// that branch. A branch that cannot be read is left out.
func RecallTree(dir, query string, k int) ([]RecallHit, error) {
	hits, _, err := RecallTreeSearched(dir, query, k)
	return hits, err
}

// RecallTreeSearched is RecallTree that also says what it searched.
func RecallTreeSearched(dir, query string, k int) ([]RecallHit, Searched, error) {
	return recallTree(dir, query, k, time.Time{})
}

// recallTree is RecallTreeSearched over the messages logged before asOf
// in each chat (asof.go); the zero time is no bound.
func recallTree(dir, query string, k int, asOf time.Time) ([]RecallHit, Searched, error) {
	var seen Searched
	if k <= 0 {
		k = 8
	}
	if k > RecallMax {
		k = RecallMax
	}
	var all []recallCand
	if hasMain(dir) {
		top, err := OpenReadOnly(dir)
		if err != nil {
			return nil, seen, err
		}
		b := boundOf(top, asOf)
		all = top.recallCands(query, b)
		m, l := top.recallSize(b)
		seen.Messages, seen.Lines = seen.Messages+m, seen.Lines+l
	} else if _, err := os.Stat(dir); err != nil {
		return nil, seen, err
	}
	for _, b := range ListBranches(dir) {
		d, err := ExistingBranch(dir, b)
		if err != nil || !hasMain(d) {
			continue
		}
		c, err := OpenReadOnly(d)
		if err != nil {
			continue
		}
		seen.Branches++
		bb := boundOf(c, asOf)
		m, l := c.recallSize(bb)
		seen.Messages, seen.Lines = seen.Messages+m, seen.Lines+l
		for _, h := range c.recallCands(query, bb) {
			h.branch = b
			h.hit.ID = b + ":" + h.hit.ID
			all = append(all, h)
		}
	}
	sortCands(all)
	if len(all) > k {
		all = all[:k]
	}
	out := make([]RecallHit, len(all))
	for i, a := range all {
		out[i] = a.hit
	}
	return out, seen, nil
}

// SearchedLine is the last line of every recall reply: the store, the scope
// and how much was searched. A branch's reply adds that the store above it
// is out of scope, so "no match" is never read as "never said".
func SearchedLine(storeDir, branch string, s Searched) string {
	where := fmt.Sprintf("the store %q", filepath.Base(storeDir))
	if branch != "" {
		where = fmt.Sprintf("branch %q of %s", branch, where)
	}
	switch s.Branches {
	case 0:
	case 1:
		where += " and its 1 branch"
	default:
		where += fmt.Sprintf(" and its %d branches", s.Branches)
	}
	line := fmt.Sprintf("searched: %s (%d %s, %d %s).", where,
		s.Messages, nounFor(s.Messages, "message", "messages"), s.Lines, nounFor(s.Lines, "summary line", "summary lines"))
	if branch != "" {
		line += " The store above this branch is outside this chat's scope."
	}
	return line
}

// FormatHit is "id<TAB>score<TAB>line", the score to three places.
func FormatHit(h RecallHit) string {
	date := h.Date
	if date == "" {
		date = "-"
	}
	return fmt.Sprintf("%s\t%.3f\t%s\t%s", h.ID, h.Score, date, h.Line)
}
