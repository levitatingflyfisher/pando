package pando

import (
	"strconv"
	"strings"
)

// The owner's way: the model that is talking writes the bottom
// line for its own reply, at the end of the reply, so no model loads during
// the day to summarize it. The line becomes the reply's node; the merges
// above run in the nightly batch.

const (
	lineOpen  = "<pando-line>"
	lineClose = "</pando-line>"
)

// LineAsk is what the hook's first context asks of the agent.
var LineAsk = "End each reply with one line for this memory: " + lineOpen +
	"what you did or found, in at most " + strconv.Itoa(DefaultNodeBytes) + " bytes" + lineClose + "."

// ReplyLine is the last <pando-line>...</pando-line> in a reply, trimmed,
// or "" when there is none.
func ReplyLine(text string) string {
	end := strings.LastIndex(text, lineClose)
	if end < 0 {
		return ""
	}
	start := strings.LastIndex(text[:end], lineOpen)
	if start < 0 {
		return ""
	}
	return strings.TrimSpace(text[start+len(lineOpen) : end])
}
