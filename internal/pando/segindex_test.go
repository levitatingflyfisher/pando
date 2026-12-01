package pando

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSegIndexEncodeDecodeAndCRCIntegrity(t *testing.T) {
	want := SegIndexEntry{
		MsgID:   42,
		Offset:  123456,
		Length:  789,
		Flags:   SegFlagPast,
		LineCRC: SegLineCRC([]byte(`{"i":42,"kind":"past","text":"hello"}`)),
	}
	rec := EncodeSegRecord(want)
	if len(rec) != SegIndexRecordSize {
		t.Fatalf("record size = %d, want %d", len(rec), SegIndexRecordSize)
	}
	got, ok := DecodeSegRecord(rec[:])
	if !ok || got != want {
		t.Fatalf("round-trip failed: got=%+v ok=%v want=%+v", got, ok, want)
	}

	// Flipping any single bit in the 32-byte record must fail RecCRC verification.
	for byteIdx := 0; byteIdx < SegIndexRecordSize; byteIdx++ {
		corrupt := rec
		corrupt[byteIdx] ^= 0x01
		if _, ok := DecodeSegRecord(corrupt[:]); ok {
			t.Fatalf("bitflip at byte %d was not caught by CRC32C", byteIdx)
		}
	}
}

func TestSegIndexTailReadParityAndFallback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pando", "work")
	baseTime := time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)
	step := 0
	nowFn := func() time.Time {
		ts := baseTime.Add(time.Duration(step) * time.Minute)
		step++
		return ts
	}
	c, err := Open(ctx, Config{Dir: dir, Now: nowFn, SegIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 120; i++ {
		if _, err := c.Append(ctx, KindUser, fmt.Sprintf("message number %d about the blue door", i)); err != nil {
			c.Close()
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	days, err := dayFiles(filepath.Join(dir, "main"))
	if err != nil || len(days) != 1 {
		t.Fatalf("dayFiles: %v len=%d", err, len(days))
	}
	jsonlPath := filepath.Join(dir, "main", days[0])
	idxPath := SegIndexPath(jsonlPath)

	// Appends should have populated the .idx sidecar automatically.
	cnt, ok := InspectSegIndex(jsonlPath)
	if !ok || cnt != 120 {
		t.Fatalf("InspectSegIndex = (%d, %v), want (120, true)", cnt, ok)
	}

	indexedMsgs, usedIdx, err := ReadTailMessages(jsonlPath, 20)
	if err != nil || !usedIdx || len(indexedMsgs) != 20 {
		t.Fatalf("indexed ReadTailMessages: len=%d usedIdx=%v err=%v", len(indexedMsgs), usedIdx, err)
	}

	// Remove .idx -> must transparently fall back and return identical messages.
	if err := os.Remove(idxPath); err != nil {
		t.Fatal(err)
	}
	fallbackMsgs, usedIdx2, err := ReadTailMessages(jsonlPath, 20)
	if err != nil || usedIdx2 || len(fallbackMsgs) != 20 {
		t.Fatalf("fallback ReadTailMessages: len=%d usedIdx=%v err=%v", len(fallbackMsgs), usedIdx2, err)
	}
	for i := range indexedMsgs {
		if indexedMsgs[i] != fallbackMsgs[i] {
			t.Fatalf("mismatch at %d: %+v != %+v", i, indexedMsgs[i], fallbackMsgs[i])
		}
	}

	// Rebuild .idx with BuildSegIndex -> indexed fast path returns again.
	built, err := BuildSegIndex(jsonlPath)
	if err != nil || built != 120 {
		t.Fatalf("BuildSegIndex = (%d, %v), want (120, nil)", built, err)
	}
	rebuiltMsgs, usedIdx3, err := ReadTailMessages(jsonlPath, 20)
	if err != nil || !usedIdx3 || len(rebuiltMsgs) != 20 {
		t.Fatalf("rebuilt ReadTailMessages: len=%d usedIdx=%v err=%v", len(rebuiltMsgs), usedIdx3, err)
	}

	// Corrupt a byte inside .idx -> must detect CRC32C failure and fall back cleanly.
	idxData, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	idxData[len(idxData)-5] ^= 0xFF
	if err := os.WriteFile(idxPath, idxData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := InspectSegIndex(jsonlPath); ok {
		t.Fatal("InspectSegIndex accepted corrupted .idx record")
	}
	corruptFallback, usedIdx4, err := ReadTailMessages(jsonlPath, 20)
	if err != nil || usedIdx4 || len(corruptFallback) != 20 {
		t.Fatalf("corrupt .idx fallback failed: len=%d usedIdx=%v err=%v", len(corruptFallback), usedIdx4, err)
	}
	if corruptFallback[19].I != 119 {
		t.Fatalf("last msg ID = %d, want 119", corruptFallback[19].I)
	}

	// Truncate .idx to non-multiple of 32 -> must fall back cleanly.
	if err := os.WriteFile(idxPath, idxData[:17], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := InspectSegIndex(jsonlPath); ok {
		t.Fatal("InspectSegIndex accepted partial .idx file")
	}

	// ViewContextOf must still match OpenReadOnly byte-for-byte with and without .idx.
	full, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantView := full.ViewContext()
	if _, err := BuildSegIndex(jsonlPath); err != nil {
		t.Fatal(err)
	}
	gotIndexedView, err := ViewContextOf(dir)
	if err != nil || gotIndexedView != wantView {
		t.Fatalf("indexed ViewContextOf mismatch: err=%v", err)
	}
	_ = os.Remove(idxPath)
	gotUnindexedView, err := ViewContextOf(dir)
	if err != nil || gotUnindexedView != wantView {
		t.Fatalf("unindexed ViewContextOf mismatch: err=%v", err)
	}
}

func makeBenchDayFile(b *testing.B, nMsgs int) (storeDir, jsonlPath string) {
	b.Helper()
	prevNoSync := noSync
	noSync = true
	b.Cleanup(func() { noSync = prevNoSync })

	storeDir = filepath.Join(b.TempDir(), "pando", "work")
	if err := os.MkdirAll(filepath.Join(storeDir, "main"), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(storeDir, "tree"), 0o700); err != nil {
		b.Fatal(err)
	}
	jsonlPath = filepath.Join(storeDir, "main", "2026-11-23.jsonl")
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	payload := strings.Repeat("household planning discussion about budgets, calendar, and projects ", 6)
	baseTime := time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)
	for i := 0; i < nMsgs; i++ {
		m := Message{
			I:    int64(i),
			Kind: KindUser,
			Text: fmt.Sprintf("msg %d: %s", i, payload),
			Size: len(payload) + 12,
			Date: baseTime.Add(time.Duration(i) * time.Second).Format(DateLayout),
		}
		line, err := encodeLine(m)
		if err != nil {
			f.Close()
			b.Fatal(err)
		}
		if _, err := f.Write(line); err != nil {
			f.Close()
			b.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}

	// Minimal valid view.json covering 0 messages so ViewContextOf reads the last 20 raw tail messages.
	vf := viewState{Count: 0}
	vdata, err := vf.encode()
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "view.json"), vdata, 0o600); err != nil {
		b.Fatal(err)
	}
	return storeDir, jsonlPath
}

// BenchmarkTailRead compares Before (full JSONL scan from byte 0) vs After
// (O(1) 32-byte fixed-stride .idx ReadAt with CRC32C verification) on a
// 10,000-message (~5 MB) day file.
func BenchmarkTailRead(b *testing.B) {
	storeDir, jsonlPath := makeBenchDayFile(b, 10_000)

	b.Run("Before_JSONLScan_Tail20", func(b *testing.B) {
		_ = os.Remove(SegIndexPath(jsonlPath))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			msgs, usedIdx, err := ReadTailMessages(jsonlPath, 20)
			if err != nil || usedIdx || len(msgs) != 20 {
				b.Fatalf("unexpected: len=%d usedIdx=%v err=%v", len(msgs), usedIdx, err)
			}
		}
	})

	if _, err := BuildSegIndex(jsonlPath); err != nil {
		b.Fatal(err)
	}

	b.Run("After_SegIndex32B_Tail20", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			msgs, usedIdx, err := ReadTailMessages(jsonlPath, 20)
			if err != nil || !usedIdx || len(msgs) != 20 {
				b.Fatalf("unexpected: len=%d usedIdx=%v err=%v", len(msgs), usedIdx, err)
			}
		}
	})

	b.Run("Before_ViewContextOf_NoIdx", func(b *testing.B) {
		_ = os.Remove(SegIndexPath(jsonlPath))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			txt, err := ViewContextOf(storeDir)
			if err != nil || txt == "" {
				b.Fatalf("ViewContextOf failed: %v", err)
			}
		}
	})

	if _, err := BuildSegIndex(jsonlPath); err != nil {
		b.Fatal(err)
	}

	b.Run("After_ViewContextOf_SegIndex32B", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			txt, err := ViewContextOf(storeDir)
			if err != nil || txt == "" {
				b.Fatalf("ViewContextOf failed: %v", err)
			}
		}
	})
}
