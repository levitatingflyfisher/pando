package pando

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"os"
)

// SegIndexRecordSize is the fixed byte stride of one record in a .jsonl.idx
// sidecar file (32 bytes = half a CPU cache line, little-endian, zero padding).
//
// Layout:
//
//	[0..8)   MsgID   int64  (message sequence number m.I)
//	[8..16)  Offset  int64  (byte offset of JSONL line in .jsonl file)
//	[16..20) Length  uint32 (byte length of JSONL line excluding trailing '\n')
//	[20..24) Flags   uint32 (bit 0 = SegFlagPast; reserved bits 1..31 = 0)
//	[24..28) LineCRC uint32 (CRC32C Castagnoli of raw JSONL line bytes)
//	[28..32) RecCRC  uint32 (CRC32C Castagnoli of bytes [0..28) of this record)
const SegIndexRecordSize = 32

// SegFlagPast marks an imported (kind=past) message in Flags.
const SegFlagPast uint32 = 1 << 0

var segCRCTable = crc32.MakeTable(crc32.Castagnoli)

// SegIndexEntry is one 32-byte fixed-stride index record for a single JSONL line.
type SegIndexEntry struct {
	MsgID   int64
	Offset  int64
	Length  uint32
	Flags   uint32
	LineCRC uint32
}

// SegTailLine is one verified raw JSONL line read directly via ReadAt using the
// sidecar segment index.
type SegTailLine struct {
	Entry SegIndexEntry
	Raw   []byte
}

// SegIndexPath returns the optional sidecar index path for a JSONL day file.
// Because dayFiles() matches only "*.jsonl", ".jsonl.idx" is invisible to older
// readers and preserves 100% on-disk format compatibility.
func SegIndexPath(jsonlPath string) string {
	return jsonlPath + ".idx"
}

// SegLineCRC returns the CRC32C Castagnoli checksum of a raw JSONL line
// (without its trailing newline).
func SegLineCRC(line []byte) uint32 {
	return crc32.Checksum(line, segCRCTable)
}

// EncodeSegRecord packs e into a 32-byte little-endian record with a trailing
// CRC32C Castagnoli checksum over bytes [0..28).
func EncodeSegRecord(e SegIndexEntry) [SegIndexRecordSize]byte {
	var buf [SegIndexRecordSize]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(e.MsgID))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(e.Offset))
	binary.LittleEndian.PutUint32(buf[16:20], e.Length)
	binary.LittleEndian.PutUint32(buf[20:24], e.Flags)
	binary.LittleEndian.PutUint32(buf[24:28], e.LineCRC)
	recCRC := crc32.Checksum(buf[0:28], segCRCTable)
	binary.LittleEndian.PutUint32(buf[28:32], recCRC)
	return buf
}

// DecodeSegRecord unpacks a 32-byte record and verifies its Castagnoli RecCRC.
func DecodeSegRecord(buf []byte) (SegIndexEntry, bool) {
	if len(buf) != SegIndexRecordSize {
		return SegIndexEntry{}, false
	}
	want := binary.LittleEndian.Uint32(buf[28:32])
	got := crc32.Checksum(buf[0:28], segCRCTable)
	if got != want {
		return SegIndexEntry{}, false
	}
	return SegIndexEntry{
		MsgID:   int64(binary.LittleEndian.Uint64(buf[0:8])),
		Offset:  int64(binary.LittleEndian.Uint64(buf[8:16])),
		Length:  binary.LittleEndian.Uint32(buf[16:20]),
		Flags:   binary.LittleEndian.Uint32(buf[20:24]),
		LineCRC: binary.LittleEndian.Uint32(buf[24:28]),
	}, true
}

// AppendSegIndex appends one 32-byte record to the sidecar .idx file for
// jsonlPath. It is best-effort acceleration metadata: any crash-induced gap or
// staleness is detected automatically in O(1) by InspectSegIndex and falls back
// cleanly to the canonical JSONL file.
func AppendSegIndex(jsonlPath string, e SegIndexEntry) error {
	idxPath := SegIndexPath(jsonlPath)
	f, err := os.OpenFile(idxPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE|noFollow, fileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	rec := EncodeSegRecord(e)
	_, err = f.Write(rec[:])
	return err
}

// BuildSegIndex scans an existing JSONL day file once and atomically writes its
// 32-byte fixed-stride sidecar index. Returns the number of indexed records.
func BuildSegIndex(jsonlPath string) (int64, error) {
	data, err := os.ReadFile(jsonlPath)
	if err != nil {
		return 0, err
	}
	end := bytes.LastIndexByte(data, '\n') + 1
	data = data[:end]

	var out bytes.Buffer
	var count int64
	for off := 0; off < len(data); {
		relEnd := bytes.IndexByte(data[off:], '\n')
		if relEnd < 0 {
			break
		}
		line := data[off : off+relEnd]
		var hdr struct {
			I    int64  `json:"i"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &hdr); err != nil {
			return 0, err
		}
		var flags uint32
		if normKind(hdr.Kind) == KindPast {
			flags |= SegFlagPast
		}
		rec := EncodeSegRecord(SegIndexEntry{
			MsgID:   hdr.I,
			Offset:  int64(off),
			Length:  uint32(len(line)),
			Flags:   flags,
			LineCRC: SegLineCRC(line),
		})
		out.Write(rec[:])
		count++
		off += relEnd + 1
	}
	if err := writeAtomic(SegIndexPath(jsonlPath), out.Bytes()); err != nil {
		return 0, err
	}
	return count, nil
}

// InspectSegIndex checks in O(1) (two Stat calls + two tiny ReadAt calls, never
// scanning byte 0) whether jsonlPath has a fresh, integrity-verified sidecar
// index matching the exact byte size and tail CRC32C of jsonlPath.
// Returns (recordCount, true) if valid, or (0, false) if missing/stale/corrupt.
func InspectSegIndex(jsonlPath string) (int64, bool) {
	jf, err := os.Open(jsonlPath)
	if err != nil {
		return 0, false
	}
	defer jf.Close()
	jst, err := jf.Stat()
	if err != nil {
		return 0, false
	}
	if jst.Size() == 0 {
		return 0, false
	}

	ixf, err := os.Open(SegIndexPath(jsonlPath))
	if err != nil {
		return 0, false
	}
	defer ixf.Close()
	ist, err := ixf.Stat()
	if err != nil {
		return 0, false
	}
	idxSize := ist.Size()
	if idxSize <= 0 || idxSize%SegIndexRecordSize != 0 {
		return 0, false
	}

	var lastBuf [SegIndexRecordSize]byte
	if _, err := ixf.ReadAt(lastBuf[:], idxSize-SegIndexRecordSize); err != nil {
		return 0, false
	}
	last, ok := DecodeSegRecord(lastBuf[:])
	if !ok || last.Offset < 0 {
		return 0, false
	}
	// Exact EOF anchor: any append, truncation, or torn tail invalidates immediately.
	if last.Offset+int64(last.Length)+1 != jst.Size() {
		return 0, false
	}

	// Verify the tail line's CRC32C and terminating newline via ReadAt.
	tailBuf := make([]byte, int(last.Length)+1)
	if _, err := jf.ReadAt(tailBuf, last.Offset); err != nil {
		return 0, false
	}
	if tailBuf[last.Length] != '\n' {
		return 0, false
	}
	if SegLineCRC(tailBuf[:last.Length]) != last.LineCRC {
		return 0, false
	}
	return idxSize / SegIndexRecordSize, true
}

// ReadTailIndexed jumps directly to the last n records of jsonlPath in O(1)
// using its 32-byte sidecar index and a single contiguous ReadAt on the JSONL
// file. Every index record RecCRC and every JSONL line LineCRC is verified.
// Returns (lines, totalRecordsInFile, true) on success, or (nil, 0, false) if
// the sidecar is absent, stale, or fails any integrity check.
func ReadTailIndexed(jsonlPath string, n int) ([]SegTailLine, int64, bool) {
	if n <= 0 {
		cnt, ok := InspectSegIndex(jsonlPath)
		return nil, cnt, ok
	}

	jf, err := os.Open(jsonlPath)
	if err != nil {
		return nil, 0, false
	}
	defer jf.Close()
	jst, err := jf.Stat()
	if err != nil || jst.Size() <= 0 {
		return nil, 0, false
	}

	ixf, err := os.Open(SegIndexPath(jsonlPath))
	if err != nil {
		return nil, 0, false
	}
	defer ixf.Close()
	ist, err := ixf.Stat()
	if err != nil {
		return nil, 0, false
	}
	idxSize := ist.Size()
	if idxSize <= 0 || idxSize%SegIndexRecordSize != 0 {
		return nil, 0, false
	}

	total := idxSize / SegIndexRecordSize
	take := int64(n)
	if take > total {
		take = total
	}

	idxBytes := make([]byte, take*SegIndexRecordSize)
	startIdxOff := (total - take) * SegIndexRecordSize
	if _, err := ixf.ReadAt(idxBytes, startIdxOff); err != nil {
		return nil, 0, false
	}

	entries := make([]SegIndexEntry, take)
	for i := int64(0); i < take; i++ {
		e, ok := DecodeSegRecord(idxBytes[i*SegIndexRecordSize : (i+1)*SegIndexRecordSize])
		if !ok || e.Offset < 0 {
			return nil, 0, false
		}
		if i > 0 {
			prev := entries[i-1]
			if e.Offset != prev.Offset+int64(prev.Length)+1 {
				return nil, 0, false
			}
		}
		entries[i] = e
	}

	last := entries[len(entries)-1]
	if last.Offset+int64(last.Length)+1 != jst.Size() {
		return nil, 0, false
	}

	// Single contiguous ReadAt covering all `take` tail lines + trailing '\n'.
	firstOff := entries[0].Offset
	spanLen := (last.Offset + int64(last.Length) + 1) - firstOff
	if spanLen <= 0 || spanLen > jst.Size() {
		return nil, 0, false
	}
	rawSpan := make([]byte, spanLen)
	if _, err := jf.ReadAt(rawSpan, firstOff); err != nil && err != io.EOF {
		return nil, 0, false
	}

	out := make([]SegTailLine, len(entries))
	for i, e := range entries {
		rel := e.Offset - firstOff
		end := rel + int64(e.Length)
		if rel < 0 || end+1 > int64(len(rawSpan)) || rawSpan[end] != '\n' {
			return nil, 0, false
		}
		line := rawSpan[rel:end]
		if SegLineCRC(line) != e.LineCRC {
			return nil, 0, false
		}
		out[i] = SegTailLine{Entry: e, Raw: line}
	}
	return out, total, true
}

// ReadTailMessages reads the last n messages of a JSONL day file. When a valid,
// fresh 32-byte .idx sidecar exists it jumps directly via ReadAt in O(1)
// (usedIndex=true); otherwise it transparently falls back to scanning the JSONL
// file from byte 0 (usedIndex=false).
func ReadTailMessages(jsonlPath string, n int) (msgs []Message, usedIndex bool, err error) {
	if n <= 0 {
		return nil, false, nil
	}
	if lines, _, ok := ReadTailIndexed(jsonlPath, n); ok {
		out := make([]Message, len(lines))
		valid := true
		for i, l := range lines {
			var m Message
			if json.Unmarshal(l.Raw, &m) != nil || m.I != l.Entry.MsgID {
				valid = false
				break
			}
			m.Kind = normKind(m.Kind)
			out[i] = m
		}
		if valid {
			return out, true, nil
		}
	}

	// Backwards-compatible fallback: full JSONL scan from byte 0.
	data, err := readFile(jsonlPath)
	if err != nil {
		return nil, false, err
	}
	end := bytes.LastIndexByte(data, '\n') + 1
	data = data[:end]
	type span struct{ off, n int }
	var spans []span
	for off := 0; off < len(data); {
		e := bytes.IndexByte(data[off:], '\n')
		if e < 0 {
			break
		}
		spans = append(spans, span{off, e})
		off += e + 1
	}
	start := len(spans) - n
	if start < 0 {
		start = 0
	}
	out := make([]Message, 0, len(spans)-start)
	for _, sp := range spans[start:] {
		var m Message
		if err := json.Unmarshal(data[sp.off:sp.off+sp.n], &m); err != nil {
			return nil, false, err
		}
		m.Kind = normKind(m.Kind)
		out = append(out, m)
	}
	return out, false, nil
}
