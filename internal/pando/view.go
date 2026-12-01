package pando

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// viewState is the view as view.json keeps it: how many messages it
// covers, whether a batch merge is still running, and its lines oldest
// first.
type viewState struct {
	Count int64
	Batch bool
	Lines []NodeID
}

// viewFile is view.json on disk. Each line is an [l, i] pair.
type viewFile struct {
	Count int64      `json:"count"`
	Batch bool       `json:"batch"`
	Lines [][2]int64 `json:"lines"`
}

func (v viewState) encode() ([]byte, error) {
	f := viewFile{Count: v.Count, Batch: v.Batch, Lines: make([][2]int64, len(v.Lines))}
	for k, id := range v.Lines {
		f.Lines[k] = [2]int64{int64(id.L), id.I}
	}
	return encodeLine(f)
}

// readViewFile reads view.json, or returns nil when there is none.
func (c *Chat) readViewFile() (*viewFile, error) {
	data, err := readFile(c.viewPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f viewFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, corrupt("view.json is not valid JSON", fmt.Errorf("pando: %s: %w", c.viewPath(), err))
	}
	return &f, nil
}

// applyView checks a read view.json against the log and takes it. No file
// is an empty view.
func (c *Chat) applyView(f *viewFile) error {
	if f == nil {
		c.view = viewState{}
		return nil
	}
	v := viewState{Count: f.Count, Batch: f.Batch, Lines: make([]NodeID, len(f.Lines))}
	next := int64(0)
	for k, p := range f.Lines {
		if p[0] < 0 || p[0] > maxLevel || p[1] < 0 || p[1] > (int64(1)<<(maxLevel-p[0])) {
			return mismatch(fmt.Errorf("pando: %s: line %d is not a node", c.viewPath(), k))
		}
		id := NodeID{L: int(p[0]), I: p[1]}
		if id.First() != next {
			return mismatch(fmt.Errorf("pando: %s: line %d starts at %d, want %d", c.viewPath(), k, id.First(), next))
		}
		next = id.Last() + 1
		v.Lines[k] = id
	}
	if next != v.Count || v.Count > int64(len(c.msgs)) {
		return mismatch(fmt.Errorf("pando: %s covers %d messages but says %d; the log has %d",
			c.viewPath(), next, v.Count, len(c.msgs)))
	}
	c.view = v
	return nil
}

func (c *Chat) saveView() error {
	data, err := c.view.encode()
	if err != nil {
		return err
	}
	if err := c.atomic(c.viewPath(), data); err != nil {
		return &viewSaveError{err}
	}
	return nil
}

// viewSaveError is a failed save of view.json.
type viewSaveError struct{ err error }

func (e *viewSaveError) Error() string { return e.err.Error() }
func (e *viewSaveError) Unwrap() error { return e.err }

// ViewJSON is view.json as the chat would write it now.
func (c *Chat) ViewJSON() ([]byte, error) { return c.view.encode() }

// ViewLines are the view's nodes, oldest first.
func (c *Chat) ViewLines() []NodeID { return append([]NodeID(nil), c.view.Lines...) }

// flat puts a text on one line, cleaned (cleanText), with each "|" shown
// as "¦" (broken bar), so no text can imitate a view line "id|text".
func flat(s string) string {
	return cleanText(flatPipe.Replace(s))
}

var flatPipe = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "|", "\u00a6")

// extractivePreview builds an instant deterministic summary preview for an
// unbuilt node from its header and boundary messages so view() and zoom()
// never dead-end at Unbuilt while nightly LLM summarization is paused.
func (c *Chat) extractivePreview(id NodeID) string {
	first := id.First()
	last := id.Last()
	if first < 0 || first >= int64(len(c.msgs)) {
		return ""
	}
	if last >= int64(len(c.msgs)) {
		last = int64(len(c.msgs)) - 1
	}
	var parts []string
	if h := c.headerOf(id); h != "" {
		parts = append(parts, h)
	}
	if m, err := c.Message(first); err == nil {
		snippet := strings.TrimSpace(flat(m.Text))
		if len(snippet) > 180 {
			snippet = clip(snippet, 180) + "..."
		}
		if snippet != "" {
			parts = append(parts, snippet)
		}
	}
	if last > first {
		if m, err := c.Message(last); err == nil {
			snippet := strings.TrimSpace(flat(m.Text))
			if len(snippet) > 120 {
				snippet = clip(snippet, 120) + "..."
			}
			if snippet != "" {
				parts = append(parts, "-> "+snippet)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[preview] " + strings.Join(parts, " ")
}

// nodeText returns the shown summary for id, falling back to an instant
// deterministic extractive preview for unbuilt nodes on healthy stores (while
// preserving Unbuilt when a corrupted tree line was skipped on read).
func (c *Chat) nodeText(id NodeID) string {
	if n, ok := c.nodes[id]; ok {
		return n.Shown()
	}
	if len(c.badTree) == 0 {
		if prev := c.extractivePreview(id); prev != "" {
			return prev
		}
	}
	return Unbuilt
}

// line renders one view line: "id+n|text" and a newline.
func (c *Chat) line(id NodeID) string {
	return id.Name() + "|" + flat(c.nodeText(id)) + "\n"
}

// zoomLine renders one child line for Zoom(id, n). When the child node is
// built, it matches c.line(id) byte-for-byte. When the child is unbuilt, it
// produces an instant deterministic extractive preview from the underlying
// messages so logarithmic zoom never dead-ends at "(not summarized yet: zoom it)".
func (c *Chat) zoomLine(id NodeID) string {
	if n, ok := c.nodes[id]; ok {
		return id.Name() + "|" + flat(n.Shown()) + "\n"
	}
	if prev := c.extractivePreview(id); prev != "" {
		return id.Name() + "|" + flat(prev) + "\n"
	}
	return c.line(id)
}

// ViewLine is one rendered view line: its node and its text, "id|text"
// and a newline.
type ViewLine struct {
	ID   NodeID
	Text string
}

// ViewText renders the view's lines with esc applied to the text of each,
// so a summary cannot close the tag around the view. The line that is the
// single node of message skip is left out: the turn that answers that
// message sends it apart. A skip below 0 leaves nothing out. A merged line
// that covers the message stays, since it is a summary and not the words.
func (c *Chat) ViewText(esc func(string) string, skip int64) []ViewLine {
	out := make([]ViewLine, 0, len(c.view.Lines))
	for _, id := range c.view.Lines {
		if skip >= 0 && id.L == 0 && id.I == skip {
			continue
		}
		out = append(out, ViewLine{ID: id, Text: id.Name() + "|" + esc(flat(c.nodeText(id))) + "\n"})
	}
	return out
}

// ViewSize is the size of the view's lines in bytes, the number the
// bounds hold.
func (c *Chat) ViewSize() int {
	s := 0
	for _, id := range c.view.Lines {
		s += len(c.line(id))
	}
	return s
}

// Render is the view as a turn sees it: the lines inside chat tags.
func (c *Chat) Render() string {
	var b strings.Builder
	b.WriteString("<chat>\n")
	for _, id := range c.view.Lines {
		b.WriteString(c.line(id))
	}
	b.WriteString("</chat>\n")
	return b.String()
}

// viewStep adds message t to the view and runs the sawtooth: once the
// view is over ViewMax, a batch merges the most due pairs until it is at
// most ViewMin. A batch that runs out of built pairs goes on at the next
// message.
func (c *Chat) viewStep(t int64) {
	v := &c.view
	v.Lines = append(v.Lines, NodeID{L: 0, I: t})
	v.Count = t + 1
	size := c.ViewSize()
	if size > c.cfg.ViewMax {
		v.Batch = true
	}
	if !v.Batch {
		return
	}
	built := func(id NodeID) bool { _, ok := c.nodes[id]; return ok }
	p := newPlanner(v.Lines, v.Count, built)
	for size > c.cfg.ViewMin {
		k, ok := p.pop()
		if !ok {
			break
		}
		size -= len(c.line(p.ids[k])) + len(c.line(p.ids[p.next[k]]))
		size += len(c.line(p.merge(k)))
	}
	if size <= c.cfg.ViewMin {
		v.Batch = false
	}
	v.Lines = p.lines()
}

// mismatch is a view.json that does not match the log.
func mismatch(err error) error { return corrupt("view.json does not match the log", err) }

// ViewEntry is one view line: the node and its text, as the view holds it.
type ViewEntry struct {
	ID   NodeID
	Text string
}

// ViewEntries is the view as node ids and one-line texts, oldest first.
// A node not built yet has the text Unbuilt.
func (c *Chat) ViewEntries() []ViewEntry {
	out := make([]ViewEntry, 0, len(c.view.Lines))
	for _, id := range c.view.Lines {
		out = append(out, ViewEntry{ID: id, Text: flat(c.nodeText(id))})
	}
	return out
}
