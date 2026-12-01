// Package willow implements Willow BFT hash-graph CRDT rooms for multi-human
// and multi-model sync, wire- and on-disk-compatible across Willow clients.
//
// Each event and summary is stored as one immutable content-addressed JSON
// file under <rooms_root>/<room_id>/:
//
//	<rooms_root>/<room_id>/
//	    room.json
//	    events/<event_id>.json
//	    summaries/<summary_id>.json
//
// Canonical hashing rule:
//
//	canonical_json(obj) = sorted keys, compact "," and ":" separators, raw UTF-8
//	id = sha256(canonical_json(fields))[:24] (lowercase hex)
package willow

import (
	"bytes"
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/levitatingflyfisher/pando/internal/datahome"
)

const (
	RoomVersion              = 1
	DefaultMaxViewBytes      = 32768
	MinViewBytes             = 256
	MaxHTTPBodyBytes         = 16 * 1024 * 1024
	BlobInlineThresholdBytes = 1024
	MaxSummaryChars          = 240
	DefaultHTTPBind          = "127.0.0.1:8097"

	SummaryHint = "Include --summary '...' or end the message with " +
		"<summary>one-line summary</summary> (1-240 chars)."
	PandoMissingNotice = "note: no local pando store found (willow works standalone; " +
		"run 'pando --help' to enable personal memory recall)."

	humanSummaryFallback = "Human prompt"
)

var (
	roomNameRe            = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	hex24Re               = regexp.MustCompile(`^[0-9a-f]{24}$`)
	hexPrefixRe           = regexp.MustCompile(`^[0-9a-f]{4,24}$`)
	branchRe              = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,127}$`)
	sshHostRe             = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@+-]{0,254}$`)
	digitsRe              = regexp.MustCompile(`^[0-9]+$`)
	inlineSummaryTagRe    = regexp.MustCompile(`(?is)<summary>(.*?)</summary>\s*$`)
	trailingSummaryLineRe = regexp.MustCompile("(?i)(?:\r?\n)[ \t]*Summary:[ \t]*([^\r\n]*)[ \t]*$")
	mdPrefixRe            = regexp.MustCompile(`^(?:#{1,6}\s+|[-*+]\s+|>\s+)+`)
	mdRuleOnlyRe          = regexp.MustCompile("^[-*_`~=#]{3,}$")

	validKinds = map[string]bool{
		"human":     true,
		"bot_reply": true,
		"system":    true,
		"lease":     true,
	}
	summaryRequiredKinds = map[string]bool{
		"human":     true,
		"bot_reply": true,
		"system":    true,
	}
	validTransports = map[string]bool{
		"git":  true,
		"ssh":  true,
		"http": true,
		"dir":  true,
	}
)

// RoomError is the base error for Willow room operations.
type RoomError struct {
	Msg  string
	Code string
	Hint string
}

func (e *RoomError) Error() string { return e.Msg }

// ErrorCode returns the structured machine-readable error code.
func (e *RoomError) ErrorCode() string {
	if e.Code != "" {
		return e.Code
	}
	return "room_error"
}

// ToErrorMap returns the structured JSON error object matching Python RoomError.to_error_dict.
func (e *RoomError) ToErrorMap() map[string]any {
	doc := map[string]any{
		"ok":    false,
		"error": e.Msg,
		"code":  e.ErrorCode(),
	}
	if e.Hint != "" {
		doc["hint"] = e.Hint
	}
	return doc
}

// RoomTamperError is returned when an event or summary fails content-hash,
// filename, or room integrity checks.
type RoomTamperError struct {
	Msg  string
	Code string
	Hint string
}

func (e *RoomTamperError) Error() string { return e.Msg }

// ErrorCode returns the structured machine-readable error code.
func (e *RoomTamperError) ErrorCode() string {
	if e.Code != "" {
		return e.Code
	}
	return "room_error"
}

// Unwrap lets callers match RoomTamperError as a RoomError as well.
func (e *RoomTamperError) Unwrap() error {
	return &RoomError{Msg: e.Msg, Code: e.Code, Hint: e.Hint}
}

func roomErr(format string, args ...any) error {
	return &RoomError{Msg: fmt.Sprintf(format, args...), Code: "room_error"}
}

func roomErrCoded(code, hint, format string, args ...any) error {
	return &RoomError{Msg: fmt.Sprintf(format, args...), Code: code, Hint: hint}
}

func tamperErr(format string, args ...any) error {
	return &RoomTamperError{Msg: fmt.Sprintf(format, args...), Code: "room_error"}
}

func tamperErrCoded(code, hint, format string, args ...any) error {
	return &RoomTamperError{Msg: fmt.Sprintf(format, args...), Code: code, Hint: hint}
}

func errorCodeAndHint(err error) (string, string) {
	var te *RoomTamperError
	if errors.As(err, &te) {
		return te.ErrorCode(), te.Hint
	}
	var re *RoomError
	if errors.As(err, &re) {
		return re.ErrorCode(), re.Hint
	}
	return "room_error", ""
}

// CanonicalJSON serializes v in cross-language canonical JSON form:
// keys sorted lexicographically by Unicode code point, compact separators
// ("," and ":"), raw UTF-8 without HTML escaping, and no trailing newline.
func CanonicalJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", roomErr("canonical JSON encode: %v", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// SHA256Hex returns the 64-character lowercase SHA-256 hex digest of UTF-8 text.
func SHA256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// SHA256Hex24 returns the 24-character lowercase SHA-256 hex prefix of UTF-8 text.
func SHA256Hex24(text string) string {
	return SHA256Hex(text)[:24]
}

// ValidateRoomName validates a room identifier and fails closed against path traversal.
func ValidateRoomName(name string) (string, error) {
	if !roomNameRe.MatchString(name) {
		return "", roomErrCoded("invalid_room_name", "", "invalid room name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$", name)
	}
	if strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", roomErrCoded("invalid_room_name", "", "invalid room name %q: path separators and '..' are not allowed", name)
	}
	return name, nil
}

func validateHex24(value, label string) (string, error) {
	if !hex24Re.MatchString(value) {
		return "", roomErrCoded("invalid_hash", "", "invalid %s %q: expected 24 lowercase hex chars", label, value)
	}
	return value, nil
}

// ValidateSummaryValue validates an event payload["summary"] string (1..240 chars,
// single-line trimmed UTF-8, no CR/LF).
func ValidateSummaryValue(summary any, required bool) (string, bool, error) {
	if summary == nil {
		if required {
			return "", false, roomErrCoded("missing_summary", SummaryHint, "missing required event summary")
		}
		return "", false, nil
	}
	s, ok := summary.(string)
	if !ok {
		return "", false, roomErrCoded("invalid_summary", SummaryHint, "event summary must be a string")
	}
	if strings.ContainsAny(s, "\n\r") {
		return "", false, roomErrCoded("invalid_summary", SummaryHint, "event summary must be a single line")
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false, roomErrCoded("missing_summary", SummaryHint, "event summary must be non-empty")
	}
	if s != trimmed {
		return "", false, roomErrCoded("invalid_summary", SummaryHint, "event summary must be trimmed without leading or trailing whitespace")
	}
	runeCount := utf8.RuneCountInString(trimmed)
	if runeCount > MaxSummaryChars {
		return "", false, roomErrCoded("summary_too_long", SummaryHint, "event summary exceeds %d chars (%d chars)", MaxSummaryChars, runeCount)
	}
	return trimmed, true, nil
}

func isPythonSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func isPythonLineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	default:
		return false
	}
}

func pythonSplitLines(text string) []string {
	if text == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if isPythonLineBreak(r) {
			lines = append(lines, text[start:i])
			i += size
			if r == '\r' && i < len(text) && text[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

func collapsePythonWhitespace(line string) string {
	var fields []string
	inField := false
	start := 0
	for i := 0; i < len(line); {
		r, size := utf8.DecodeRuneInString(line[i:])
		if isPythonSpace(r) {
			if inField {
				fields = append(fields, line[start:i])
				inField = false
			}
		} else if !inField {
			start = i
			inField = true
		}
		i += size
	}
	if inField {
		fields = append(fields, line[start:])
	}
	return strings.Join(fields, " ")
}

func trimRightSpaceRunes(runes []rune) []rune {
	end := len(runes)
	for end > 0 && isPythonSpace(runes[end-1]) {
		end--
	}
	return runes[:end]
}

// DeriveHumanSummary synthesizes a clean 1..240 rune single-line summary from
// human prompt text.
func DeriveHumanSummary(text string) string {
	chosen := ""
	for _, rawLine := range pythonSplitLines(text) {
		collapsed := collapsePythonWhitespace(rawLine)
		if collapsed == "" {
			continue
		}
		if strings.HasPrefix(collapsed, "```") || strings.HasPrefix(collapsed, "~~~") || mdRuleOnlyRe.MatchString(collapsed) {
			continue
		}
		cleaned := strings.TrimSpace(mdPrefixRe.ReplaceAllString(collapsed, ""))
		if cleaned != "" {
			chosen = cleaned
			break
		}
	}
	if chosen == "" {
		return humanSummaryFallback
	}

	runes := []rune(chosen)
	if len(runes) <= MaxSummaryChars {
		return chosen
	}

	limit := MaxSummaryChars - 3
	prefixRunes := runes[:limit]
	var cutRunes []rune
	if isPythonSpace(runes[limit]) {
		cutRunes = trimRightSpaceRunes(prefixRunes)
	} else {
		spaceIdx := -1
		for i := len(prefixRunes) - 1; i >= 0; i-- {
			if prefixRunes[i] == ' ' {
				spaceIdx = i
				break
			}
		}
		if spaceIdx >= 20 {
			cutRunes = trimRightSpaceRunes(prefixRunes[:spaceIdx])
		} else {
			cutRunes = trimRightSpaceRunes(prefixRunes)
		}
	}
	if len(cutRunes) == 0 {
		cutRunes = prefixRunes
	}
	return string(cutRunes) + "..."
}

// ExtractSummaryAndText extracts and validates (cleanText, cleanSummary) for a posted event.
// Accepts either an explicit summary pointer or an inline tail inside text using
// <summary>...</summary> or a trailing "Summary: ..." line. When allowAutoSummary is
// true (used for human posts) and no explicit or inline summary is supplied,
// synthesizes a 1..240 rune single-line summary via DeriveHumanSummary. Otherwise
// fails closed if missing, empty, multi-line, or over 240 runes.
func ExtractSummaryAndText(text string, summary *string, allowAutoSummary ...bool) (string, string, error) {
	auto := len(allowAutoSummary) > 0 && allowAutoSummary[0]

	if summary != nil {
		if strings.ContainsAny(*summary, "\n\r") {
			return "", "", roomErrCoded("invalid_summary", SummaryHint, "event summary must be a single line")
		}
		validated, _, err := ValidateSummaryValue(strings.TrimSpace(*summary), true)
		if err != nil {
			return "", "", err
		}
		return text, validated, nil
	}

	if loc := inlineSummaryTagRe.FindStringSubmatchIndex(text); loc != nil {
		inner := text[loc[2]:loc[3]]
		cleanSum := singleLine(inner)
		validated, _, err := ValidateSummaryValue(cleanSum, true)
		if err != nil {
			return "", "", err
		}
		cleanText := strings.TrimRightFunc(text[:loc[0]], unicode.IsSpace)
		return cleanText, validated, nil
	}

	if loc := trailingSummaryLineRe.FindStringSubmatchIndex(text); loc != nil {
		inner := text[loc[2]:loc[3]]
		cleanSum := strings.TrimSpace(inner)
		validated, _, err := ValidateSummaryValue(cleanSum, true)
		if err != nil {
			return "", "", err
		}
		cleanText := strings.TrimRightFunc(text[:loc[0]], unicode.IsSpace)
		return cleanText, validated, nil
	}

	if auto {
		return text, DeriveHumanSummary(text), nil
	}

	return "", "", roomErrCoded("missing_summary", SummaryHint, "missing required event summary")
}

func extractNonNegInt(v any, label string) (int64, error) {
	switch n := v.(type) {
	case int:
		if n < 0 {
			return 0, roomErr("invalid %s %v: expected non-negative integer", label, v)
		}
		return int64(n), nil
	case int64:
		if n < 0 {
			return 0, roomErr("invalid %s %v: expected non-negative integer", label, v)
		}
		return n, nil
	case int32:
		if n < 0 {
			return 0, roomErr("invalid %s %v: expected non-negative integer", label, v)
		}
		return int64(n), nil
	case uint64:
		if n > math.MaxInt64 {
			return 0, roomErr("invalid %s %v: integer overflow", label, v)
		}
		return int64(n), nil
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, roomErr("invalid %s %v: integer overflow", label, v)
		}
		return int64(n), nil
	case json.Number:
		s := n.String()
		if !digitsRe.MatchString(s) {
			return 0, roomErr("invalid %s %q: expected non-negative integer", label, s)
		}
		parsed, err := strconv.ParseInt(s, 10, 64)
		if err != nil || parsed < 0 {
			return 0, roomErr("invalid %s %q: expected non-negative integer", label, s)
		}
		return parsed, nil
	default:
		return 0, roomErr("invalid %s %v: expected non-negative integer", label, v)
	}
}

func decodeJSONUseNumber(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return out, nil
}

// PandoStatus holds the result of checking <data_dir>/pando/ for local stores.
type PandoStatus struct {
	PandoDetected bool `json:"pando_detected"`
	PandoStores   int  `json:"pando_stores"`
}

// ResolveDataDir resolves the active Pando data directory, honoring
// explicit dataDir, then PANDO_HOME, then XDG_DATA_HOME/pando, then ~/.pando.
func ResolveDataDir(dataDir string, getenv func(string) string, home string) string {
	if dataDir != "" {
		return dataDir
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if d := datahome.Usable(getenv("PANDO_HOME"), home); d != "" {
		return d
	}
	dot := filepath.Join(home, ".pando")
	if x := datahome.Usable(getenv("XDG_DATA_HOME"), home); x != "" && !datahome.Exists(dot) {
		return filepath.Join(x, "pando")
	}
	return dot
}

// DetectPandoStatus checks whether any local Pando store exists under <data_dir>/pando/.
func DetectPandoStatus(dataDir string, getenv func(string) string, home string) PandoStatus {
	base := ResolveDataDir(dataDir, getenv, home)
	pandoRoot := filepath.Join(base, "pando")
	count := 0
	fi, err := os.Lstat(pandoRoot)
	if err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
		entries, rerr := os.ReadDir(pandoRoot)
		if rerr == nil {
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				if entry.Type()&os.ModeSymlink == 0 && entry.IsDir() {
					count++
				}
			}
		}
	}
	return PandoStatus{
		PandoDetected: count > 0,
		PandoStores:   count,
	}
}

// DefaultRoomsRoot resolves the rooms directory.
// When root is non-empty it is used directly. Otherwise it returns
// <data_dir>/rooms honoring PANDO_HOME, XDG_DATA_HOME/pando, or ~/.pando.
func DefaultRoomsRoot(root string, getenv func(string) string, home string) string {
	if root != "" {
		return root
	}
	return filepath.Join(ResolveDataDir("", getenv, home), "rooms")
}

// RoomDir resolves and containment-checks the directory for room name.
func RoomDir(name, root string, getenv func(string) string, home string) (string, error) {
	valid, err := ValidateRoomName(name)
	if err != nil {
		return "", err
	}
	baseRaw := DefaultRoomsRoot(root, getenv, home)
	baseAbs, err := filepath.Abs(baseRaw)
	if err != nil {
		return "", roomErr("resolve rooms root: %v", err)
	}
	baseResolved := resolveExistingPrefix(baseAbs)
	targetAbs := filepath.Join(baseResolved, valid)
	targetResolved := resolveExistingPrefix(targetAbs)
	if filepath.Dir(targetResolved) != baseResolved || filepath.Base(targetResolved) != valid {
		return "", roomErr("room path escaped root directory: %q", name)
	}
	return targetResolved, nil
}

func resolveExistingPrefix(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
	}
	return clean
}

func dedupSortStrings(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

// ComputeEventID computes the deterministic 24-hex SHA-256 event identifier.
func ComputeEventID(roomID, author, kind string, payload map[string]any, parents []string, hlcMS int64) (string, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	cleanParents := dedupSortStrings(parents)
	body, err := CanonicalJSON(map[string]any{
		"room_id": roomID,
		"author":  author,
		"kind":    kind,
		"payload": payload,
		"parents": cleanParents,
		"hlc_ms":  hlcMS,
	})
	if err != nil {
		return "", err
	}
	return SHA256Hex24(body), nil
}

// ComputeSummaryID computes the deterministic 24-hex SHA-256 summary identifier.
func ComputeSummaryID(roomID string, spanHashes []string, level int, modelID, summaryText string, hlcMS int64, author string) (string, error) {
	cleanSpan := dedupSortStrings(spanHashes)
	body, err := CanonicalJSON(map[string]any{
		"room_id":      roomID,
		"span_hashes":  cleanSpan,
		"level":        level,
		"model_id":     modelID,
		"summary_text": summaryText,
		"hlc_ms":       hlcMS,
		"author":       author,
	})
	if err != nil {
		return "", err
	}
	return SHA256Hex24(body), nil
}

// RoomEvent is an immutable content-addressed event in a Willow hash-graph room.
// Fields are declared in alphabetical JSON-key order so struct encoding matches
// CanonicalJSON directly.
type RoomEvent struct {
	Author  string         `json:"author"`
	EventID string         `json:"event_id"`
	HLCMS   int64          `json:"hlc_ms"`
	Kind    string         `json:"kind"`
	Parents []string       `json:"parents"`
	Payload map[string]any `json:"payload"`
	RoomID  string         `json:"room_id"`
}

// NewRoomEvent validates fields and constructs a content-addressed RoomEvent.
func NewRoomEvent(roomID, author, kind string, payload map[string]any, parents []string, hlcMS int64) (RoomEvent, error) {
	if _, err := ValidateRoomName(roomID); err != nil {
		return RoomEvent{}, err
	}
	if strings.TrimSpace(author) == "" {
		return RoomEvent{}, roomErrCoded(
			"invalid_author",
			"Provide a non-empty author string (for example 'alice' or 'bot-claude').",
			"event author must be a non-empty string",
		)
	}
	if !validKinds[kind] {
		return RoomEvent{}, roomErrCoded(
			"invalid_kind",
			"Use one of: bot_reply, human, lease, system.",
			"invalid event kind %q: expected one of [bot_reply human lease system]",
			kind,
		)
	}
	if payload == nil {
		return RoomEvent{}, roomErrCoded("invalid_payload", "", "event payload must be a JSON object")
	}
	if _, _, err := ValidateSummaryValue(payload["summary"], summaryRequiredKinds[kind]); err != nil {
		return RoomEvent{}, err
	}
	if hlcMS < 0 {
		return RoomEvent{}, roomErrCoded("invalid_integer", "", "invalid hlc_ms %d: expected non-negative integer", hlcMS)
	}
	validParents := make([]string, 0, len(parents))
	for _, p := range parents {
		vp, err := validateHex24(p, "parent")
		if err != nil {
			return RoomEvent{}, err
		}
		validParents = append(validParents, vp)
	}
	cleanParents := dedupSortStrings(validParents)
	payloadCopy := cloneMap(payload)
	eid, err := ComputeEventID(roomID, author, kind, payloadCopy, cleanParents, hlcMS)
	if err != nil {
		return RoomEvent{}, err
	}
	return RoomEvent{
		Author:  author,
		EventID: eid,
		HLCMS:   hlcMS,
		Kind:    kind,
		Parents: cleanParents,
		Payload: payloadCopy,
		RoomID:  roomID,
	}, nil
}

// ToMap returns the event as a generic JSON map.
func (ev RoomEvent) ToMap() map[string]any {
	parents := ev.Parents
	if parents == nil {
		parents = []string{}
	}
	payload := ev.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	return map[string]any{
		"event_id": ev.EventID,
		"room_id":  ev.RoomID,
		"author":   ev.Author,
		"kind":     ev.Kind,
		"payload":  cloneMap(payload),
		"parents":  append([]string{}, parents...),
		"hlc_ms":   ev.HLCMS,
	}
}

// ParseRoomEvent parses, validates, and hash-verifies a raw JSON event object.
func ParseRoomEvent(raw any, expectedRoomID, expectedEventID string) (RoomEvent, error) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return RoomEvent{}, tamperErrCoded("invalid_json", "", "event record must be a JSON object")
	}
	required := []string{"event_id", "room_id", "author", "kind", "payload", "parents", "hlc_ms"}
	for _, key := range required {
		if _, exists := m[key]; !exists {
			return RoomEvent{}, tamperErrCoded("missing_field", "", "event record missing required field %q", key)
		}
	}
	claimedID, ok := m["event_id"].(string)
	if !ok {
		return RoomEvent{}, tamperErrCoded("invalid_event_id", "", "event_id must be a string")
	}
	roomID, ok := m["room_id"].(string)
	if !ok {
		return RoomEvent{}, tamperErrCoded("invalid_room_name", "", "room_id must be a string")
	}
	if expectedRoomID != "" && roomID != expectedRoomID {
		return RoomEvent{}, tamperErrCoded("room_mismatch", "", "event room mismatch: expected %q, got %q", expectedRoomID, roomID)
	}
	author, ok := m["author"].(string)
	if !ok {
		return RoomEvent{}, tamperErrCoded("invalid_author", "", "author must be a string")
	}
	kind, ok := m["kind"].(string)
	if !ok {
		return RoomEvent{}, tamperErrCoded("invalid_kind", "", "kind must be a string")
	}
	payload, ok := m["payload"].(map[string]any)
	if !ok || payload == nil {
		return RoomEvent{}, tamperErrCoded("invalid_payload", "", "event payload must be a JSON object")
	}
	var parents []string
	switch rp := m["parents"].(type) {
	case []any:
		parents = make([]string, 0, len(rp))
		for _, item := range rp {
			ps, ok := item.(string)
			if !ok {
				return RoomEvent{}, tamperErrCoded("invalid_parents", "", "event parents must be a list of strings")
			}
			parents = append(parents, ps)
		}
	case []string:
		parents = append([]string{}, rp...)
	default:
		return RoomEvent{}, tamperErrCoded("invalid_parents", "", "event parents must be a list of strings")
	}
	hlcMS, err := extractNonNegInt(m["hlc_ms"], "hlc_ms")
	if err != nil {
		return RoomEvent{}, tamperErrCoded("invalid_integer", "", "%s", err.Error())
	}

	ev, err := NewRoomEvent(roomID, author, kind, payload, parents, hlcMS)
	if err != nil {
		code, hint := errorCodeAndHint(err)
		return RoomEvent{}, tamperErrCoded(code, hint, "%s", err.Error())
	}
	if ev.EventID != claimedID {
		return RoomEvent{}, tamperErrCoded(
			"hash_mismatch",
			"Recompute event_id from canonical JSON over (room_id, author, kind, payload, parents, hlc_ms).",
			"event hash mismatch: claimed %q, computed %q",
			claimedID,
			ev.EventID,
		)
	}
	if expectedEventID != "" && ev.EventID != expectedEventID {
		return RoomEvent{}, tamperErrCoded("filename_mismatch", "", "event filename mismatch: expected %q, got %q", expectedEventID, ev.EventID)
	}
	return ev, nil
}

// SummaryNode is an immutable content-addressed summary node in a monotonic G-Set.
type SummaryNode struct {
	Author      string   `json:"author"`
	HLCMS       int64    `json:"hlc_ms"`
	Level       int      `json:"level"`
	ModelID     string   `json:"model_id"`
	RoomID      string   `json:"room_id"`
	SpanHashes  []string `json:"span_hashes"`
	SummaryID   string   `json:"summary_id"`
	SummaryText string   `json:"summary_text"`
}

// NewSummaryNode validates fields and constructs a content-addressed SummaryNode.
func NewSummaryNode(roomID string, spanHashes []string, level int, modelID, summaryText string, hlcMS int64, author string) (SummaryNode, error) {
	if _, err := ValidateRoomName(roomID); err != nil {
		return SummaryNode{}, err
	}
	if len(spanHashes) == 0 {
		return SummaryNode{}, roomErr("summary span_hashes must be non-empty")
	}
	validSpan := make([]string, 0, len(spanHashes))
	for _, h := range spanHashes {
		vh, err := validateHex24(h, "span hash")
		if err != nil {
			return SummaryNode{}, err
		}
		validSpan = append(validSpan, vh)
	}
	cleanSpan := dedupSortStrings(validSpan)
	if level < 0 {
		return SummaryNode{}, roomErr("invalid level %d: expected non-negative integer", level)
	}
	if hlcMS < 0 {
		return SummaryNode{}, roomErr("invalid hlc_ms %d: expected non-negative integer", hlcMS)
	}
	if strings.TrimSpace(modelID) == "" {
		return SummaryNode{}, roomErr("summary model_id must be a non-empty string")
	}
	if strings.TrimSpace(author) == "" {
		return SummaryNode{}, roomErr("summary author must be a non-empty string")
	}
	sid, err := ComputeSummaryID(roomID, cleanSpan, level, modelID, summaryText, hlcMS, author)
	if err != nil {
		return SummaryNode{}, err
	}
	return SummaryNode{
		Author:      author,
		HLCMS:       hlcMS,
		Level:       level,
		ModelID:     modelID,
		RoomID:      roomID,
		SpanHashes:  cleanSpan,
		SummaryID:   sid,
		SummaryText: summaryText,
	}, nil
}

// SpanKey returns the deterministic deduplication key for this summary span.
func (n SummaryNode) SpanKey() string {
	span := n.SpanHashes
	if span == nil {
		span = []string{}
	}
	canon, _ := CanonicalJSON(span)
	return fmt.Sprintf("L%d:%s", n.Level, SHA256Hex24(canon))
}

// ToMap returns the summary node as a generic JSON map.
func (n SummaryNode) ToMap() map[string]any {
	span := n.SpanHashes
	if span == nil {
		span = []string{}
	}
	return map[string]any{
		"summary_id":   n.SummaryID,
		"room_id":      n.RoomID,
		"span_hashes":  append([]string{}, span...),
		"level":        n.Level,
		"model_id":     n.ModelID,
		"summary_text": n.SummaryText,
		"hlc_ms":       n.HLCMS,
		"author":       n.Author,
	}
}

// ParseSummaryNode parses, validates, and hash-verifies a raw JSON summary object.
func ParseSummaryNode(raw any, expectedRoomID, expectedSummaryID string) (SummaryNode, error) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return SummaryNode{}, tamperErr("summary record must be a JSON object")
	}
	required := []string{"summary_id", "room_id", "span_hashes", "level", "model_id", "summary_text", "hlc_ms", "author"}
	for _, key := range required {
		if _, exists := m[key]; !exists {
			return SummaryNode{}, tamperErr("summary record missing required field %q", key)
		}
	}
	claimedID, ok := m["summary_id"].(string)
	if !ok {
		return SummaryNode{}, tamperErr("summary_id must be a string")
	}
	roomID, ok := m["room_id"].(string)
	if !ok {
		return SummaryNode{}, tamperErr("room_id must be a string")
	}
	var spanHashes []string
	switch rs := m["span_hashes"].(type) {
	case []any:
		spanHashes = make([]string, 0, len(rs))
		for _, item := range rs {
			s, ok := item.(string)
			if !ok {
				return SummaryNode{}, tamperErr("summary span_hashes must be a list of strings")
			}
			spanHashes = append(spanHashes, s)
		}
	case []string:
		spanHashes = append([]string{}, rs...)
	default:
		return SummaryNode{}, tamperErr("summary span_hashes must be a list of strings")
	}
	level64, err := extractNonNegInt(m["level"], "level")
	if err != nil {
		return SummaryNode{}, tamperErr("%s", err.Error())
	}
	modelID, ok := m["model_id"].(string)
	if !ok {
		return SummaryNode{}, tamperErr("summary model_id must be a string")
	}
	summaryText, ok := m["summary_text"].(string)
	if !ok {
		return SummaryNode{}, tamperErr("summary_text must be a string")
	}
	hlcMS, err := extractNonNegInt(m["hlc_ms"], "hlc_ms")
	if err != nil {
		return SummaryNode{}, tamperErr("%s", err.Error())
	}
	author, ok := m["author"].(string)
	if !ok {
		return SummaryNode{}, tamperErr("summary author must be a string")
	}

	node, err := NewSummaryNode(roomID, spanHashes, int(level64), modelID, summaryText, hlcMS, author)
	if err != nil {
		return SummaryNode{}, tamperErr("%s", err.Error())
	}
	if node.SummaryID != claimedID {
		return SummaryNode{}, tamperErrCoded("hash_mismatch", "", "summary hash mismatch: claimed %q, computed %q", claimedID, node.SummaryID)
	}
	if expectedSummaryID != "" && node.SummaryID != expectedSummaryID {
		return SummaryNode{}, tamperErrCoded("filename_mismatch", "", "summary filename mismatch: expected %q, got %q", expectedSummaryID, node.SummaryID)
	}
	if expectedRoomID != "" && node.RoomID != expectedRoomID {
		return SummaryNode{}, tamperErrCoded("room_mismatch", "", "summary room mismatch: expected %q, got %q", expectedRoomID, node.RoomID)
	}
	return node, nil
}

func blobPointer(roomID, eventID string, textBytes int) string {
	return fmt.Sprintf("[blob: %d bytes; run 'pando willow show %s %s' for full text]", textBytes, roomID, eventID)
}

func eventTextString(ev RoomEvent) string {
	if t, ok := ev.Payload["text"]; ok && t != nil {
		return fmt.Sprint(t)
	}
	return ""
}

func eventSummaryString(ev RoomEvent) string {
	if s, ok := ev.Payload["summary"]; ok && s != nil {
		return strings.TrimSpace(fmt.Sprint(s))
	}
	return ""
}

func compactEventEntry(roomID string, ev RoomEvent) (RoomEvent, int) {
	rawText := eventTextString(ev)
	textBytes := len(rawText)
	compactPayload := cloneMap(ev.Payload)
	compactPayload["text"] = blobPointer(roomID, ev.EventID, textBytes)
	compactPayload["blob_bytes"] = textBytes
	compactPayload["compacted"] = true
	out := ev
	out.Payload = compactPayload
	return out, textBytes
}

// WillowRoom is an in-memory BFT hash-graph CRDT replica for a single Willow room.
type WillowRoom struct {
	RoomID            string
	Delivered         map[string]RoomEvent
	Quarantine        map[string]RoomEvent
	Rejected          map[string]string
	Summaries         map[string]SummaryNode
	RejectedSummaries map[string]string
	Policy            *CapabilityPolicy
}

// NewWillowRoom constructs an empty verified replica for roomID.
func NewWillowRoom(roomID string) (*WillowRoom, error) {
	valid, err := ValidateRoomName(roomID)
	if err != nil {
		return nil, err
	}
	return &WillowRoom{
		RoomID:            valid,
		Delivered:         make(map[string]RoomEvent),
		Quarantine:        make(map[string]RoomEvent),
		Rejected:          make(map[string]string),
		Summaries:         make(map[string]SummaryNode),
		RejectedSummaries: make(map[string]string),
	}, nil
}

func (r *WillowRoom) before(ev RoomEvent) map[string]struct{} {
	seen := make(map[string]struct{})
	stack := append([]string{}, ev.Parents...)
	for len(stack) > 0 {
		parentID := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := seen[parentID]; ok {
			continue
		}
		seen[parentID] = struct{}{}
		if parentEv, ok := r.Delivered[parentID]; ok {
			stack = append(stack, parentEv.Parents...)
		}
	}
	return seen
}

func (r *WillowRoom) validateBefore(ev RoomEvent) (bool, string) {
	var anc map[string]struct{}
	getBefore := func() map[string]struct{} {
		if anc == nil {
			anc = r.before(ev)
		}
		return anc
	}
	replyRaw, hasReply := ev.Payload["reply_to"]
	var replyStr string
	if hasReply && replyRaw != nil {
		s, ok := replyRaw.(string)
		if !ok || s == "" {
			return false, "reply_to must be a non-empty event_id string"
		}
		replyStr = s
		if _, ok := getBefore()[replyStr]; !ok {
			return false, fmt.Sprintf("reply_to %q not in causal before(u)", replyStr)
		}
	}
	if ev.Kind == "lease" {
		var promptRaw any
		if p, ok := ev.Payload["prompt_id"]; ok && p != nil {
			if ps, ok := p.(string); !ok || ps != "" {
				promptRaw = p
			}
		}
		if promptRaw == nil && replyStr != "" {
			promptRaw = replyStr
		}
		promptID, ok := promptRaw.(string)
		if !ok {
			return false, fmt.Sprintf("lease prompt_id %v not in causal before(u)", promptRaw)
		}
		if _, ok := getBefore()[promptID]; !ok {
			return false, fmt.Sprintf("lease prompt_id %q not in causal before(u)", promptID)
		}
	}
	return true, "ok"
}

// IngestEvent ingests one verified RoomEvent (idempotent and order-independent).
func (r *WillowRoom) IngestEvent(ev RoomEvent) bool {
	if _, ok := r.Delivered[ev.EventID]; ok {
		return false
	}
	if _, ok := r.Rejected[ev.EventID]; ok {
		return false
	}
	if ev.RoomID != r.RoomID {
		r.Rejected[ev.EventID] = fmt.Sprintf("room mismatch: expected %q, got %q", r.RoomID, ev.RoomID)
		return false
	}
	recomputed, err := ComputeEventID(ev.RoomID, ev.Author, ev.Kind, ev.Payload, ev.Parents, ev.HLCMS)
	if err != nil || recomputed != ev.EventID {
		r.Rejected[ev.EventID] = fmt.Sprintf("event hash mismatch: recomputed %q", recomputed)
		return false
	}
	for _, parent := range ev.Parents {
		if _, bad := r.Rejected[parent]; bad {
			r.Rejected[ev.EventID] = fmt.Sprintf("parent %q was rejected", parent)
			return false
		}
	}
	for _, parent := range ev.Parents {
		if _, ok := r.Delivered[parent]; !ok {
			r.Quarantine[ev.EventID] = ev
			return false
		}
	}

	if r.Policy != nil {
		if err := r.Policy.VerifyRoomEvent(ev); err != nil {
			r.Rejected[ev.EventID] = fmt.Sprintf("meadowcap unauthorized: %v", err)
			r.rejectDependents(ev.EventID)
			return false
		}
	}

	ok, reason := r.validateBefore(ev)
	if !ok {
		r.Rejected[ev.EventID] = reason
		r.rejectDependents(ev.EventID)
		return false
	}

	r.Delivered[ev.EventID] = ev
	delete(r.Quarantine, ev.EventID)
	r.drainQuarantine()
	return true
}

func (r *WillowRoom) rejectDependents(rejectedID string) {
	rejectedSet := map[string]struct{}{rejectedID: {}}
	changed := true
	for changed {
		changed = false
		qids := make([]string, 0, len(r.Quarantine))
		for qid := range r.Quarantine {
			qids = append(qids, qid)
		}
		sort.Strings(qids)
		for _, qid := range qids {
			qev := r.Quarantine[qid]
			for _, p := range qev.Parents {
				if _, bad := rejectedSet[p]; bad {
					delete(r.Quarantine, qid)
					r.Rejected[qid] = fmt.Sprintf("parent %q was rejected", rejectedID)
					rejectedSet[qid] = struct{}{}
					changed = true
					break
				}
			}
		}
	}
}

func (r *WillowRoom) drainQuarantine() {
	progressed := true
	for progressed {
		progressed = false
		var ready []RoomEvent
		for _, qev := range r.Quarantine {
			allPresent := true
			for _, p := range qev.Parents {
				if _, ok := r.Delivered[p]; !ok {
					allPresent = false
					break
				}
			}
			if allPresent {
				ready = append(ready, qev)
			}
		}
		sort.Slice(ready, func(i, j int) bool {
			return ready[i].EventID < ready[j].EventID
		})
		for _, qev := range ready {
			delete(r.Quarantine, qev.EventID)
			if r.IngestEvent(qev) {
				progressed = true
			}
		}
	}
}

// IngestRawEvent parses, hash-verifies, and ingests a raw JSON event object.
func (r *WillowRoom) IngestRawEvent(raw any, expectedEventID string) (bool, string) {
	fallbackID := expectedEventID
	if fallbackID == "" {
		if m, ok := raw.(map[string]any); ok {
			if eid, ok := m["event_id"].(string); ok {
				fallbackID = eid
			}
		}
	}
	if fallbackID == "" {
		fallbackID = "invalid"
	}
	ev, err := ParseRoomEvent(raw, r.RoomID, expectedEventID)
	if err != nil {
		r.Rejected[fallbackID] = err.Error()
		return false, err.Error()
	}
	if _, dup := r.Delivered[ev.EventID]; dup {
		return false, "duplicate"
	}
	accepted := r.IngestEvent(ev)
	if accepted {
		return true, "delivered"
	}
	if _, q := r.Quarantine[ev.EventID]; q {
		return false, "quarantined"
	}
	if reason, bad := r.Rejected[ev.EventID]; bad {
		return false, reason
	}
	return false, "rejected"
}

// IngestSummary ingests one verified SummaryNode into the monotonic G-Set.
func (r *WillowRoom) IngestSummary(node SummaryNode) bool {
	if _, ok := r.Summaries[node.SummaryID]; ok {
		return false
	}
	if node.RoomID != r.RoomID {
		r.RejectedSummaries[node.SummaryID] = fmt.Sprintf("room mismatch: expected %q, got %q", r.RoomID, node.RoomID)
		return false
	}
	recomputed, err := ComputeSummaryID(
		node.RoomID, node.SpanHashes, node.Level, node.ModelID, node.SummaryText, node.HLCMS, node.Author,
	)
	if err != nil || recomputed != node.SummaryID {
		r.RejectedSummaries[node.SummaryID] = fmt.Sprintf("summary hash mismatch: recomputed %q", recomputed)
		return false
	}
	r.Summaries[node.SummaryID] = node
	return true
}

// IngestRawSummary parses, hash-verifies, and ingests a raw JSON summary object.
func (r *WillowRoom) IngestRawSummary(raw any, expectedSummaryID string) (bool, string) {
	fallbackID := expectedSummaryID
	if fallbackID == "" {
		if m, ok := raw.(map[string]any); ok {
			if sid, ok := m["summary_id"].(string); ok {
				fallbackID = sid
			}
		}
	}
	if fallbackID == "" {
		fallbackID = "invalid"
	}
	node, err := ParseSummaryNode(raw, r.RoomID, expectedSummaryID)
	if err != nil {
		r.RejectedSummaries[fallbackID] = err.Error()
		return false, err.Error()
	}
	if _, dup := r.Summaries[node.SummaryID]; dup {
		return false, "duplicate"
	}
	accepted := r.IngestSummary(node)
	if accepted {
		return true, "delivered"
	}
	if reason, bad := r.RejectedSummaries[node.SummaryID]; bad {
		return false, reason
	}
	return false, "rejected"
}

// GetEvent returns a delivered event by exact 24-hex id or unambiguous >=4-char hex prefix.
func (r *WillowRoom) GetEvent(eventIDOrPrefix string) (RoomEvent, error) {
	key := strings.ToLower(strings.TrimSpace(eventIDOrPrefix))
	if ev, ok := r.Delivered[key]; ok {
		return ev, nil
	}
	if hexPrefixRe.MatchString(key) {
		var matches []RoomEvent
		for eid, ev := range r.Delivered {
			if strings.HasPrefix(eid, key) {
				matches = append(matches, ev)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return RoomEvent{}, roomErrCoded(
				"ambiguous_event_id",
				"",
				"ambiguous event_id prefix %q: matches %d events",
				key,
				len(matches),
			)
		}
	}
	return RoomEvent{}, roomErrCoded(
		"event_not_found",
		"",
		"event %q not found in room %q",
		eventIDOrPrefix,
		r.RoomID,
	)
}

// Heads returns sorted event IDs that have no delivered children.
func (r *WillowRoom) Heads() []string {
	cited := make(map[string]struct{})
	for _, ev := range r.Delivered {
		for _, p := range ev.Parents {
			cited[p] = struct{}{}
		}
	}
	heads := make([]string, 0)
	for eid := range r.Delivered {
		if _, ok := cited[eid]; !ok {
			heads = append(heads, eid)
		}
	}
	sort.Strings(heads)
	return heads
}

// CanonicalSummaries returns the deterministic winning summary per SpanKey.
func (r *WillowRoom) CanonicalSummaries() []SummaryNode {
	best := make(map[string]SummaryNode)
	for _, node := range r.Summaries {
		key := node.SpanKey()
		cur, ok := best[key]
		if !ok || node.HLCMS > cur.HLCMS || (node.HLCMS == cur.HLCMS && node.SummaryID > cur.SummaryID) {
			best[key] = node
		}
	}
	out := make([]SummaryNode, 0, len(best))
	for _, node := range best {
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Level != out[j].Level {
			return out[i].Level < out[j].Level
		}
		if out[i].HLCMS != out[j].HLCMS {
			return out[i].HLCMS < out[j].HLCMS
		}
		return out[i].SummaryID < out[j].SummaryID
	})
	return out
}

// LatestSummary returns the newest canonical summary text or newest event summary.
func (r *WillowRoom) LatestSummary() string {
	canon := r.CanonicalSummaries()
	if len(canon) > 0 {
		return canon[len(canon)-1].SummaryText
	}
	ordered := r.OrderedEvents()
	for i := len(ordered) - 1; i >= 0; i-- {
		if s, ok := ordered[i].Payload["summary"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// Digest returns the order-independent 64-char SHA-256 over all delivered
// events and summaries.
func (r *WillowRoom) Digest() string {
	events := make([]string, 0, len(r.Delivered))
	for eid := range r.Delivered {
		events = append(events, eid)
	}
	sort.Strings(events)

	summaries := make([]string, 0, len(r.Summaries))
	for sid := range r.Summaries {
		summaries = append(summaries, sid)
	}
	sort.Strings(summaries)

	canon, _ := CanonicalJSON(map[string]any{
		"room_id":   r.RoomID,
		"events":    events,
		"summaries": summaries,
	})
	return SHA256Hex(canon)
}

// Manifest returns the lightweight room manifest (< 1 KB typical) for delta sync.
func (r *WillowRoom) Manifest() map[string]any {
	events := make([]string, 0, len(r.Delivered))
	for eid := range r.Delivered {
		events = append(events, eid)
	}
	sort.Strings(events)

	summaries := make([]string, 0, len(r.Summaries))
	for sid := range r.Summaries {
		summaries = append(summaries, sid)
	}
	sort.Strings(summaries)

	return map[string]any{
		"room_id":     r.RoomID,
		"digest":      r.Digest(),
		"heads":       r.Heads(),
		"event_ids":   events,
		"summary_ids": summaries,
	}
}

type topoItem struct {
	hlcMS   int64
	eventID string
}

type topoHeap []topoItem

func (h topoHeap) Len() int { return len(h) }
func (h topoHeap) Less(i, j int) bool {
	if h[i].hlcMS != h[j].hlcMS {
		return h[i].hlcMS < h[j].hlcMS
	}
	return h[i].eventID < h[j].eventID
}
func (h topoHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *topoHeap) Push(x any)   { *h = append(*h, x.(topoItem)) }
func (h *topoHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// OrderedEvents returns all delivered events in deterministic causal
// topological order (Kahn's algorithm tie-broken by hlc_ms, then event_id).
func (r *WillowRoom) OrderedEvents() []RoomEvent {
	inDegree := make(map[string]int, len(r.Delivered))
	children := make(map[string][]string, len(r.Delivered))
	for eid, ev := range r.Delivered {
		deg := 0
		for _, parent := range ev.Parents {
			if _, ok := r.Delivered[parent]; ok {
				deg++
				children[parent] = append(children[parent], eid)
			}
		}
		inDegree[eid] = deg
	}

	h := &topoHeap{}
	for eid, deg := range inDegree {
		if deg == 0 {
			*h = append(*h, topoItem{hlcMS: r.Delivered[eid].HLCMS, eventID: eid})
		}
	}
	heap.Init(h)

	out := make([]RoomEvent, 0, len(r.Delivered))
	for h.Len() > 0 {
		item := heap.Pop(h).(topoItem)
		out = append(out, r.Delivered[item.eventID])
		for _, childID := range children[item.eventID] {
			inDegree[childID]--
			if inDegree[childID] == 0 {
				heap.Push(h, topoItem{hlcMS: r.Delivered[childID].HLCMS, eventID: childID})
			}
		}
	}
	return out
}

// ElectResponder deterministically elects one responder for promptEventID
// using lowest SHA-256 priority hash.
func (r *WillowRoom) ElectResponder(promptEventID string, candidates []string, epoch int) (string, error) {
	if _, ok := r.Delivered[promptEventID]; !ok {
		return "", nil
	}
	if epoch < 0 {
		return "", roomErr("invalid epoch %d: expected non-negative integer", epoch)
	}
	cleanSet := make(map[string]struct{})
	for _, c := range candidates {
		trimmed := strings.TrimSpace(c)
		if trimmed != "" {
			cleanSet[trimmed] = struct{}{}
		}
	}
	if len(cleanSet) > 0 {
		clean := make([]string, 0, len(cleanSet))
		for c := range cleanSet {
			clean = append(clean, c)
		}
		sort.Strings(clean)
		bestBot := clean[0]
		bestPrio := SHA256Hex(fmt.Sprintf("%s:%s:%d:%s", r.RoomID, promptEventID, epoch, bestBot))
		for _, bot := range clean[1:] {
			prio := SHA256Hex(fmt.Sprintf("%s:%s:%d:%s", r.RoomID, promptEventID, epoch, bot))
			if prio < bestPrio || (prio == bestPrio && bot < bestBot) {
				bestBot = bot
				bestPrio = prio
			}
		}
		return bestBot, nil
	}

	type leaseClaim struct {
		epoch   int64
		prio    string
		eventID string
		author  string
	}
	var claims []leaseClaim
	for _, ev := range r.Delivered {
		if ev.Kind != "lease" {
			continue
		}
		target, _ := ev.Payload["prompt_id"].(string)
		if target == "" {
			target, _ = ev.Payload["reply_to"].(string)
		}
		if target != promptEventID {
			continue
		}
		var evEpoch int64
		if rawEp, exists := ev.Payload["epoch"]; exists {
			parsed, err := extractNonNegInt(rawEp, "epoch")
			if err != nil {
				continue
			}
			evEpoch = parsed
		}
		prio := SHA256Hex(fmt.Sprintf("%s:%s:%d:%s", r.RoomID, promptEventID, evEpoch, ev.Author))
		claims = append(claims, leaseClaim{
			epoch:   evEpoch,
			prio:    prio,
			eventID: ev.EventID,
			author:  ev.Author,
		})
	}
	if len(claims) == 0 {
		return "", nil
	}
	maxEpoch := claims[0].epoch
	for _, c := range claims[1:] {
		if c.epoch > maxEpoch {
			maxEpoch = c.epoch
		}
	}
	var winner *leaseClaim
	for i := range claims {
		c := &claims[i]
		if c.epoch != maxEpoch {
			continue
		}
		if winner == nil || c.prio < winner.prio || (c.prio == winner.prio && c.eventID < winner.eventID) {
			winner = c
		}
	}
	if winner == nil {
		return "", nil
	}
	return winner.author, nil
}

// MaxHLCMS returns the largest HLC timestamp across all delivered events and summaries.
func (r *WillowRoom) MaxHLCMS() int64 {
	var top int64
	for _, ev := range r.Delivered {
		if ev.HLCMS > top {
			top = ev.HLCMS
		}
	}
	for _, node := range r.Summaries {
		if node.HLCMS > top {
			top = node.HLCMS
		}
	}
	return top
}

// ViewSummary is the summary shape embedded inside a bounded RoomView.
type ViewSummary struct {
	Author      string `json:"author"`
	HLCMS       int64  `json:"hlc_ms"`
	Level       int    `json:"level"`
	ModelID     string `json:"model_id"`
	SummaryID   string `json:"summary_id"`
	SummaryText string `json:"summary_text"`
}

// RoomView is a deterministic bounded view strictly <= maxBytes UTF-8 JSON.
type RoomView struct {
	Digest       string        `json:"digest"`
	EventCount   int           `json:"event_count"`
	Events       []RoomEvent   `json:"events"`
	Heads        []string      `json:"heads"`
	RoomID       string        `json:"room_id"`
	Summaries    []ViewSummary `json:"summaries"`
	SummaryCount int           `json:"summary_count"`
	Truncated    bool          `json:"truncated"`
}

func encodedLen(v any) int {
	s, _ := CanonicalJSON(v)
	return len(s)
}

// RenderView renders a deterministic room view strictly <= maxBytes UTF-8 JSON.
// Events whose text exceeds BlobInlineThresholdBytes (1024 UTF-8 bytes), or older
// events trimmed to fit maxBytes, keep their required summary intact while replacing
// bulky text with a "pando willow show" pointer.
func (r *WillowRoom) RenderView(maxBytes int) (RoomView, error) {
	if maxBytes < MinViewBytes {
		return RoomView{}, roomErr("max_bytes must be >= %d, got %d", MinViewBytes, maxBytes)
	}
	view := RoomView{
		Digest:       r.Digest(),
		EventCount:   len(r.Delivered),
		Events:       []RoomEvent{},
		Heads:        r.Heads(),
		RoomID:       r.RoomID,
		Summaries:    []ViewSummary{},
		SummaryCount: len(r.Summaries),
		Truncated:    false,
	}

	for len(view.Heads) > 0 && encodedLen(view) > maxBytes {
		view.Heads = view.Heads[:len(view.Heads)-1]
		view.Truncated = true
	}

	baseLen := encodedLen(view)
	summaryBudget := int(float64(maxBytes-baseLen) * 0.4)
	if summaryBudget < 0 {
		summaryBudget = 0
	}
	summaryLimit := baseLen + summaryBudget

	canonSummaries := r.CanonicalSummaries()
	keptSummaries := []ViewSummary{}
	for i := len(canonSummaries) - 1; i >= 0; i-- {
		node := canonSummaries[i]
		entry := ViewSummary{
			Author:      node.Author,
			HLCMS:       node.HLCMS,
			Level:       node.Level,
			ModelID:     node.ModelID,
			SummaryID:   node.SummaryID,
			SummaryText: node.SummaryText,
		}
		cand := view
		cand.Summaries = append([]ViewSummary{entry}, keptSummaries...)
		if encodedLen(cand) <= summaryLimit {
			keptSummaries = cand.Summaries
		} else {
			view.Truncated = true
			break
		}
	}
	view.Summaries = keptSummaries

	ordered := r.OrderedEvents()
	allInlineSized := true
	for _, ev := range ordered {
		if len(eventTextString(ev)) > BlobInlineThresholdBytes {
			allInlineSized = false
			break
		}
	}
	if allInlineSized {
		cand := view
		cand.Events = ordered
		if encodedLen(cand) <= maxBytes {
			view.Events = ordered
			if len(keptSummaries) < len(canonSummaries) {
				view.Truncated = true
				for len(view.Events) > 0 && encodedLen(view) > maxBytes {
					view.Events = view.Events[1:]
				}
			}
			return view, nil
		}
	}

	baseUsed := encodedLen(view)
	rem := maxBytes - baseUsed
	if rem < 0 {
		rem = 0
	}
	fullLimit := baseUsed + int(float64(rem)*0.75)

	keptEvents := []RoomEvent{}
	compactMode := false
	totalEvents := len(ordered)
	for idx := 0; idx < totalEvents; idx++ {
		ev := ordered[totalEvents-1-idx]
		compactEntry, textBytes := compactEventEntry(r.RoomID, ev)
		hasOlder := idx+1 < totalEvents
		forceCompact := compactMode || textBytes > BlobInlineThresholdBytes

		if !forceCompact {
			cand := view
			cand.Events = append([]RoomEvent{ev}, keptEvents...)
			candLen := encodedLen(cand)
			if candLen <= maxBytes && (idx == 0 || !hasOlder || candLen <= fullLimit) {
				keptEvents = cand.Events
				continue
			}
			compactMode = true
		}

		candCompact := view
		candCompact.Truncated = true
		candCompact.Events = append([]RoomEvent{compactEntry}, keptEvents...)
		if encodedLen(candCompact) <= maxBytes {
			keptEvents = candCompact.Events
			view.Truncated = true
			continue
		}

		if idx == 0 {
			if clipped, ok := clipEventToFit(view, compactEntry, maxBytes); ok {
				keptEvents = []RoomEvent{clipped}
			}
		}
		view.Truncated = true
		break
	}
	view.Events = keptEvents

	if len(keptEvents) < len(ordered) || len(keptSummaries) < len(canonSummaries) {
		view.Truncated = true
	}
	for len(view.Events) > 0 && encodedLen(view) > maxBytes {
		view.Events = view.Events[1:]
		view.Truncated = true
	}
	for len(view.Summaries) > 0 && encodedLen(view) > maxBytes {
		view.Summaries = view.Summaries[1:]
		view.Truncated = true
	}
	return view, nil
}

func clipEventToFit(baseView RoomView, entry RoomEvent, maxBytes int) (RoomEvent, bool) {
	text, _ := entry.Payload["text"].(string)
	runes := []rune(text)
	lo, hi := 0, len(runes)
	var best RoomEvent
	found := false
	for lo <= hi {
		mid := (lo + hi) / 2
		trimmedPayload := cloneMap(entry.Payload)
		trimmedPayload["text"] = string(runes[:mid]) + "..."
		candEntry := entry
		candEntry.Payload = trimmedPayload
		candView := baseView
		candView.Truncated = true
		candView.Events = []RoomEvent{candEntry}
		if encodedLen(candView) <= maxBytes {
			best = candEntry
			found = true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, found
}

// RenderMarkdown renders a bounded markdown view strictly <= maxBytes UTF-8 bytes.
func (r *WillowRoom) RenderMarkdown(maxBytes int) (string, error) {
	if maxBytes < MinViewBytes {
		return "", roomErr("max_bytes must be >= %d, got %d", MinViewBytes, maxBytes)
	}
	headsList := r.Heads()
	limit := len(headsList)
	if limit > 8 {
		limit = 8
	}
	previews := make([]string, 0, limit)
	for _, h := range headsList[:limit] {
		if len(h) > 8 {
			previews = append(previews, h[:8])
		} else {
			previews = append(previews, h)
		}
	}
	headsPreview := strings.Join(previews, ", ")
	if len(headsList) > 8 {
		headsPreview += fmt.Sprintf(", +%d more", len(headsList)-8)
	}
	if headsPreview == "" {
		headsPreview = "none"
	}

	header := strings.Join([]string{
		fmt.Sprintf("# Willow Room: %s", r.RoomID),
		fmt.Sprintf("- Digest: `%s`", r.Digest()),
		fmt.Sprintf("- Events: %d | Summaries: %d | Heads: %s", len(r.Delivered), len(r.Summaries), headsPreview),
	}, "\n") + "\n"

	ordered := r.OrderedEvents()
	canonSummaries := r.CanonicalSummaries()
	summaryLines := make([]string, 0, len(canonSummaries))
	for _, n := range canonSummaries {
		summaryLines = append(summaryLines, fmt.Sprintf("- [L%d | %s | %s] %s", n.Level, n.ModelID, n.Author, singleLine(n.SummaryText)))
	}

	omittedNote := fmt.Sprintf("_(older events omitted to stay within %d bytes)_\n", maxBytes)
	assemble := func(sLines, eLines []string, truncated bool) string {
		var sb strings.Builder
		sb.WriteString(header)
		if len(sLines) > 0 {
			sb.WriteString("\n## Summaries\n")
			sb.WriteString(strings.Join(sLines, "\n"))
			sb.WriteByte('\n')
		}
		if len(eLines) > 0 || truncated {
			sb.WriteString("\n## Recent Events\n")
			if truncated {
				sb.WriteString(omittedNote)
			}
			if len(eLines) > 0 {
				sb.WriteString(strings.Join(eLines, "\n"))
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	keptSummaries := []string{}
	summaryCap := int(float64(maxBytes) * 0.4)
	if len(header) > summaryCap {
		summaryCap = len(header)
	}
	truncated := false
	for i := len(summaryLines) - 1; i >= 0; i-- {
		line := summaryLines[i]
		trial := assemble(append([]string{line}, keptSummaries...), nil, false)
		if len(trial) <= summaryCap {
			keptSummaries = append([]string{line}, keptSummaries...)
		} else {
			truncated = true
			break
		}
	}

	totalEvents := len(ordered)
	allInlineSized := true
	for _, ev := range ordered {
		if len(eventTextString(ev)) > BlobInlineThresholdBytes {
			allInlineSized = false
			break
		}
	}
	if allInlineSized {
		allLines := make([]string, 0, totalEvents)
		for _, ev := range ordered {
			allLines = append(allLines, formatEventMDLine(r.RoomID, ev, false))
		}
		fullDoc := assemble(keptSummaries, allLines, truncated)
		if len(fullDoc) <= maxBytes {
			return fullDoc, nil
		}
	}

	baseMDLen := len(assemble(keptSummaries, nil, true))
	remMD := maxBytes - baseMDLen
	if remMD < 0 {
		remMD = 0
	}
	fullMDLimit := baseMDLen + int(float64(remMD)*0.75)

	keptEvents := []string{}
	compactMode := false
	for idx := 0; idx < totalEvents; idx++ {
		ev := ordered[totalEvents-1-idx]
		textBytes := len(eventTextString(ev))
		hasMore := idx+1 < totalEvents
		forceCompact := compactMode || textBytes > BlobInlineThresholdBytes

		if !forceCompact {
			fullLine := formatEventMDLine(r.RoomID, ev, false)
			trial := assemble(keptSummaries, append([]string{fullLine}, keptEvents...), truncated || hasMore)
			trialLen := len(trial)
			if trialLen <= maxBytes && (idx == 0 || !hasMore || trialLen <= fullMDLimit) {
				keptEvents = append([]string{fullLine}, keptEvents...)
				continue
			}
			compactMode = true
		}

		compactLine := formatEventMDLine(r.RoomID, ev, true)
		trialCompact := assemble(keptSummaries, append([]string{compactLine}, keptEvents...), truncated || hasMore)
		if len(trialCompact) <= maxBytes {
			keptEvents = append([]string{compactLine}, keptEvents...)
			continue
		}

		if idx == 0 {
			baseLen := len(assemble(keptSummaries, nil, true))
			avail := maxBytes - baseLen - 8
			if avail > 24 {
				keptEvents = []string{utf8Truncate(compactLine, avail) + "..."}
			}
		}
		truncated = true
		break
	}

	result := assemble(keptSummaries, keptEvents, truncated || len(keptEvents) < totalEvents)
	if len(result) > maxBytes {
		result = utf8Truncate(result, maxBytes)
	}
	return result, nil
}

func singleLine(text string) string {
	return strings.TrimSpace(strings.Join(splitLines(text), " "))
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func formatEventMDLine(roomID string, ev RoomEvent, compact bool) string {
	metaParts := []string{ev.Kind}
	if model, ok := ev.Payload["model"]; ok && model != nil && fmt.Sprint(model) != "" {
		metaParts = append(metaParts, fmt.Sprintf("model=%v", model))
	}
	if replyTo, ok := ev.Payload["reply_to"]; ok && replyTo != nil && fmt.Sprint(replyTo) != "" {
		rs := fmt.Sprint(replyTo)
		if len(rs) > 8 {
			rs = rs[:8]
		}
		metaParts = append(metaParts, "reply_to="+rs)
	}
	rawText := eventTextString(ev)
	textBytes := len(rawText)
	summary := eventSummaryString(ev)
	shortID := ev.EventID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	if compact {
		pointer := blobPointer(roomID, ev.EventID, textBytes)
		body := pointer
		if summary != "" {
			body = summary + " " + pointer
		}
		return fmt.Sprintf("- [%s] %s (%s): %s", shortID, ev.Author, strings.Join(metaParts, " "), body)
	}
	text := singleLine(rawText)
	var body string
	if summary != "" && summary != text {
		if text != "" {
			body = text + " | summary: " + summary
		} else {
			body = summary
		}
	} else if text != "" {
		body = text
	} else {
		body = summary
	}
	return fmt.Sprintf("- [%s] %s (%s): %s", shortID, ev.Author, strings.Join(metaParts, " "), body)
}

func utf8Truncate(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := 0
	for i := range text {
		_, size := utf8.DecodeRuneInString(text[i:])
		if i+size > maxBytes {
			break
		}
		cut = i + size
	}
	return text[:cut]
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = cloneValue(elem)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

func atomicWriteJSON(path string, data any) error {
	return atomicWriteJSONWithMode(path, data, 0)
}

func atomicWriteJSONWithMode(path string, data any, mode os.FileMode) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return roomErr("mkdir %s: %v", parent, err)
	}
	canon, err := CanonicalJSON(data)
	if err != nil {
		return err
	}
	content := []byte(canon + "\n")
	tmp, err := os.CreateTemp(parent, ".tmp-*.json")
	if err != nil {
		return roomErr("create temp file in %s: %v", parent, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if mode != 0 {
		if err := tmp.Chmod(mode); err != nil {
			_ = tmp.Close()
			cleanup()
			return roomErr("chmod temp file: %v", err)
		}
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return roomErr("write temp file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return roomErr("close temp file: %v", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return roomErr("rename %s -> %s: %v", tmpName, path, err)
	}
	return nil
}

// RemoteConfig holds a validated saved remote configuration in room.json.
// Fields are declared in alphabetical JSON-key order for canonical serialization.
type RemoteConfig struct {
	AuthToken string `json:"auth_token,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Target    string `json:"target"`
	Transport string `json:"transport"`
}

// InviteConfig holds a parsed and validated willow:// invite URI.
type InviteConfig struct {
	RoomID string
	RemoteConfig
}

// ValidateRemoteConfig validates and normalizes a room remote configuration.
func ValidateRemoteConfig(transport, target, branch, authToken string) (RemoteConfig, error) {
	if !validTransports[transport] {
		return RemoteConfig{}, roomErrCoded(
			"invalid_transport",
			"",
			"invalid transport %q: expected one of [dir git http ssh]",
			transport,
		)
	}
	if strings.TrimSpace(target) == "" {
		return RemoteConfig{}, roomErrCoded("invalid_remote", "", "remote target must be a non-empty string")
	}
	if strings.ContainsAny(target, "\n\r\x00") {
		return RemoteConfig{}, roomErrCoded("invalid_remote", "", "remote target must not contain control characters")
	}
	cfg := RemoteConfig{Transport: transport}
	switch transport {
	case "git":
		normTarget, err := validateGitURL(target)
		if err != nil {
			return RemoteConfig{}, err
		}
		if branch == "" {
			branch = "main"
		}
		normBranch, err := validateBranch(branch)
		if err != nil {
			return RemoteConfig{}, err
		}
		cfg.Target = normTarget
		cfg.Branch = normBranch
	case "ssh":
		if _, _, err := ParseSSHTarget(target); err != nil {
			return RemoteConfig{}, err
		}
		cfg.Target = strings.TrimSpace(target)
	case "http":
		normURL, err := validateHTTPURL(target)
		if err != nil {
			return RemoteConfig{}, err
		}
		cfg.Target = normURL
		if authToken != "" {
			if strings.ContainsAny(authToken, "\n\r") {
				return RemoteConfig{}, roomErrCoded("invalid_auth_token", "", "invalid auth_token")
			}
			cfg.AuthToken = authToken
		}
	case "dir":
		rawDir := strings.TrimSpace(target)
		if strings.HasPrefix(rawDir, "-") {
			return RemoteConfig{}, roomErrCoded("invalid_remote", "", "invalid dir target %q", rawDir)
		}
		cfg.Target = rawDir
	}
	return cfg, nil
}

func readRoomMeta(rdir string) (map[string]any, error) {
	metaPath := filepath.Join(rdir, "room.json")
	st, err := os.Stat(metaPath)
	if err != nil || st.IsDir() {
		return nil, roomErrCoded("room_not_found", "", "no Willow room at %s: missing room.json", rdir)
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, roomErrCoded("invalid_room_meta", "", "unreadable room.json at %s: %v", metaPath, err)
	}
	decoded, err := decodeJSONUseNumber(raw)
	if err != nil {
		return nil, roomErrCoded("invalid_room_meta", "", "unreadable room.json at %s: %v", metaPath, err)
	}
	meta, ok := decoded.(map[string]any)
	if !ok {
		return nil, roomErrCoded("invalid_room_meta", "", "invalid room.json at %s: expected JSON object", metaPath)
	}
	rid, ok := meta["room_id"].(string)
	if !ok {
		return nil, roomErrCoded("invalid_room_name", "", "invalid room_id in %s", metaPath)
	}
	if _, err := ValidateRoomName(rid); err != nil {
		return nil, err
	}
	return meta, nil
}

// ReadRoomRemote reads and validates the saved remote config from room.json, if any.
func ReadRoomRemote(rdir string) (*RemoteConfig, error) {
	meta, err := readRoomMeta(rdir)
	if err != nil {
		return nil, err
	}
	rawRemote, exists := meta["remote"]
	if !exists || rawRemote == nil {
		return nil, nil
	}
	rmap, ok := rawRemote.(map[string]any)
	if !ok {
		return nil, roomErrCoded("invalid_remote", "", "invalid 'remote' field in room.json")
	}
	transport, _ := rmap["transport"].(string)
	target, _ := rmap["target"].(string)
	branch, _ := rmap["branch"].(string)
	authToken, _ := rmap["auth_token"].(string)
	cfg, err := ValidateRemoteConfig(transport, target, branch, authToken)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

func targetHasEmbeddedCredentials(target string) bool {
	if !strings.Contains(target, "://") {
		return false
	}
	u, err := url.Parse(target)
	if err != nil {
		return strings.Contains(target, "@")
	}
	return u.User != nil
}

// SaveRoomRemote persists a validated default remote configuration into room.json.
// When authToken is present or target embeds URL credentials, writes room.json atomically with mode 0600.
func SaveRoomRemote(rdir, transport, target, branch, authToken string) (RemoteConfig, error) {
	meta, err := readRoomMeta(rdir)
	if err != nil {
		return RemoteConfig{}, err
	}
	cfg, err := ValidateRemoteConfig(transport, target, branch, authToken)
	if err != nil {
		return RemoteConfig{}, err
	}
	updated := cloneMap(meta)
	updated["remote"] = cfg
	var mode os.FileMode
	if cfg.AuthToken != "" || targetHasEmbeddedCredentials(cfg.Target) {
		mode = 0o600
	}
	if err := atomicWriteJSONWithMode(filepath.Join(rdir, "room.json"), updated, mode); err != nil {
		return RemoteConfig{}, err
	}
	return cfg, nil
}

// percentEncodeRFC3986 matches Python's urllib.parse.quote(s, safe='').
func percentEncodeRFC3986(s string) string {
	const upperHex = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('%')
			sb.WriteByte(upperHex[c>>4])
			sb.WriteByte(upperHex[c&0x0F])
		}
	}
	return sb.String()
}

// BuildInviteURI builds a copy-pasteable willow://<transport>/<room_id>?... URI.
func BuildInviteURI(roomID, transport, target, branch, authToken string) (string, error) {
	rid, err := ValidateRoomName(roomID)
	if err != nil {
		return "", err
	}
	cfg, err := ValidateRemoteConfig(transport, target, branch, authToken)
	if err != nil {
		return "", err
	}
	var parts []string
	parts = append(parts, "target="+percentEncodeRFC3986(cfg.Target))
	if cfg.Transport == "git" && cfg.Branch != "" {
		parts = append(parts, "branch="+percentEncodeRFC3986(cfg.Branch))
	}
	if cfg.AuthToken != "" {
		parts = append(parts, "token="+percentEncodeRFC3986(cfg.AuthToken))
	}
	return fmt.Sprintf("willow://%s/%s?%s", cfg.Transport, rid, strings.Join(parts, "&")), nil
}

// ParseInviteURI parses and fail-closed validates a willow://<transport>/<room_id>?... URI.
func ParseInviteURI(uri string) (InviteConfig, error) {
	if strings.ContainsAny(uri, "\n\r\x00") {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invite URI must not contain control characters")
	}
	raw := strings.TrimSpace(uri)
	if raw == "" {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invite URI must be a non-empty string")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invalid invite URI: %v", err)
	}
	if parsed.Scheme != "willow" {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invalid invite URI scheme %q: expected 'willow://'", parsed.Scheme)
	}
	transport := parsed.Host
	if !validTransports[transport] {
		return InviteConfig{}, roomErrCoded("invalid_transport", "", "invalid invite transport %q: expected one of [dir git http ssh]", transport)
	}
	roomPath := strings.TrimPrefix(parsed.Path, "/")
	if roomPath == "" || strings.Contains(roomPath, "/") {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invalid invite URI room path %q: expected willow://<transport>/<room_id>?...", parsed.Path)
	}
	rid, err := ValidateRoomName(roomPath)
	if err != nil {
		return InviteConfig{}, err
	}
	qs, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invalid invite URI query: %v", err)
	}
	target := qs.Get("target")
	if strings.TrimSpace(target) == "" {
		return InviteConfig{}, roomErrCoded("invalid_invite_uri", "", "invite URI missing required 'target' query parameter")
	}
	branch := qs.Get("branch")
	token := qs.Get("token")
	if token == "" {
		token = qs.Get("auth_token")
	}
	cfg, err := ValidateRemoteConfig(transport, target, branch, token)
	if err != nil {
		return InviteConfig{}, err
	}
	return InviteConfig{RoomID: rid, RemoteConfig: cfg}, nil
}

// InitRoom creates a Willow room directory layout (idempotent).
func InitRoom(name, root string, createdMS *int64, getenv func(string) string, home string) (string, error) {
	valid, err := ValidateRoomName(name)
	if err != nil {
		return "", err
	}
	rdir, err := RoomDir(valid, root, getenv, home)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(rdir, 0o700); err != nil {
		return "", roomErr("mkdir %s: %v", rdir, err)
	}
	if err := os.MkdirAll(filepath.Join(rdir, "events"), 0o700); err != nil {
		return "", roomErr("mkdir events: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rdir, "summaries"), 0o700); err != nil {
		return "", roomErr("mkdir summaries: %v", err)
	}
	metaPath := filepath.Join(rdir, "room.json")
	if _, err := os.Stat(metaPath); err == nil {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return "", roomErr("read room.json: %v", err)
		}
		decoded, err := decodeJSONUseNumber(raw)
		if err != nil {
			return "", roomErr("unreadable room.json: %v", err)
		}
		meta, ok := decoded.(map[string]any)
		if !ok {
			return "", tamperErr("existing room.json is not a JSON object")
		}
		gotID, _ := meta["room_id"].(string)
		if gotID != valid {
			return "", tamperErr("existing room.json has room_id=%q, expected %q", gotID, valid)
		}
		return rdir, nil
	}

	var ts int64
	if createdMS == nil {
		ts = time.Now().UnixMilli()
	} else {
		if *createdMS < 0 {
			return "", roomErr("invalid created_ms %d: expected non-negative integer", *createdMS)
		}
		ts = *createdMS
	}
	if err := atomicWriteJSON(metaPath, map[string]any{
		"version":    RoomVersion,
		"room_id":    valid,
		"created_ms": ts,
	}); err != nil {
		return "", err
	}
	return rdir, nil
}

func readRoomID(rdir string) (string, error) {
	meta, err := readRoomMeta(rdir)
	if err != nil {
		return "", err
	}
	rid, _ := meta["room_id"].(string)
	return rid, nil
}

func sortedJSONFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

func fileStem(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// LoadRoom loads and BFT-verifies a Willow room from disk.
func LoadRoom(rdir string) (*WillowRoom, error) {
	rid, err := readRoomID(rdir)
	if err != nil {
		return nil, err
	}
	rm, err := NewWillowRoom(rid)
	if err != nil {
		return nil, err
	}

	eventFiles, err := sortedJSONFiles(filepath.Join(rdir, "events"))
	if err == nil {
		for _, fp := range eventFiles {
			stem := fileStem(fp)
			data, rerr := os.ReadFile(fp)
			if rerr != nil {
				rm.Rejected[stem] = fmt.Sprintf("invalid JSON: %v", rerr)
				continue
			}
			raw, jerr := decodeJSONUseNumber(data)
			if jerr != nil {
				rm.Rejected[stem] = fmt.Sprintf("invalid JSON: %v", jerr)
				continue
			}
			rm.IngestRawEvent(raw, stem)
		}
	}

	summaryFiles, err := sortedJSONFiles(filepath.Join(rdir, "summaries"))
	if err == nil {
		for _, fp := range summaryFiles {
			stem := fileStem(fp)
			data, rerr := os.ReadFile(fp)
			if rerr != nil {
				rm.RejectedSummaries[stem] = fmt.Sprintf("invalid JSON: %v", rerr)
				continue
			}
			raw, jerr := decodeJSONUseNumber(data)
			if jerr != nil {
				rm.RejectedSummaries[stem] = fmt.Sprintf("invalid JSON: %v", jerr)
				continue
			}
			rm.IngestRawSummary(raw, stem)
		}
	}

	return rm, nil
}

// PersistEvent writes an immutable verified event file if not already on disk.
func PersistEvent(rdir string, ev RoomEvent) (string, error) {
	target := filepath.Join(rdir, "events", ev.EventID+".json")
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		if err := atomicWriteJSON(target, ev.ToMap()); err != nil {
			return "", err
		}
	}
	return target, nil
}

// PersistSummary writes an immutable verified summary file if not already on disk.
func PersistSummary(rdir string, node SummaryNode) (string, error) {
	target := filepath.Join(rdir, "summaries", node.SummaryID+".json")
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		if err := atomicWriteJSON(target, node.ToMap()); err != nil {
			return "", err
		}
	}
	return target, nil
}

// PostEventOptions configures a new event appended by PostEvent.
type PostEventOptions struct {
	Author     string
	Text       string
	Summary    string
	HasSummary bool
	Kind       string
	ReplyTo    string
	Model      string
	HLCMS      *int64
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// PostEvent appends a new causal event to rdir citing all current heads.
func PostEvent(rdir string, opts PostEventOptions) (RoomEvent, error) {
	rm, err := LoadRoom(rdir)
	if err != nil {
		return RoomEvent{}, err
	}
	kind := opts.Kind
	if kind == "" {
		kind = "human"
	}
	if !validKinds[kind] {
		return RoomEvent{}, roomErrCoded(
			"invalid_kind",
			"Use one of: bot_reply, human, lease, system.",
			"invalid event kind %q: expected one of [bot_reply human lease system]",
			kind,
		)
	}
	if opts.ReplyTo != "" {
		if _, ok := rm.Delivered[opts.ReplyTo]; !ok {
			return RoomEvent{}, roomErrCoded(
				"invalid_before_u",
				"",
				"reply_to %q is not a delivered event in room %q",
				opts.ReplyTo,
				rm.RoomID,
			)
		}
	}

	var summaryPtr *string
	if opts.HasSummary || opts.Summary != "" {
		s := opts.Summary
		summaryPtr = &s
	}

	var payload map[string]any
	if summaryRequiredKinds[kind] {
		cleanText, cleanSummary, err := ExtractSummaryAndText(opts.Text, summaryPtr, kind == "human")
		if err != nil {
			return RoomEvent{}, err
		}
		payload = map[string]any{"text": cleanText, "summary": cleanSummary}
	} else {
		payload = map[string]any{"text": opts.Text}
		if summaryPtr != nil {
			cleanText, cleanSummary, err := ExtractSummaryAndText(opts.Text, summaryPtr)
			if err != nil {
				return RoomEvent{}, err
			}
			payload["text"] = cleanText
			payload["summary"] = cleanSummary
		} else if cleanText, cleanSummary, err := ExtractSummaryAndText(opts.Text, nil); err == nil {
			payload["text"] = cleanText
			payload["summary"] = cleanSummary
		} else {
			autoSum := truncateRunes(strings.TrimSpace("Lease claim by "+opts.Author), MaxSummaryChars)
			if autoSum != "" {
				payload["summary"] = autoSum
			}
		}
	}

	if opts.ReplyTo != "" {
		payload["reply_to"] = opts.ReplyTo
	}
	if opts.Model != "" {
		payload["model"] = opts.Model
	}
	if kind == "lease" && opts.ReplyTo != "" {
		payload["prompt_id"] = opts.ReplyTo
	}

	var ts int64
	if opts.HLCMS == nil {
		now := time.Now().UnixMilli()
		next := rm.MaxHLCMS() + 1
		if now > next {
			ts = now
		} else {
			ts = next
		}
	} else {
		if *opts.HLCMS < 0 {
			return RoomEvent{}, roomErrCoded("invalid_integer", "", "invalid hlc_ms %d: expected non-negative integer", *opts.HLCMS)
		}
		ts = *opts.HLCMS
	}

	ev, err := NewRoomEvent(rm.RoomID, opts.Author, kind, payload, rm.Heads(), ts)
	if err != nil {
		return RoomEvent{}, err
	}
	if !rm.IngestEvent(ev) {
		reason := rm.Rejected[ev.EventID]
		if reason == "" {
			reason = "event failed causal validation"
		}
		return RoomEvent{}, roomErrCoded("invalid_before_u", "", "%s", reason)
	}
	if _, err := PersistEvent(rdir, ev); err != nil {
		return RoomEvent{}, err
	}
	return ev, nil
}

// PostSummaryOptions configures a new summary node appended by PostSummary.
type PostSummaryOptions struct {
	Author      string
	ModelID     string
	SummaryText string
	SpanHashes  []string
	Level       int
	HLCMS       *int64
}

// PostSummary appends an immutable summary node to rdir.
func PostSummary(rdir string, opts PostSummaryOptions) (SummaryNode, error) {
	rm, err := LoadRoom(rdir)
	if err != nil {
		return SummaryNode{}, err
	}
	var ts int64
	if opts.HLCMS == nil {
		now := time.Now().UnixMilli()
		next := rm.MaxHLCMS() + 1
		if now > next {
			ts = now
		} else {
			ts = next
		}
	} else {
		if *opts.HLCMS < 0 {
			return SummaryNode{}, roomErr("invalid hlc_ms %d: expected non-negative integer", *opts.HLCMS)
		}
		ts = *opts.HLCMS
	}
	node, err := NewSummaryNode(rm.RoomID, opts.SpanHashes, opts.Level, opts.ModelID, opts.SummaryText, ts, opts.Author)
	if err != nil {
		return SummaryNode{}, err
	}
	rm.IngestSummary(node)
	if _, err := PersistSummary(rdir, node); err != nil {
		return SummaryNode{}, err
	}
	return node, nil
}
