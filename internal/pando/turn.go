package pando

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// TurnEvent is the hook event of a harness whose transcript the hook does
// not read (pi): its extension sends the messages of a turn as they were
// said. The hook logs each once, into the branch the marker or the folder
// names, as it logs a Claude chat; a worker's turn is never logged.
const TurnEvent = "Turn"

// TurnMsg is one message of a Turn event: "user" or "assistant", its text,
// when it was said in Unix milliseconds, and an optional one-line self-summary
// (Line) used as the level-0 Pando node without a model call when it fits.
type TurnMsg struct {
	Role string `json:"role"`
	Text string `json:"text"`
	AtMs int64  `json:"at_ms"`
	Line string `json:"line,omitempty"`
}

// turnName is a harness or session name an act id can carry: no colon, no
// space, and not empty.
var turnName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// TurnMsgsMax is the most messages one Turn event may carry; an event
// with more is refused whole. TurnTextMax is the most bytes of one
// message's text that are kept; a longer text is clipped and ends in "…".
const (
	TurnMsgsMax = 512
	TurnTextMax = 64 << 10
)

// turnHarnesses are the harnesses that may send a Turn event: those whose
// transcript the hook does not read (pi, and sprig, which logs in process
// through HookStore). A harness with a transcript of its own (claude,
// hermes, codex) is logged from that transcript, so a Turn event in its
// name is forged and refused.
var turnHarnesses = map[string]bool{"pi": true, "sprig": true}

// TurnRefused says whether a Turn event is refused whole, before anything
// is made for it: a harness off the list, a session id an act id cannot
// carry, too many messages, or a marker that names one branch while the
// working dir is in another branch's folder. Any process of the user can
// send a Turn event, so each is hostile input (security review, 14 Nov 2026).
func TurnRefused(storeDir, marker string, ev HookEvent) bool {
	if !turnHarnesses[ev.Harness] || !turnName.MatchString(ev.SessionID) || len(ev.Messages) > TurnMsgsMax {
		return true
	}
	m := strings.TrimSpace(marker)
	if m == "" {
		return false
	}
	f := BranchForCwd(storeDir, ev.Cwd)
	return f != "" && f != m
}

// cleanText makes each CR or CRLF a newline, then drops the control
// characters of s: C0 but tab and newline, DEL, C1, the line and paragraph
// separators, and the format characters (Cf: bidi controls, zero-width
// characters). ESC goes, so no ANSI
// sequence reaches an agent's context, and no bidi control turns a line
// round. Every write into the store runs it (keepText), and so does flat.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || isFormat(r) {
			return -1
		}
		return r
	}, crNewline.Replace(s))
}

var crNewline = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// cleanName is cleanText that drops tab and newline too: a folder name.
func cleanName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return -1
		}
		return r
	}, cleanText(s))
}

// turnText is the text of a Turn message as it is kept: cleaned, and at
// most TurnTextMax bytes, a clipped text ending in "…".
func turnText(s string) string {
	s = cleanText(s)
	if len(s) > TurnTextMax {
		s = clip(s, TurnTextMax-len("…")) + "…"
	}
	return s
}

// LogTurn logs the messages of a Turn event the log does not hold. The act
// id is <harness>:<session>:<role>:<at_ms>:<hash>, the hash the first 8
// hex digits of the SHA-256 of the kept text, so a harness that ends a run
// twice (pi's retries) logs each message once, and a sender that guesses
// the id first cannot drop the real message. A message of another role,
// or one with no words, is left out. The user's words are "<harness>
// user", never the owner's: anyone can send a Turn event. A reply keeps
// its own line. It returns how many messages it added.
func (c *Chat) LogTurn(ctx context.Context, ev HookEvent) (int, error) {
	if TurnRefused("", "", ev) {
		return 0, nil
	}
	where := ""
	if ev.Cwd != "" {
		where = " in " + cleanName(filepath.Base(filepath.Clean(ev.Cwd)))
	}
	n := 0
	for _, m := range ev.Messages {
		m.Text = turnText(m.Text)
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		sum := sha256.Sum256([]byte(m.Text))
		kind, who := KindUser, ev.Harness+" user"
		switch m.Role {
		case "user":
		case "assistant":
			kind, who = KindSteward, ev.Harness
		default:
			continue
		}
		meta := Meta{Src: ev.Harness, Chat: ev.SessionID, Who: who, Tag: ev.Harness + " " + m.Role + where}
		if kind == KindSteward {
			if l := strings.TrimSpace(cleanName(m.Line)); l != "" {
				meta.Line = l
			} else {
				meta.Line = ReplyLine(m.Text)
			}
		}
		fresh, err := c.AppendLive(ctx, Live{Kind: kind,
			Text: fmt.Sprintf("%s %s%s: %s", ev.Harness, m.Role, where, m.Text),
			At:   time.UnixMilli(m.AtMs).UTC(),
			Act:  fmt.Sprintf("%s:%s:%s:%d:%s", ev.Harness, ev.SessionID, m.Role, m.AtMs, hex.EncodeToString(sum[:4])),
			Meta: meta})
		if err != nil {
			return n, err
		}
		if fresh {
			n++
		}
	}
	return n, nil
}
