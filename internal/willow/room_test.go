package willow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCanonicalJSONAndHashingUnicodeHTML(t *testing.T) {
	payload := map[string]any{
		"summary": "Unicode <ok> & summary",
		"z_key":   "value <tag> & > \"quotes\"",
		"a_key":   "日本語 / Кириллица / café 🚀",
		"nested": map[string]any{
			"b": 2,
			"a": 1,
		},
	}
	ev, err := NewRoomEvent("sprint-1", "alice", "human", payload, []string{}, 1700000000000)
	if err != nil {
		t.Fatalf("NewRoomEvent: %v", err)
	}
	canon, err := CanonicalJSON(ev.ToMap())
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	if strings.Contains(canon, `\u003c`) || strings.Contains(canon, `\u003e`) || strings.Contains(canon, `\u0026`) {
		t.Fatalf("CanonicalJSON escaped HTML chars: %s", canon)
	}
	if !strings.Contains(canon, `<tag> & >`) || !strings.Contains(canon, "日本語 / Кириллица / café 🚀") {
		t.Fatalf("CanonicalJSON lost raw UTF-8 or HTML chars: %s", canon)
	}

	// Verify exact byte-for-byte parity with canonical Willow hash-graph golden vectors.
	const (
		wantEventID   = "9e1cf0ae246971f5d5a51c5b"
		wantSummaryID = "f101fbb5fc070708adac5276"
		wantDigest    = "5f219c205e90b8e1a48c54269b60501a0498b652168dc000b2a6cb50d551ebd4"
	)

	if ev.EventID != wantEventID {
		t.Fatalf("event_id mismatch: got=%s want=%s", ev.EventID, wantEventID)
	}

	sn, err := NewSummaryNode("sprint-1", []string{ev.EventID}, 0, "claude", "Summary <ok> & 日本語", 1700000001000, "bot-a")
	if err != nil {
		t.Fatalf("NewSummaryNode: %v", err)
	}
	if sn.SummaryID != wantSummaryID {
		t.Fatalf("summary_id mismatch: got=%s want=%s", sn.SummaryID, wantSummaryID)
	}
	snCanon, err := CanonicalJSON(sn.ToMap())
	if err != nil {
		t.Fatalf("CanonicalJSON(summary): %v", err)
	}
	if !strings.Contains(snCanon, "Summary <ok> & 日本語") {
		t.Fatalf("summary canonical JSON escaped unicode/html: %s", snCanon)
	}

	rm, err := NewWillowRoom("sprint-1")
	if err != nil {
		t.Fatalf("NewWillowRoom: %v", err)
	}
	if !rm.IngestEvent(ev) || !rm.IngestSummary(sn) {
		t.Fatalf("failed to ingest valid event/summary")
	}
	if rm.Digest() != wantDigest {
		t.Fatalf("digest mismatch: got=%s want=%s", rm.Digest(), wantDigest)
	}
}

func TestMandatorySummaryValidationAndExtraction(t *testing.T) {
	// Required kinds must fail closed when summary is missing, empty, untrimmed, multiline, or > 240 chars.
	for _, kind := range []string{"human", "bot_reply", "system"} {
		_, err := NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "no summary"}, nil, 100)
		var re *RoomError
		if !errors.As(err, &re) || re.ErrorCode() != "missing_summary" || re.Hint != SummaryHint {
			t.Fatalf("kind=%s missing summary: got err=%v", kind, err)
		}

		_, err = NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "hi", "summary": " leading"}, nil, 100)
		if !errors.As(err, &re) || re.ErrorCode() != "invalid_summary" {
			t.Fatalf("kind=%s untrimmed summary: got err=%v", kind, err)
		}

		_, err = NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "hi", "summary": "line1\nline2"}, nil, 100)
		if !errors.As(err, &re) || re.ErrorCode() != "invalid_summary" {
			t.Fatalf("kind=%s multiline summary: got err=%v", kind, err)
		}

		_, err = NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "hi", "summary": 42}, nil, 100)
		if !errors.As(err, &re) || re.ErrorCode() != "invalid_summary" {
			t.Fatalf("kind=%s non-string summary: got err=%v", kind, err)
		}

		longSummary := strings.Repeat("漢", 241)
		_, err = NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "hi", "summary": longSummary}, nil, 100)
		if !errors.As(err, &re) || re.ErrorCode() != "summary_too_long" {
			t.Fatalf("kind=%s >240 rune summary: got err=%v", kind, err)
		}

		exact240 := strings.Repeat("漢", 240)
		if _, err := NewRoomEvent("sum-1", "alice", kind, map[string]any{"text": "hi", "summary": exact240}, nil, 100); err != nil {
			t.Fatalf("kind=%s exact 240 rune summary should pass: %v", kind, err)
		}
	}

	// Lease events do not require summary in NewRoomEvent.
	if _, err := NewRoomEvent("sum-1", "bot-1", "lease", map[string]any{"prompt_id": "aaaaaaaaaaaaaaaaaaaaaaaa"}, nil, 100); err != nil {
		t.Fatalf("lease without summary should be allowed in NewRoomEvent: %v", err)
	}

	// Inline <summary>...</summary> extraction (case-insensitive) strips tail from text.
	cleanText, cleanSum, err := ExtractSummaryAndText("Full body line 1\nLine 2\n<SUMMARY>Concise\n  takeaway</SUMMARY>  \n", nil)
	if err != nil {
		t.Fatalf("ExtractSummaryAndText tag: %v", err)
	}
	if cleanText != "Full body line 1\nLine 2" {
		t.Fatalf("unexpected cleanText: %q", cleanText)
	}
	if cleanSum != "Concise   takeaway" {
		t.Fatalf("unexpected cleanSum: %q", cleanSum)
	}

	// Trailing "Summary: ..." line extraction strips tail from text.
	cleanText, cleanSum, err = ExtractSummaryAndText("Detailed diff output\nsummary: Fixed race in relay  ", nil)
	if err != nil {
		t.Fatalf("ExtractSummaryAndText line: %v", err)
	}
	if cleanText != "Detailed diff output" || cleanSum != "Fixed race in relay" {
		t.Fatalf("unexpected trailing line extract: text=%q sum=%q", cleanText, cleanSum)
	}

	// PostEvent auto-derives summary for human, fails closed for bot_reply/system,
	// fails closed on explicit invalid summary even for human, and auto-fills summary for lease.
	dir, err := InitRoom("sum-post", t.TempDir(), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, strictKind := range []string{"bot_reply", "system"} {
		_, err := PostEvent(dir, PostEventOptions{Author: "bot-1", Kind: strictKind, Text: "missing tail"})
		var re *RoomError
		if !errors.As(err, &re) || re.ErrorCode() != "missing_summary" || re.Hint != SummaryHint {
			t.Fatalf("expected PostEvent kind=%s without summary to fail closed with missing_summary, got %v", strictKind, err)
		}
	}
	for _, tc := range []struct {
		sum  string
		code string
	}{
		{"", "missing_summary"},
		{"   ", "missing_summary"},
		{"line1\nline2", "invalid_summary"},
		{strings.Repeat("x", 241), "summary_too_long"},
	} {
		_, err := PostEvent(dir, PostEventOptions{
			Author:     "alice",
			Kind:       "human",
			Text:       "Valid human prompt",
			Summary:    tc.sum,
			HasSummary: true,
		})
		var re *RoomError
		if !errors.As(err, &re) || re.ErrorCode() != tc.code {
			t.Fatalf("explicit bad summary %q on human: got err=%v want code=%s", tc.sum, err, tc.code)
		}
	}
	autoHuman, err := PostEvent(dir, PostEventOptions{
		Author: "alice",
		Text:   "- Check memory usage\nAttached metrics below.",
	})
	if err != nil {
		t.Fatalf("PostEvent human auto-summary: %v", err)
	}
	if autoHuman.Payload["summary"] != "Check memory usage" || len(autoHuman.Payload) != 2 {
		t.Fatalf("unexpected human auto-summary payload: %v", autoHuman.Payload)
	}
	ev1, err := PostEvent(dir, PostEventOptions{Author: "alice", Text: "Hello\n<summary>Greeting from Alice</summary>"})
	if err != nil {
		t.Fatalf("PostEvent inline tag: %v", err)
	}
	if ev1.Payload["text"] != "Hello" || ev1.Payload["summary"] != "Greeting from Alice" {
		t.Fatalf("unexpected ev1 payload: %v", ev1.Payload)
	}
	leaseEv, err := PostEvent(dir, PostEventOptions{Author: "bot-a", Kind: "lease", ReplyTo: ev1.EventID, Text: "claim"})
	if err != nil {
		t.Fatalf("PostEvent lease auto-summary: %v", err)
	}
	if leaseEv.Payload["summary"] != "Lease claim by bot-a" {
		t.Fatalf("unexpected lease auto-summary: %v", leaseEv.Payload["summary"])
	}
}

func TestHumanAutoSummaryEdgeCasesAndPythonParity(t *testing.T) {
	longProseParts := make([]string, 60)
	for i := range longProseParts {
		longProseParts[i] = fmt.Sprintf("word%03d", i)
	}
	longProse := strings.Join(longProseParts, " ")
	longUnicode := strings.Repeat("café 日本語 🚀 ", 30)
	// Multibyte prefix with space at rune index 10 (byte index > 20) to verify rune-index parity.
	multibyteEarlySpace := strings.Repeat("漢", 10) + " " + strings.Repeat("x", 260)

	cases := []struct {
		name string
		text string
		want string
	}{
		{"multiline_spaces", "\n\n   Review   the\tdeployment   plan.\nSecond line details.", "Review the deployment plan."},
		{"bullet", "- Fix login timeout\n- Add regression tests", "Fix login timeout"},
		{"heading", "## Sprint 14 Goals\nMore details", "Sprint 14 Goals"},
		{"blockquote", "> Quoted user question\nBody", "Quoted user question"},
		{"nested_md", "> - ### Nested heading\nBody", "Nested heading"},
		{"divider_rule", "---\nActual prompt line", "Actual prompt line"},
		{"code_fence_backtick", "```python\ndef solve(x):\n    return x + 1\n```", "def solve(x):"},
		{"code_fence_tilde", "~~~bash\necho ok\n~~~", "echo ok"},
		{"only_fences", "```\n```", "Human prompt"},
		{"empty", "", "Human prompt"},
		{"whitespace_only", "   \n\t  ", "Human prompt"},
		{"unicode_short", "café 日本語 deploy ✓\nmore", "café 日本語 deploy ✓"},
		{"unbroken_300", strings.Repeat("a", 300), strings.Repeat("a", 237) + "..."},
		{"long_prose", longProse, ""},
		{"long_unicode", longUnicode, ""},
		{"multibyte_early_space", multibyteEarlySpace, ""},
		{"crlf_and_ls", "\r\n\u2028  Line after unicode separator\r\nsecond", "Line after unicode separator"},
		{"exact_240", strings.Repeat("é", 240), strings.Repeat("é", 240)},
		{"space_at_237", strings.Repeat("b", 237) + " tail", strings.Repeat("b", 237) + "..."},
	}

	for _, tc := range cases {
		got := DeriveHumanSummary(tc.text)
		if tc.want != "" && got != tc.want {
			t.Fatalf("case %s: DeriveHumanSummary=%q want=%q", tc.name, got, tc.want)
		}
		if n := len([]rune(got)); n < 1 || n > MaxSummaryChars {
			t.Fatalf("case %s: derived rune length %d out of 1..%d: %q", tc.name, n, MaxSummaryChars, got)
		}
		if strings.ContainsAny(got, "\n\r") {
			t.Fatalf("case %s: derived summary contains newline: %q", tc.name, got)
		}
	}

	// Verify deterministic golden event_id parity for auto-derived human summary.
	created := int64(1000)
	goDir, err := InitRoom("parity-auto", t.TempDir(), &created, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hlc := int64(1700000000000)
	goEv, err := PostEvent(goDir, PostEventOptions{
		Author: "alice",
		Kind:   "human",
		Text:   "- Check memory usage\nAttached metrics below.",
		HLCMS:  &hlc,
	})
	if err != nil {
		t.Fatal(err)
	}
	const wantAutoEventID = "df1819f2253d2d924033684a"
	if goEv.EventID != wantAutoEventID {
		t.Fatalf("human auto-summary event_id mismatch: got=%s want=%s", goEv.EventID, wantAutoEventID)
	}
	if goEv.Payload["summary"] != "Check memory usage" {
		t.Fatalf("human auto-summary text mismatch: got=%v", goEv.Payload["summary"])
	}

	// Wire/ingest validation MUST STILL reject raw human events missing payload.summary.
	rawMissingPayload := map[string]any{"text": "Forged human event without summary"}
	missingID, err := ComputeEventID("parity-auto", "alice", "human", rawMissingPayload, []string{}, 1700000000001)
	if err != nil {
		t.Fatal(err)
	}
	rawMissing := map[string]any{
		"room_id":  "parity-auto",
		"author":   "alice",
		"kind":     "human",
		"payload":  rawMissingPayload,
		"parents":  []string{},
		"hlc_ms":   int64(1700000000001),
		"event_id": missingID,
	}
	rm, err := LoadRoom(goDir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, reason := rm.IngestRawEvent(rawMissing, missingID); ok || !strings.Contains(strings.ToLower(reason), "summary") {
		t.Fatalf("wire ingest must reject raw human event missing summary: ok=%v reason=%q", ok, reason)
	}
	t.Logf("PASS Python<->Go DeriveHumanSummary (%d cases) & auto-summary event_id=%s", len(cases), goEv.EventID)
}

func TestBeforeUAndCausalQuarantine(t *testing.T) {
	rm, err := NewWillowRoom("causal-1")
	if err != nil {
		t.Fatal(err)
	}

	root, err := NewRoomEvent("causal-1", "alice", "human", map[string]any{"text": "root", "summary": "Root msg"}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	branchA, err := NewRoomEvent("causal-1", "alice", "human", map[string]any{"text": "branch A", "summary": "Branch A"}, []string{root.EventID}, 200)
	if err != nil {
		t.Fatal(err)
	}
	branchB, err := NewRoomEvent("causal-1", "bob", "human", map[string]any{"text": "branch B", "summary": "Branch B"}, []string{root.EventID}, 201)
	if err != nil {
		t.Fatal(err)
	}
	badReply, err := NewRoomEvent("causal-1", "mallory", "human", map[string]any{"text": "forged", "summary": "Forged", "reply_to": branchB.EventID}, []string{branchA.EventID}, 300)
	if err != nil {
		t.Fatal(err)
	}
	childOfBad, err := NewRoomEvent("causal-1", "mallory", "human", map[string]any{"text": "dependent", "summary": "Dependent"}, []string{badReply.EventID}, 301)
	if err != nil {
		t.Fatal(err)
	}
	goodReply, err := NewRoomEvent("causal-1", "carol", "bot_reply", map[string]any{"text": "ok", "summary": "Reply ok", "reply_to": root.EventID}, []string{branchA.EventID}, 302)
	if err != nil {
		t.Fatal(err)
	}
	badLease, err := NewRoomEvent("causal-1", "bot-x", "lease", map[string]any{"prompt_id": branchB.EventID}, []string{branchA.EventID}, 303)
	if err != nil {
		t.Fatal(err)
	}
	goodLease, err := NewRoomEvent("causal-1", "bot-x", "lease", map[string]any{"prompt_id": root.EventID}, []string{branchA.EventID}, 304)
	if err != nil {
		t.Fatal(err)
	}

	if rm.IngestEvent(branchA) {
		t.Fatalf("branchA should be quarantined before root")
	}
	if rm.IngestEvent(childOfBad) {
		t.Fatalf("childOfBad should be quarantined")
	}
	if len(rm.Quarantine) != 2 {
		t.Fatalf("expected 2 quarantined events, got %d", len(rm.Quarantine))
	}

	if !rm.IngestEvent(root) {
		t.Fatalf("root should be delivered")
	}
	if _, ok := rm.Delivered[branchA.EventID]; !ok {
		t.Fatalf("branchA should have drained from quarantine")
	}
	if !rm.IngestEvent(branchB) {
		t.Fatalf("branchB should be delivered")
	}

	if rm.IngestEvent(badReply) {
		t.Fatalf("badReply must be rejected by before(u)")
	}
	if _, ok := rm.Rejected[badReply.EventID]; !ok {
		t.Fatalf("badReply missing from Rejected")
	}
	if _, ok := rm.Rejected[childOfBad.EventID]; !ok {
		t.Fatalf("childOfBad must be transitively rejected")
	}
	if len(rm.Quarantine) != 0 {
		t.Fatalf("quarantine should be empty after transitive rejection, got %d", len(rm.Quarantine))
	}

	if !rm.IngestEvent(goodReply) {
		t.Fatalf("goodReply should be accepted: rejected=%v", rm.Rejected)
	}
	if rm.IngestEvent(badLease) {
		t.Fatalf("badLease must be rejected")
	}
	if !rm.IngestEvent(goodLease) {
		t.Fatalf("goodLease should be accepted")
	}
}

func TestTamperedHashAndFilenameRejection(t *testing.T) {
	rm, err := NewWillowRoom("tamper-room")
	if err != nil {
		t.Fatal(err)
	}
	ev, err := NewRoomEvent("tamper-room", "alice", "human", map[string]any{"text": "clean", "summary": "Clean msg"}, nil, 1000)
	if err != nil {
		t.Fatal(err)
	}

	tampered := ev.ToMap()
	tampered["payload"] = map[string]any{"text": "hacked", "summary": "Clean msg"}
	ok, reason := rm.IngestRawEvent(tampered, ev.EventID)
	if ok || !strings.Contains(reason, "hash mismatch") {
		t.Fatalf("expected hash mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	ok, reason = rm.IngestRawEvent(ev.ToMap(), "000000000000000000000000")
	if ok || !strings.Contains(reason, "filename mismatch") {
		t.Fatalf("expected filename mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	otherEv, err := NewRoomEvent("other-room", "alice", "human", map[string]any{"text": "hi", "summary": "Hi"}, nil, 1001)
	if err != nil {
		t.Fatal(err)
	}
	ok, reason = rm.IngestRawEvent(otherEv.ToMap(), otherEv.EventID)
	if ok || !strings.Contains(reason, "room mismatch") {
		t.Fatalf("expected room mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	_, parseErr := ParseRoomEvent(tampered, "tamper-room", ev.EventID)
	var te *RoomTamperError
	var re *RoomError
	if !errors.As(parseErr, &te) || !errors.As(parseErr, &re) || re.ErrorCode() != "hash_mismatch" {
		t.Fatalf("expected RoomTamperError unwrapping to RoomError(hash_mismatch), got %T: %v", parseErr, parseErr)
	}
}

func TestLargeBlob16MiBCompactionAndShow(t *testing.T) {
	if MaxHTTPBodyBytes != 16*1024*1024 {
		t.Fatalf("MaxHTTPBodyBytes=%d, want 16 MiB", MaxHTTPBodyBytes)
	}
	if BlobInlineThresholdBytes != 1024 {
		t.Fatalf("BlobInlineThresholdBytes=%d, want 1024", BlobInlineThresholdBytes)
	}

	rm, err := NewWillowRoom("blob-room")
	if err != nil {
		t.Fatal(err)
	}

	// Attach a 100 KiB blob followed by a small inline message.
	blobText := strings.Repeat("STACKTRACE line 0123456789abcdef\n", 3200) // ~105 KiB
	blobEv, err := NewRoomEvent("blob-room", "alice", "human", map[string]any{
		"text":    blobText,
		"summary": "Full 100 KiB compiler crash log",
	}, nil, 1000)
	if err != nil {
		t.Fatal(err)
	}
	smallEv, err := NewRoomEvent("blob-room", "bob", "human", map[string]any{
		"text":    "Thanks, checking line 42.",
		"summary": "Bob acknowledging crash log",
	}, []string{blobEv.EventID}, 1001)
	if err != nil {
		t.Fatal(err)
	}
	if !rm.IngestEvent(blobEv) || !rm.IngestEvent(smallEv) {
		t.Fatalf("failed ingest")
	}

	// RenderView(32768) must compact the 100 KiB blob while keeping its summary intact.
	view, err := rm.RenderView(DefaultMaxViewBytes)
	if err != nil {
		t.Fatalf("RenderView: %v", err)
	}
	rawView, err := CanonicalJSON(view)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawView) > DefaultMaxViewBytes {
		t.Fatalf("RenderView exceeded 32 KiB: %d", len(rawView))
	}
	if len(view.Events) != 2 {
		t.Fatalf("expected 2 events in compacted view, got %d", len(view.Events))
	}
	gotBlob := view.Events[0]
	wantPtr := fmt.Sprintf("[blob: %d bytes; run 'pando willow show blob-room %s' for full text]", len(blobText), blobEv.EventID)
	if gotBlob.Payload["text"] != wantPtr {
		t.Fatalf("blob text pointer mismatch:\ngot:  %v\nwant: %s", gotBlob.Payload["text"], wantPtr)
	}
	if gotBlob.Payload["summary"] != "Full 100 KiB compiler crash log" {
		t.Fatalf("blob summary lost: %v", gotBlob.Payload["summary"])
	}
	if gotBlob.Payload["compacted"] != true || gotBlob.Payload["blob_bytes"] != len(blobText) {
		t.Fatalf("expected compacted=true and blob_bytes=%d, got %v", len(blobText), gotBlob.Payload)
	}
	// Small recent event stays inline uncompacted.
	if view.Events[1].Payload["text"] != "Thanks, checking line 42." {
		t.Fatalf("small event unexpectedly compacted: %v", view.Events[1].Payload)
	}

	// RenderMarkdown(32768) must keep summary + pointer and stay <= 32 KiB.
	md, err := rm.RenderMarkdown(DefaultMaxViewBytes)
	if err != nil {
		t.Fatalf("RenderMarkdown: %v", err)
	}
	if len(md) > DefaultMaxViewBytes {
		t.Fatalf("RenderMarkdown exceeded 32 KiB: %d", len(md))
	}
	if !strings.Contains(md, "Full 100 KiB compiler crash log") || !strings.Contains(md, wantPtr) {
		t.Fatalf("RenderMarkdown missing summary or blob pointer:\n%s", md)
	}

	// GetEvent: exact 24-hex and >=4-char prefix lookup return verbatim blob.
	exact, err := rm.GetEvent(blobEv.EventID)
	if err != nil || exact.Payload["text"] != blobText {
		t.Fatalf("GetEvent exact failed: err=%v len=%d", err, len(eventTextString(exact)))
	}
	pref, err := rm.GetEvent(blobEv.EventID[:6])
	if err != nil || pref.EventID != blobEv.EventID {
		t.Fatalf("GetEvent prefix failed: err=%v got=%s", err, pref.EventID)
	}
	if _, err := rm.GetEvent("ffff"); err == nil {
		t.Fatalf("expected error for missing prefix")
	}

	// Verify bounded views under tight caps (many events + 75% compaction).
	var parents = []string{smallEv.EventID}
	for i := 0; i < 60; i++ {
		text := fmt.Sprintf("message-%02d ", i) + strings.Repeat("日本語テスト ", 120)
		ev, err := NewRoomEvent("blob-room", "alice", "human", map[string]any{
			"text":    text,
			"summary": fmt.Sprintf("Summary for message %02d", i),
		}, parents, int64(2000+i))
		if err != nil {
			t.Fatal(err)
		}
		if !rm.IngestEvent(ev) {
			t.Fatalf("failed ingest %d", i)
		}
		parents = []string{ev.EventID}
	}
	sn, err := NewSummaryNode("blob-room", parents, 0, "claude", strings.Repeat("summary text ", 20), 3000, "bot-1")
	if err != nil {
		t.Fatal(err)
	}
	rm.IngestSummary(sn)

	for _, capBytes := range []int{DefaultMaxViewBytes, 2048, 512} {
		v, err := rm.RenderView(capBytes)
		if err != nil {
			t.Fatalf("RenderView(%d): %v", capBytes, err)
		}
		raw, _ := CanonicalJSON(v)
		if len(raw) > capBytes {
			t.Fatalf("JSON view exceeded %d bytes: got %d", capBytes, len(raw))
		}
		if !v.Truncated {
			t.Fatalf("expected truncated=true for cap=%d", capBytes)
		}
		m, err := rm.RenderMarkdown(capBytes)
		if err != nil {
			t.Fatalf("RenderMarkdown(%d): %v", capBytes, err)
		}
		if len(m) > capBytes {
			t.Fatalf("Markdown view exceeded %d bytes: got %d", capBytes, len(m))
		}
	}
	if _, err := rm.RenderView(128); err == nil {
		t.Fatalf("expected error for maxBytes < MinViewBytes")
	}
}

func TestResponderElection(t *testing.T) {
	rm, err := NewWillowRoom("elect-1")
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := NewRoomEvent("elect-1", "alice", "human", map[string]any{"text": "who answers?", "summary": "Ask responder"}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	rm.IngestEvent(prompt)

	w1, err := rm.ElectResponder(prompt.EventID, []string{"bot-b", "bot-a", "bot-c"}, 0)
	if err != nil || w1 == "" {
		t.Fatalf("ElectResponder explicit failed: %q %v", w1, err)
	}
	w2, err := rm.ElectResponder(prompt.EventID, []string{"bot-c", "bot-a", "bot-b"}, 0)
	if err != nil || w1 != w2 {
		t.Fatalf("ElectResponder not order-independent: %q vs %q", w1, w2)
	}

	l0, _ := NewRoomEvent("elect-1", "bot-a", "lease", map[string]any{"prompt_id": prompt.EventID, "epoch": 0}, []string{prompt.EventID}, 101)
	l1, _ := NewRoomEvent("elect-1", "bot-b", "lease", map[string]any{"prompt_id": prompt.EventID, "epoch": 1}, []string{prompt.EventID}, 102)
	rm.IngestEvent(l0)
	rm.IngestEvent(l1)
	leaseWinner, err := rm.ElectResponder(prompt.EventID, nil, 0)
	if err != nil || leaseWinner != "bot-b" {
		t.Fatalf("expected highest-epoch bot-b, got %q err=%v", leaseWinner, err)
	}
}

func TestPandoDetection(t *testing.T) {
	tmp := t.TempDir()
	env := map[string]string{"PANDO_HOME": tmp}
	getenv := func(k string) string { return env[k] }

	st := DetectPandoStatus("", getenv, tmp)
	if st.PandoDetected || st.PandoStores != 0 {
		t.Fatalf("expected no pando store, got %+v", st)
	}

	pandoDir := filepath.Join(tmp, "pando")
	if err := os.MkdirAll(filepath.Join(pandoDir, ".hidden"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pandoDir, "plain-file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(tmp, "external-store")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherDir, filepath.Join(pandoDir, "linked")); err != nil {
		t.Fatal(err)
	}

	// Dot dirs, plain files, and symlinks must be ignored.
	st = DetectPandoStatus("", getenv, tmp)
	if st.PandoDetected || st.PandoStores != 0 {
		t.Fatalf("expected dot/file/symlink ignored, got %+v", st)
	}

	if err := os.MkdirAll(filepath.Join(pandoDir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pandoDir, "personal"), 0o700); err != nil {
		t.Fatal(err)
	}
	st = DetectPandoStatus("", getenv, tmp)
	if !st.PandoDetected || st.PandoStores != 2 {
		t.Fatalf("expected 2 pando stores, got %+v", st)
	}
}

func TestInviteJoinSavedRemoteAndPermissions(t *testing.T) {
	// Verify invite URI grammar and byte-identical encoding with Python oracle.
	gitURI, err := BuildInviteURI("sprint-1", "git", "git@github.com:your-org/team-rooms.git", "main", "")
	if err != nil {
		t.Fatalf("BuildInviteURI git: %v", err)
	}
	wantGitURI := "willow://git/sprint-1?target=git%40github.com%3Ayour-org%2Fteam-rooms.git&branch=main"
	if gitURI != wantGitURI {
		t.Fatalf("git invite URI mismatch:\ngot:  %s\nwant: %s", gitURI, wantGitURI)
	}
	parsedGit, err := ParseInviteURI(gitURI)
	if err != nil || parsedGit.RoomID != "sprint-1" || parsedGit.Transport != "git" || parsedGit.Branch != "main" {
		t.Fatalf("ParseInviteURI git: %+v err=%v", parsedGit, err)
	}

	// Parse auth_token query alias as well as token.
	parsedAlias, err := ParseInviteURI("willow://http/sprint-1?target=http%3A%2F%2F127.0.0.1%3A8097&auth_token=s3cr3t")
	if err != nil || parsedAlias.AuthToken != "s3cr3t" {
		t.Fatalf("ParseInviteURI auth_token alias: %+v err=%v", parsedAlias, err)
	}

	// Fail-closed bad URIs.
	for _, bad := range []string{
		"",
		"https://git/sprint-1?target=foo",
		"willow://ftp/sprint-1?target=foo",
		"willow://git/../escape?target=foo",
		"willow://git/sprint-1?target=ext::sh%20-c%20id",
		"willow://git/sprint-1?target=-leading",
		"willow://git/sprint-1",
		"willow://http/sprint-1?target=http://127.0.0.1:8097\n",
	} {
		if _, err := ParseInviteURI(bad); err == nil {
			t.Errorf("expected ParseInviteURI(%q) to fail", bad)
		}
	}

	// SaveRoomRemote sets 0600 when auth_token is present, and SyncDir never copies remote into shared dir.
	tmp := t.TempDir()
	rdir, err := InitRoom("secret-room", filepath.Join(tmp, "local"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveRoomRemote(rdir, "http", "http://127.0.0.1:8097", "", "super-secret-token"); err != nil {
		t.Fatalf("SaveRoomRemote: %v", err)
	}
	fi, err := os.Stat(filepath.Join(rdir, "room.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected room.json mode 0600 with auth_token, got %04o", fi.Mode().Perm())
	}

	sharedDir := filepath.Join(tmp, "shared-room")
	if _, err := SyncDir(rdir, sharedDir); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}
	sharedMetaRaw, err := os.ReadFile(filepath.Join(sharedDir, "room.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sharedMetaRaw), "super-secret-token") || strings.Contains(string(sharedMetaRaw), `"remote"`) {
		t.Fatalf("SyncDir leaked local remote/auth_token into shared room.json: %s", sharedMetaRaw)
	}

	// JoinRoom E2E over dir transport.
	if _, err := PostEvent(rdir, PostEventOptions{Author: "alice", Text: "Welcome aboard", Summary: "Initial welcome"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDir(rdir, sharedDir); err != nil {
		t.Fatal(err)
	}
	dirURI, err := BuildInviteURI("secret-room", "dir", sharedDir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	joinedDir, joinRes, joinedRoom, err := JoinRoom(dirURI, filepath.Join(tmp, "peerB"), 5*time.Second, nil, "")
	if err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}
	if joinRes.PulledEvents != 1 || len(joinedRoom.Delivered) != 1 || joinedRoom.LatestSummary() != "Initial welcome" {
		t.Fatalf("unexpected join result: res=%+v latest=%q", joinRes, joinedRoom.LatestSummary())
	}
	savedRemote, err := ReadRoomRemote(joinedDir)
	if err != nil || savedRemote == nil || savedRemote.Transport != "dir" || savedRemote.Target != sharedDir {
		t.Fatalf("saved remote mismatch: %+v err=%v", savedRemote, err)
	}
}

func TestRoomNameAndSSHAndGitSafety(t *testing.T) {
	badNames := []string{
		"", ".", "..", "../escape", "a/b", `a\b`, "-dash", ".dot",
		"foo..bar", "space name", strings.Repeat("a", 65),
	}
	for _, bad := range badNames {
		if _, err := ValidateRoomName(bad); err == nil {
			t.Errorf("expected ValidateRoomName(%q) to fail", bad)
		}
	}
	if _, err := ValidateRoomName("sprint-1_alpha.v2"); err != nil {
		t.Fatalf("valid room name rejected: %v", err)
	}

	badSSH := []string{
		"no-colon",
		"-oProxyCommand=evil:/srv/willow",
		"host:-leading-dash",
		"host:/srv/../etc",
		"host:/srv/ok\nrm -rf /",
		"host:",
	}
	for _, target := range badSSH {
		if _, _, err := ParseSSHTarget(target); err == nil {
			t.Errorf("expected ParseSSHTarget(%q) to fail", target)
		}
	}

	mkCmd, err := BuildSSHMkdirCmd("alice@devbox.internal:/srv/willow dir", "sprint-1")
	if err != nil {
		t.Fatalf("BuildSSHMkdirCmd: %v", err)
	}
	if mkCmd[0] != "ssh" || mkCmd[1] != "-o" || mkCmd[2] != "BatchMode=yes" || mkCmd[3] != "--" || mkCmd[4] != "alice@devbox.internal" {
		t.Fatalf("unexpected ssh mkdir argv: %v", mkCmd)
	}
	if !strings.Contains(mkCmd[5], "'/srv/willow dir/rooms/sprint-1/events'") {
		t.Fatalf("remote path not safely quoted: %s", mkCmd[5])
	}

	pushCmd, err := BuildRsyncPushCmd("/tmp/local-room", "alice@devbox.internal:/srv/willow", "sprint-1")
	if err != nil {
		t.Fatalf("BuildRsyncPushCmd: %v", err)
	}
	joined := strings.Join(pushCmd, " ")
	for _, want := range []string{"--include=room.json", "--include=events/*.json", "--include=summaries/*.json", "--exclude=*", " -- "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("rsync push argv missing %q: %v", want, pushCmd)
		}
	}

	for _, badGit := range []string{"", "-upload-pack=evil", "ext::sh -c id", "FD::3", "https://x/y\n"} {
		if _, err := validateGitURL(badGit); err == nil {
			t.Errorf("expected validateGitURL(%q) to fail", badGit)
		}
	}
	for _, badBranch := range []string{"", "-main", "a..b", "main.lock", "main/", "a//b"} {
		if _, err := validateBranch(badBranch); err == nil {
			t.Errorf("expected validateBranch(%q) to fail", badBranch)
		}
	}
}

func TestTwoPeerConcurrentBareGitSyncE2E(t *testing.T) {
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare failed: %v\n%s", err, out)
	}

	rootA := filepath.Join(tmp, "peerA")
	rootB := filepath.Join(tmp, "peerB")
	dirA, err := InitRoom("sprint-git", rootA, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	dirB, err := InitRoom("sprint-git", rootB, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := PostEvent(dirA, PostEventOptions{Author: "alice", Text: "Peer A offline msg <1> & 日本語", Summary: "Peer A msg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := PostEvent(dirB, PostEventOptions{Author: "bob", Text: "Peer B offline msg <2> & 🚀", Summary: "Peer B msg"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = SyncGit(dirA, bareRepo, "main", 6)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = SyncGit(dirB, bareRepo, "main", 6)
	}()
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent peer %d sync failed: %v", i, e)
		}
	}

	resA, err := SyncGit(dirA, bareRepo, "main", 4)
	if err != nil {
		t.Fatalf("peer A second sync: %v", err)
	}
	resB, err := SyncGit(dirB, bareRepo, "main", 4)
	if err != nil {
		t.Fatalf("peer B second sync: %v", err)
	}

	if resA.Digest != resB.Digest {
		t.Fatalf("git digest mismatch: A=%s B=%s", resA.Digest, resB.Digest)
	}
	rmA, _ := LoadRoom(dirA)
	rmB, _ := LoadRoom(dirB)
	if len(rmA.Delivered) != 2 || len(rmB.Delivered) != 2 {
		t.Fatalf("expected 2 delivered events on each peer, got A=%d B=%d", len(rmA.Delivered), len(rmB.Delivered))
	}
	if strings.Join(rmA.Heads(), ",") != strings.Join(rmB.Heads(), ",") {
		t.Fatalf("heads mismatch: A=%v B=%v", rmA.Heads(), rmB.Heads())
	}
}

func TestLoopbackResidentHTTPRelayAtomicRejectionAndBenchmark(t *testing.T) {
	tmp := t.TempDir()
	dirSrv, err := InitRoom("relay-1", filepath.Join(tmp, "srv"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	dirPeer, err := InitRoom("relay-1", filepath.Join(tmp, "peer"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	evSrv, err := PostEvent(dirSrv, PostEventOptions{Author: "alice", Text: "Server prompt <hi> & ok", Summary: "Server prompt"})
	if err != nil {
		t.Fatal(err)
	}
	bigBlob := strings.Repeat("BLOBDATA-0123456789abcdef\n", 4096) // ~106 KiB
	evPeer, err := PostEvent(dirPeer, PostEventOptions{Author: "bob", Text: bigBlob, Summary: "Peer 106 KiB log"})
	if err != nil {
		t.Fatal(err)
	}

	const secret = "test-room-token-42"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ServeHTTP(ctx, dirSrv, "127.0.0.1:0", secret, func(_, addr string) {
			addrCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-srvDone:
		t.Fatalf("ServeHTTP exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for HTTP server")
	}
	baseURL := "http://" + addr
	client := NewPersistentHTTPClient(5 * time.Second)
	if tr, ok := client.Transport.(*http.Transport); ok {
		defer tr.CloseIdleConnections()
	}

	// 1. /health succeeds without token.
	resp, err := client.Get(baseURL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status=%d", resp.StatusCode)
	}

	// 2. /manifest and /status require Bearer token -> 401 on missing/wrong token.
	for _, ep := range []string{"/manifest", "/status"} {
		resp, err = client.Get(baseURL + ep)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 without token on %s, got %d", ep, resp.StatusCode)
		}
	}

	// 3. Atomic LLM-error rejections on POST /sync and POST /events never mutate RAM or disk.
	statusBefore, statusDocBefore, err := httpRequestJSONStatus(client, baseURL+"/status", http.MethodGet, nil, secret)
	if err != nil || statusBefore != 200 {
		t.Fatalf("GET /status before: %d %v", statusBefore, err)
	}

	// 3a. Missing summary event in POST /sync returns structured 400 JSON.
	missingSumPayload := map[string]any{
		"room_id": "relay-1",
		"author":  "llm-bot",
		"kind":    "bot_reply",
		"payload": map[string]any{"text": "forgot summary"},
		"parents": []string{evSrv.EventID},
		"hlc_ms":  int64(9999999999991),
	}
	badEID, _ := ComputeEventID("relay-1", "llm-bot", "bot_reply", map[string]any{"text": "forgot summary"}, []string{evSrv.EventID}, 9999999999991)
	missingSumPayload["event_id"] = badEID
	syncBadStatus, syncBadDoc, err := httpRequestJSONStatus(client, baseURL+"/sync", http.MethodPost, map[string]any{
		"have_events":    []string{},
		"have_summaries": []string{},
		"events":         []any{missingSumPayload},
		"summaries":      []any{},
	}, secret)
	if err != nil || syncBadStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing summary on /sync, got %d %v err=%v", syncBadStatus, syncBadDoc, err)
	}
	if syncBadDoc["code"] != "missing_summary" || syncBadDoc["hint"] != SummaryHint {
		t.Fatalf("unexpected structured error doc: %v", syncBadDoc)
	}

	// 3b. Tampered hash on POST /events returns 400 with code=hash_mismatch.
	tampered := evSrv.ToMap()
	tampered["payload"] = map[string]any{"text": "tampered!", "summary": "Server prompt"}
	tamperStatus, tamperDoc, err := httpRequestJSONStatus(client, baseURL+"/events", http.MethodPost, tampered, secret)
	if err != nil || tamperStatus != http.StatusBadRequest || tamperDoc["code"] != "hash_mismatch" {
		t.Fatalf("expected 400 hash_mismatch, got %d %v err=%v", tamperStatus, tamperDoc, err)
	}

	// 3c. Invalid before(u) on POST /events returns 400 with code=invalid_before_u and touches neither RAM nor disk.
	badBefore, err := NewRoomEvent("relay-1", "mallory", "human", map[string]any{
		"text":     "fake reply",
		"summary":  "Fake reply",
		"reply_to": "aaaaaaaaaaaaaaaaaaaaaaaa",
	}, []string{evSrv.EventID}, 9999999999999)
	if err != nil {
		t.Fatal(err)
	}
	bbStatus, bbDoc, err := httpRequestJSONStatus(client, baseURL+"/events", http.MethodPost, badBefore.ToMap(), secret)
	if err != nil || bbStatus != http.StatusBadRequest || bbDoc["code"] != "invalid_before_u" {
		t.Fatalf("expected 400 invalid_before_u, got %d %v err=%v", bbStatus, bbDoc, err)
	}
	if _, err := os.Stat(filepath.Join(dirSrv, "events", badBefore.EventID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected before(u) event was written to disk")
	}

	// Confirm server RAM status is completely untouched after all bad probes!
	statusAfter, statusDocAfter, err := httpRequestJSONStatus(client, baseURL+"/status", http.MethodGet, nil, secret)
	if err != nil || statusAfter != 200 {
		t.Fatalf("GET /status after: %d %v", statusAfter, err)
	}
	if statusDocAfter["digest"] != statusDocBefore["digest"] || fmt.Sprint(statusDocAfter["rejected"]) != "0" {
		t.Fatalf("rejected probes mutated server RAM state! before=%v after=%v", statusDocBefore, statusDocAfter)
	}

	// 4. Bidirectional persistent HTTP delta sync (/manifest + /sync) converges both peers including 106 KiB blob.
	syncRes, err := SyncHTTPWithClient(client, dirPeer, baseURL, secret)
	if err != nil {
		t.Fatalf("SyncHTTPWithClient: %v", err)
	}
	if syncRes.PulledEvents != 1 || syncRes.PushedEvents != 1 {
		t.Fatalf("expected pulled=1 pushed=1, got %+v", syncRes)
	}

	// 5. Digest-match short-circuit on second sync -> 0 pulled, 0 pushed.
	syncNoop, err := SyncHTTPWithClient(client, dirPeer, baseURL, secret)
	if err != nil {
		t.Fatalf("second SyncHTTPWithClient: %v", err)
	}
	if syncNoop.PulledEvents != 0 || syncNoop.PushedEvents != 0 || syncNoop.Digest != syncRes.Digest {
		t.Fatalf("expected 0/0 noop short-circuit, got %+v", syncNoop)
	}

	// 6. GET /events/<prefix> returns full verbatim 106 KiB blob JSON.
	evGetStatus, evGetDoc, err := httpRequestJSONStatus(client, baseURL+"/events/"+evPeer.EventID[:8], http.MethodGet, nil, secret)
	if err != nil || evGetStatus != http.StatusOK {
		t.Fatalf("GET /events/<prefix> failed: status=%d err=%v", evGetStatus, err)
	}
	evPayload := evGetDoc["payload"].(map[string]any)
	if evPayload["text"] != bigBlob {
		t.Fatalf("GET /events/<prefix> blob text mismatch: len=%d want=%d", len(fmt.Sprint(evPayload["text"])), len(bigBlob))
	}

	// 7. Verify /view endpoint obeys max_bytes cap in both JSON and Markdown.
	for _, fmtName := range []string{"json", "md"} {
		reqView, _ := http.NewRequest(http.MethodGet, baseURL+"/view?format="+fmtName+"&max_bytes=512", nil)
		reqView.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(reqView)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /view?format=%s status=%d body=%s", fmtName, resp.StatusCode, b)
		}
		trimmed := bytes.TrimSuffix(b, []byte("\n"))
		if len(trimmed) > 512 {
			t.Fatalf("GET /view?format=%s exceeded 512 bytes: %d", fmtName, len(trimmed))
		}
	}

	// 8. Speed benchmark: 20 delta syncs over persistent HTTP vs 5 bare Git syncs.
	const httpIters = 20
	var httpTotal time.Duration
	for i := 0; i < httpIters; i++ {
		if _, err := PostEvent(dirPeer, PostEventOptions{
			Author:  "bench-go",
			Text:    fmt.Sprintf("bench message %d", i),
			Summary: fmt.Sprintf("Bench %d", i),
		}); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		if _, err := SyncHTTPWithClient(client, dirPeer, baseURL, secret); err != nil {
			t.Fatalf("bench http sync %d: %v", i, err)
		}
		httpTotal += time.Since(t0)
	}
	httpAvg := httpTotal / httpIters

	// Also time pure resident HTTP /manifest + /sync delta RTT (no disk reload).
	peerRoom, err := LoadRoom(dirPeer)
	if err != nil {
		t.Fatal(err)
	}
	var wireTotal time.Duration
	for i := 0; i < httpIters; i++ {
		ev, err := NewRoomEvent("relay-1", "bench-wire", "human", map[string]any{
			"text":    fmt.Sprintf("wire bench %d", i),
			"summary": fmt.Sprintf("Wire bench %d", i),
		}, peerRoom.Heads(), peerRoom.MaxHLCMS()+1)
		if err != nil {
			t.Fatal(err)
		}
		peerRoom.IngestEvent(ev)
		t0 := time.Now()
		stM, _, err := httpRequestJSONStatus(client, baseURL+"/manifest", http.MethodGet, nil, secret)
		if err != nil || stM != http.StatusOK {
			t.Fatalf("wire manifest %d: %d %v", i, stM, err)
		}
		stS, _, err := httpRequestJSONStatus(client, baseURL+"/sync", http.MethodPost, map[string]any{
			"have_events":    sortedKeys(peerRoom.Delivered),
			"have_summaries": []string{},
			"events":         []any{ev.ToMap()},
			"summaries":      []any{},
		}, secret)
		if err != nil || stS != http.StatusOK {
			t.Fatalf("wire sync %d: %d %v", i, stS, err)
		}
		wireTotal += time.Since(t0)
	}
	wireAvg := wireTotal / httpIters

	bareRepo := filepath.Join(tmp, "bench.git")
	if out, err := exec.Command("git", "init", "--bare", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	dirGitBench, err := InitRoom("relay-1", filepath.Join(tmp, "git-bench"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGit(dirGitBench, bareRepo, "main", 4); err != nil {
		t.Fatal(err)
	}
	const gitIters = 5
	var gitTotal time.Duration
	for i := 0; i < gitIters; i++ {
		if _, err := PostEvent(dirGitBench, PostEventOptions{
			Author:  "bench-git",
			Text:    fmt.Sprintf("git bench %d", i),
			Summary: fmt.Sprintf("Git bench %d", i),
		}); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		if _, err := SyncGit(dirGitBench, bareRepo, "main", 4); err != nil {
			t.Fatalf("bench git sync %d: %v", i, err)
		}
		gitTotal += time.Since(t0)
	}
	gitAvg := gitTotal / gitIters
	t.Logf("BENCH Go resident HTTP wire (/manifest+/sync) avg: %v | full SyncHTTP avg: %v (with 106 KiB blob) vs bare Git sync avg: %v (wire speedup: %.1fx)",
		wireAvg, httpAvg, gitAvg, float64(gitAvg)/float64(wireAvg))

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("ServeHTTP shutdown error: %v", err)
	}
}

func TestLiveMultiPeerGitAndHTTPDeltaSync(t *testing.T) {
	tmp := t.TempDir()

	// === Part 1: Live Bare-Git Multi-Peer Sync + Invite/Join ===
	bareRepo := filepath.Join(tmp, "shared.git")
	if out, err := exec.Command("git", "init", "--bare", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	peerARoot := filepath.Join(tmp, "peer-a-rooms")
	peerBRoot := filepath.Join(tmp, "peer-b-rooms")

	dirA, err := InitRoom("cross-room", peerARoot, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	evA, err := PostEvent(dirA, PostEventOptions{
		Author:  "alice",
		Summary: "Peer A greeting with unicode",
		Text:    "Hello from Peer A <tag> & 日本語 🚀",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGit(dirA, bareRepo, "main", 4); err != nil {
		t.Fatalf("Peer A SyncGit: %v", err)
	}

	inviteURI, err := BuildInviteURI("cross-room", "git", bareRepo, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	dirB, joinRes, _, err := JoinRoom(inviteURI, peerBRoot, 10*time.Second, nil, "")
	if err != nil {
		t.Fatalf("Peer B JoinRoom: %v", err)
	}
	if joinRes.PulledEvents != 1 {
		t.Fatalf("expected 1 pulled event on join, got %+v", joinRes)
	}

	// Post a 100 KiB blob with inline <summary> tag from Peer B and sync over Git.
	evB, err := PostEvent(dirB, PostEventOptions{
		Author: "bot-b",
		Kind:   "bot_reply",
		Model:  "go-client",
		Text:   "Hello from Peer B <check> & Кириллица\n" + strings.Repeat("GO-BLOB-LINE-0123456789\n", 4400) + "\n<summary>Peer B 100 KiB blob reply</summary>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGit(dirB, bareRepo, "main", 4); err != nil {
		t.Fatalf("Peer B SyncGit: %v", err)
	}
	if _, err := SyncGit(dirA, bareRepo, "main", 4); err != nil {
		t.Fatalf("Peer A SyncGit pull: %v", err)
	}

	rmA, err := LoadRoom(dirA)
	if err != nil {
		t.Fatal(err)
	}
	rmB, err := LoadRoom(dirB)
	if err != nil {
		t.Fatal(err)
	}
	if rmA.Digest() != rmB.Digest() {
		t.Fatalf("GIT multi-peer digest mismatch:\nA: %s\nB: %s", rmA.Digest(), rmB.Digest())
	}
	if _, ok := rmB.Delivered[evA.EventID]; !ok {
		t.Fatalf("Peer B missing evA %s", evA.EventID)
	}
	gotBlob, err := rmA.GetEvent(evB.EventID[:8])
	if err != nil || gotBlob.EventID != evB.EventID {
		t.Fatalf("Peer A prefix lookup for Peer B blob failed: %v", err)
	}

	// === Part 2: Live Loopback TCP HTTP Delta Sync ===
	const token = "peer-http-token-1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addrCh := make(chan string, 1)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ServeHTTP(ctx, dirB, "127.0.0.1:0", token, func(_, addr string) {
			addrCh <- addr
		})
	}()
	var srvURL string
	select {
	case addr := <-addrCh:
		srvURL = "http://" + addr
	case err := <-srvDone:
		t.Fatalf("ServeHTTP exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ServeHTTP")
	}

	evReply, err := PostEvent(dirA, PostEventOptions{
		Author:  "carol",
		Text:    "HTTP reply <ok> & 漢字",
		Summary: "HTTP delta reply",
		ReplyTo: evB.EventID,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpRes, err := SyncHTTP(dirA, srvURL, token, 10*time.Second)
	if err != nil {
		t.Fatalf("SyncHTTP failed: %v", err)
	}
	if httpRes.PushedEvents != 1 {
		t.Fatalf("expected 1 pushed event over HTTP, got %+v", httpRes)
	}
	rmA, _ = LoadRoom(dirA)
	rmB, _ = LoadRoom(dirB)
	if rmA.Digest() != rmB.Digest() || len(rmB.Delivered) != 3 {
		t.Fatalf("HTTP converged mismatch: A=%s(%d) B=%s(%d)", rmA.Digest(), len(rmA.Delivered), rmB.Digest(), len(rmB.Delivered))
	}
	if _, ok := rmB.Delivered[evReply.EventID]; !ok {
		t.Fatalf("Peer B missing HTTP reply %s", evReply.EventID)
	}

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("ServeHTTP shutdown: %v", err)
	}
}

func TestSyncGitDeadRemoteWithCachedCloneFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, string(out))
	}
	rdir, err := InitRoom("dead-remote", filepath.Join(tmp, "rooms"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hlc1 := int64(1000)
	if _, err := PostEvent(rdir, PostEventOptions{Author: "alice", Text: "first post", Summary: "First post", HLCMS: &hlc1}); err != nil {
		t.Fatal(err)
	}
	res, err := SyncGit(rdir, bareRepo, "willow", 4)
	if err != nil {
		t.Fatalf("initial SyncGit: %v", err)
	}
	if res.PushedEvents != 1 {
		t.Fatalf("expected 1 pushed event, got %d", res.PushedEvents)
	}

	// Remove the bare repo while .sync-git remains cached.
	if err := os.RemoveAll(bareRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGit(rdir, bareRepo, "willow", 4); err == nil || !strings.Contains(err.Error(), "git fetch failed") {
		t.Fatalf("expected git fetch failed error on deleted remote, got %v", err)
	}

	// Switching cached .sync-git to a nonexistent path also fails closed.
	missing := filepath.Join(tmp, "does-not-exist.git")
	if _, err := SyncGit(rdir, missing, "willow", 4); err == nil || !strings.Contains(err.Error(), "git fetch failed") {
		t.Fatalf("expected git fetch failed error on missing remote, got %v", err)
	}
}

func TestSyncGitNewBranchOnNonEmptyRepoCreatesCleanOrphan(t *testing.T) {
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "nonempty.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, string(out))
	}
	seed := filepath.Join(tmp, "seed")
	if out, err := exec.Command("git", "clone", bareRepo, seed).CombinedOutput(); err != nil {
		t.Fatalf("git clone seed: %v: %s", err, string(out))
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# Main README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "src", "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", seed, "add", "-A"},
		{"-C", seed, "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "commit", "-m", "seed main"},
		{"-C", seed, "push", "origin", "HEAD:refs/heads/main"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}

	rdir, err := InitRoom("orphan-room", filepath.Join(tmp, "rooms"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hlc2 := int64(2000)
	ev, err := PostEvent(rdir, PostEventOptions{Author: "alice", Text: "hello willow", Summary: "Hello willow", HLCMS: &hlc2})
	if err != nil {
		t.Fatal(err)
	}
	res, err := SyncGit(rdir, bareRepo, "willow", 4)
	if err != nil {
		t.Fatalf("SyncGit orphan branch: %v", err)
	}
	if res.PushedEvents != 1 {
		t.Fatalf("expected 1 pushed event, got %d", res.PushedEvents)
	}

	treeOut, err := exec.Command("git", "-C", bareRepo, "ls-tree", "-r", "--name-only", "refs/heads/willow").CombinedOutput()
	if err != nil {
		t.Fatalf("ls-tree willow: %v: %s", err, string(treeOut))
	}
	lines := strings.Split(strings.TrimSpace(string(treeOut)), "\n")
	sort.Strings(lines)
	want := []string{
		"rooms/orphan-room/events/" + ev.EventID + ".json",
		"rooms/orphan-room/room.json",
	}
	sort.Strings(want)
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("leaked or unexpected files on willow branch:\ngot:  %v\nwant: %v", lines, want)
	}

	parentsOut, err := exec.Command("git", "-C", bareRepo, "log", "--format=%P", "refs/heads/willow").CombinedOutput()
	if err != nil {
		t.Fatalf("git log willow: %v: %s", err, string(parentsOut))
	}
	if strings.TrimSpace(string(parentsOut)) != "" {
		t.Fatalf("expected true orphan commit with no parents, got %q", strings.TrimSpace(string(parentsOut)))
	}
}

func TestSyncGitRetryDoesNotDoubleCountPushedEvents(t *testing.T) {
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "retry.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, string(out))
	}
	dirA, err := InitRoom("retry-room", filepath.Join(tmp, "peer-a"), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	hlc1 := int64(1000)
	ev0, err := PostEvent(dirA, PostEventOptions{Author: "alice", Text: "seed", Summary: "Seed event", HLCMS: &hlc1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGit(dirA, bareRepo, "willow", 4); err != nil {
		t.Fatal(err)
	}

	hlc2 := int64(2000)
	ev1, err := PostEvent(dirA, PostEventOptions{Author: "alice", Text: "after retry", Summary: "After retry", HLCMS: &hlc2})
	if err != nil {
		t.Fatal(err)
	}
	hlc3 := int64(2001)
	if _, err := PostSummary(dirA, PostSummaryOptions{
		Author:      "summarizer",
		ModelID:     "test-model",
		SummaryText: "Two events summary",
		SpanHashes:  []string{ev0.EventID, ev1.EventID},
		Level:       1,
		HLCMS:       &hlc3,
	}); err != nil {
		t.Fatal(err)
	}

	sentinel := filepath.Join(tmp, "first-push-rejected")
	hookPath := filepath.Join(bareRepo, "hooks", "pre-receive")
	hookBody := fmt.Sprintf("#!/bin/sh\nif [ ! -f '%s' ]; then\n  touch '%s'\n  echo 'simulated reject' >&2\n  exit 1\nfi\nexit 0\n", sentinel, sentinel)
	if err := os.WriteFile(hookPath, []byte(hookBody), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := SyncGit(dirA, bareRepo, "willow", 4)
	if err != nil {
		t.Fatalf("SyncGit with retry: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("expected pre-receive sentinel to exist: %v", err)
	}
	if res.PushedEvents != 1 || res.PushedSummaries != 1 {
		t.Fatalf("expected pushed_events=1, pushed_summaries=1 after retry, got events=%d summaries=%d", res.PushedEvents, res.PushedSummaries)
	}
}

func TestSaveRoomRemoteEmbeddedCredentialsSets0600(t *testing.T) {
	tmp := t.TempDir()
	rdir, err := InitRoom("cred-room", tmp, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveRoomRemote(rdir, "git", "https://alice:ghp_secret_token@github.com/org/private-willow.git", "willow", ""); err != nil {
		t.Fatalf("SaveRoomRemote: %v", err)
	}
	fi, err := os.Stat(filepath.Join(rdir, "room.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected room.json mode 0600 for embedded URL credentials, got %04o", fi.Mode().Perm())
	}
}
