package pando

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// A node's header is made from its source by rule, never by the model: the
// time span of its messages, the speakers, the chat, and the ids and dates
// the text names (commit hex, board-NNNN, cmd-<hex>, ISO dates and "3 Dec").
// A leaf that is its message word for word has no header.
// The model is asked only what happened and what was decided. The header
// sits beside the line (Node.H), outside the line's byte cap, so the
// content keeps its whole budget; the view shows the two together.

// HeaderRefs caps the ids and dates a header lists. Eight keeps a header
// near 100 bytes with the usual short commit ids; the rest is counted as
// "+N more", so a reader knows there are more and zooms for them.
const HeaderRefs = 8

// headerChats caps the chats a header names.
const headerChats = 2

// headerSpeakers caps the speakers a header names.
const headerSpeakers = 4

// headerOf is the header of node id, made again from every message under
// it. A message that cannot be read leaves the node with no header. A
// leaf whose line is its message word for word has none: its words hold
// its ids, and date(id) gives its time. Every other node is a summary,
// and has one.
func (c *Chat) headerOf(id NodeID) string {
	if id.L == 0 {
		if m, err := c.Message(id.I); err != nil || len(m.Text) <= c.cfg.NodeBytes {
			return ""
		}
	}
	msgs := make([]Message, 0, id.Count())
	for i := id.First(); i <= id.Last(); i++ {
		m, err := c.Message(i)
		if err != nil {
			return ""
		}
		msgs = append(msgs, m)
	}
	return headerFrom(msgs)
}

// headerFrom is the header of a run of messages, oldest first.
func headerFrom(msgs []Message) string {
	var parts []string
	if span := spanOf(msgs); span != "" {
		parts = append(parts, span)
	}
	var who, chats []string
	var refs []string
	seen := map[string]bool{}
	for _, m := range msgs {
		w := m.Who
		if w == "" {
			w = m.Kind
		}
		if w != "" && !seen["w\x00"+w] {
			seen["w\x00"+w] = true
			who = append(who, w)
		}
		if ch := shortChat(m.Chat); ch != "" && !seen["c\x00"+ch] {
			seen["c\x00"+ch] = true
			chats = append(chats, ch)
		}
		for _, r := range refsOf(m.Text) {
			if !seen["r\x00"+r] {
				seen["r\x00"+r] = true
				refs = append(refs, r)
			}
		}
	}
	if len(who) > 0 {
		parts = append(parts, capList(who, headerSpeakers, ", "))
	}
	if len(chats) > 0 {
		parts = append(parts, "chat "+capList(chats, headerChats, ", "))
	}
	if len(refs) > 0 {
		parts = append(parts, capList(refs, HeaderRefs, " "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + flat(strings.Join(parts, " · ")) + "]"
}

// capList joins the first n items and counts the rest as "+N more".
func capList(items []string, n int, sep string) string {
	if len(items) <= n {
		return strings.Join(items, sep)
	}
	return strings.Join(items[:n], sep) + " +" + strconv.Itoa(len(items)-n) + " more"
}

// shortChat is a chat id cut to its first 8 characters.
func shortChat(ch string) string {
	ch = strings.TrimSpace(ch)
	if len(ch) > 8 {
		ch = ch[:8]
	}
	return ch
}

// spanOf is the time of the first and last message, in UTC and short:
// "11-12 21:00", "11-12 21:00–22:14", or "11-12 23:50–11-13 00:10".
func spanOf(msgs []Message) string {
	var first, last time.Time
	for _, m := range msgs {
		t, err := time.Parse(DateLayout, m.Date)
		if err != nil {
			continue
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
		if t.After(last) {
			last = t
		}
	}
	if first.IsZero() {
		return ""
	}
	a := first.UTC().Format("01-02 15:04")
	switch {
	case first.Format("01-02 15:04") == last.Format("01-02 15:04"):
		return a
	case first.Format("2006-01-02") == last.Format("2006-01-02"):
		return a + "–" + last.UTC().Format("15:04")
	}
	return a + "–" + last.UTC().Format("01-02 15:04")
}

// refsOf is the ids and dates a text names, each as written, in the order
// they appear: cmd-<hex>, board-NNNN, commit hex (7 to 40 hex characters
// with a digit and a letter, not part of a dashed id such as a session
// UUID), ISO dates and day-month dates. A plain number is never one.
func refsOf(text string) []string {
	type hit struct {
		at  int
		ref string
	}
	var hits []hit
	for _, re := range [](func() [][]int){
		func() [][]int { return cmdIDRe.FindAllStringIndex(text, -1) },
		func() [][]int { return boardIDRe.FindAllStringIndex(text, -1) },
		func() [][]int { return isoDateRe.FindAllStringIndex(text, -1) },
		func() [][]int { return dayMonRe.FindAllStringIndex(text, -1) },
	} {
		for _, ix := range re() {
			hits = append(hits, hit{ix[0], text[ix[0]:ix[1]]})
		}
	}
	for _, ix := range hexRe.FindAllStringSubmatchIndex(text, -1) {
		a, b := ix[4], ix[5]
		h := text[a:b]
		if b < len(text) && text[b] == '-' {
			continue // the head of a dashed id (a UUID), not a commit
		}
		if strings.ContainsAny(h, "0123456789") && strings.ContainsAny(h, "abcdef") {
			hits = append(hits, hit{a, h})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].at < hits[j].at })
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.ref)
	}
	return out
}

// Shown is the node as a reader sees it: the header, then the line. A node
// built before headers is its line alone.
func (n Node) Shown() string {
	if n.H == "" {
		return n.Text
	}
	return n.H + " " + n.Text
}
