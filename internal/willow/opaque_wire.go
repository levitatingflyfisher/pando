package willow

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	// OpaqueWireVersion is the Willow opaque binary frame format version.
	OpaqueWireVersion uint8 = 1

	// OpaqueFrameHeaderSize is the fixed 84-byte opaque binary header length.
	// Layout:
	//   [0:4]   Magic ("WLF1")
	//   [4]     Version (1)
	//   [5]     Flags (bit 0 = FinalChunk, bit 1 = PaddedBucket)
	//   [6:8]   Reserved (must be 0x0000)
	//   [8:40]  OpaqueRoomTag (32-byte keyed HMAC room/mailbox tag)
	//   [40:48] Epoch (uint64 big-endian)
	//   [48:64] ObjectTag (16-byte opaque stream ID)
	//   [64:68] ChunkIndex (uint32 big-endian, 0-based)
	//   [68:80] Nonce (12-byte AES-256-GCM nonce)
	//   [80:84] CiphertextLen (uint32 big-endian, includes 16-byte GCM tag)
	OpaqueFrameHeaderSize = 84

	// OpaqueMaxChunkBytes is the 4 MiB maximum plaintext chunk payload per frame.
	OpaqueMaxChunkBytes = 4 * 1024 * 1024

	// OpaqueNonceSize is the 96-bit AES-256-GCM nonce size.
	OpaqueNonceSize = 12

	// OpaqueTagSize is the 128-bit AES-256-GCM authentication tag size.
	OpaqueTagSize = 16

	// OpaqueMaxCiphertextBytes is the maximum encrypted payload + GCM tag per chunk.
	OpaqueMaxCiphertextBytes = OpaqueMaxChunkBytes + OpaqueTagSize

	// OpaqueMaxWireFrameBytes is the hard maximum wire bytes for one opaque frame.
	OpaqueMaxWireFrameBytes = OpaqueFrameHeaderSize + OpaqueMaxCiphertextBytes

	// OpaqueBucketSmall and OpaqueBucketLarge define fixed padding buckets (4 KiB / 64 KiB)
	// to reduce message-length traffic analysis on untrusted relays.
	OpaqueBucketSmall = 4096
	OpaqueBucketLarge = 65536

	// Frame header flags.
	OpaqueFlagFinal  uint8 = 1 << 0
	OpaqueFlagPadded uint8 = 1 << 1
	opaqueFlagMask   uint8 = OpaqueFlagFinal | OpaqueFlagPadded
)

var (
	// OpaqueWireMagic identifies Willow opaque binary frames (Willow Frame v1).
	OpaqueWireMagic = [4]byte{'W', 'L', 'F', '1'}

	ErrOpaqueFrameInvalid  = errors.New("willow opaque wire: invalid frame")
	ErrOpaqueFrameTooLarge = errors.New("willow opaque wire: chunk exceeds 4 MiB limit")
	ErrOpaqueAuthFailed    = errors.New("willow opaque wire: AEAD authentication failed")
	ErrOpaqueStreamBroken  = errors.New("willow opaque wire: incomplete, reordered, or spliced chunk stream")
	ErrOpaqueNotFound      = errors.New("willow opaque wire: object not found")

	opaqueMailboxHexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	opaqueObjectKeyRe  = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)
)

// DeriveChunkNonce derives the per-chunk 12-byte GCM nonce as
// baseNonce XOR big-endian uint64(chunkIndex) in bytes [4:12].
func DeriveChunkNonce(baseNonce [OpaqueNonceSize]byte, chunkIndex uint64) [OpaqueNonceSize]byte {
	out := baseNonce
	hi := uint32(chunkIndex >> 32)
	lo := uint32(chunkIndex & 0xffffffff)
	origHi := binary.BigEndian.Uint32(out[4:8])
	origLo := binary.BigEndian.Uint32(out[8:12])
	binary.BigEndian.PutUint32(out[4:8], origHi^hi)
	binary.BigEndian.PutUint32(out[8:12], origLo^lo)
	return out
}

// WillowMediaChunkAAD builds the canonical chunk associated data string for
// chunked streaming AEAD media/blob encryption.
func WillowMediaChunkAAD(fileID string, chunkIndex uint64, isFinal bool) []byte {
	fin := 0
	if isFinal {
		fin = 1
	}
	return []byte(fmt.Sprintf("willow-frame-v1|media|%s|chunk|%d|final=%d", fileID, chunkIndex, fin))
}

// DeriveOpaqueMailboxID computes HMAC-SHA256(secret, "willow-mailbox-v1:<epoch>")
// to route opaque ciphertext through untrusted relays without revealing room names.
func DeriveOpaqueMailboxID(secret []byte, epoch uint64) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("willow-mailbox-v1:" + strconv.FormatUint(epoch, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// ChooseOpaqueBucketSize selects the padded bucket size (4 KiB, 64 KiB, or
// 64 KiB multiples) for a plaintext payload.
func ChooseOpaqueBucketSize(plaintextLen int) int {
	needed := plaintextLen + 4
	if needed <= OpaqueBucketSmall {
		return OpaqueBucketSmall
	}
	if needed <= OpaqueBucketLarge {
		return OpaqueBucketLarge
	}
	return ((needed + OpaqueBucketLarge - 1) / OpaqueBucketLarge) * OpaqueBucketLarge
}

// PadOpaqueBucket length-prefixes and zero-pads plaintext into a fixed bucket
// so small events do not leak exact byte lengths to an untrusted relay.
func PadOpaqueBucket(plaintext []byte) ([]byte, int) {
	bucket := ChooseOpaqueBucketSize(len(plaintext))
	out := make([]byte, bucket)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(plaintext)))
	copy(out[4:], plaintext)
	return out, bucket
}

// UnpadOpaqueBucket reverses PadOpaqueBucket with strict bounds validation.
func UnpadOpaqueBucket(padded []byte) ([]byte, error) {
	if len(padded) < 4 {
		return nil, fmt.Errorf("%w: padded bucket shorter than 4 bytes", ErrOpaqueFrameInvalid)
	}
	n := int(binary.BigEndian.Uint32(padded[0:4]))
	if n < 0 || 4+n > len(padded) {
		return nil, fmt.Errorf("%w: invalid padded length %d in %d-byte bucket", ErrOpaqueFrameInvalid, n, len(padded))
	}
	out := make([]byte, n)
	copy(out, padded[4:4+n])
	return out, nil
}

// OpaqueFrameHeader is the fixed 84-byte opaque envelope header visible to a
// dumb relay. It contains zero plaintext room names, authors, summaries,
// filenames, or event payloads.
type OpaqueFrameHeader struct {
	Magic         [4]byte
	Version       uint8
	Flags         uint8
	Reserved      [2]byte
	OpaqueRoomTag [32]byte
	Epoch         uint64
	ObjectTag     [16]byte
	ChunkIndex    uint32
	Nonce         [OpaqueNonceSize]byte
	CiphertextLen uint32
}

// IsFinal reports whether this chunk is the terminal chunk of its stream.
func (h OpaqueFrameHeader) IsFinal() bool {
	return h.Flags&OpaqueFlagFinal != 0
}

// IsPadded reports whether the chunk plaintext uses fixed bucket padding.
func (h OpaqueFrameHeader) IsPadded() bool {
	return h.Flags&OpaqueFlagPadded != 0
}

// MailboxHex returns the 64-char hex opaque routing mailbox tag for relays.
func (h OpaqueFrameHeader) MailboxHex() string {
	return hex.EncodeToString(h.OpaqueRoomTag[:])
}

// ObjectHex returns the 32-char hex opaque object correlation tag.
func (h OpaqueFrameHeader) ObjectHex() string {
	return hex.EncodeToString(h.ObjectTag[:])
}

// MarshalBinary encodes the header into its exact 84-byte big-endian wire form.
func (h OpaqueFrameHeader) MarshalBinary() []byte {
	var buf [OpaqueFrameHeaderSize]byte
	copy(buf[0:4], h.Magic[:])
	buf[4] = h.Version
	buf[5] = h.Flags
	copy(buf[6:8], h.Reserved[:])
	copy(buf[8:40], h.OpaqueRoomTag[:])
	binary.BigEndian.PutUint64(buf[40:48], h.Epoch)
	copy(buf[48:64], h.ObjectTag[:])
	binary.BigEndian.PutUint32(buf[64:68], h.ChunkIndex)
	copy(buf[68:80], h.Nonce[:])
	binary.BigEndian.PutUint32(buf[80:84], h.CiphertextLen)
	return buf[:]
}

// UnmarshalOpaqueHeader strictly parses and validates an 84-byte opaque frame header.
func UnmarshalOpaqueHeader(raw []byte) (OpaqueFrameHeader, error) {
	if len(raw) < OpaqueFrameHeaderSize {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: frame shorter than %d-byte header", ErrOpaqueFrameInvalid, OpaqueFrameHeaderSize)
	}
	var h OpaqueFrameHeader
	copy(h.Magic[:], raw[0:4])
	if h.Magic != OpaqueWireMagic {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: bad magic %q", ErrOpaqueFrameInvalid, string(h.Magic[:]))
	}
	h.Version = raw[4]
	if h.Version != OpaqueWireVersion {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: unsupported version %d", ErrOpaqueFrameInvalid, h.Version)
	}
	h.Flags = raw[5]
	if h.Flags&^opaqueFlagMask != 0 {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: unknown header flags 0x%02x", ErrOpaqueFrameInvalid, h.Flags)
	}
	copy(h.Reserved[:], raw[6:8])
	if h.Reserved[0] != 0 || h.Reserved[1] != 0 {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: non-zero reserved bytes", ErrOpaqueFrameInvalid)
	}
	copy(h.OpaqueRoomTag[:], raw[8:40])
	h.Epoch = binary.BigEndian.Uint64(raw[40:48])
	if h.Epoch == 0 {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: epoch must be >= 1", ErrOpaqueFrameInvalid)
	}
	copy(h.ObjectTag[:], raw[48:64])
	h.ChunkIndex = binary.BigEndian.Uint32(raw[64:68])
	copy(h.Nonce[:], raw[68:80])
	h.CiphertextLen = binary.BigEndian.Uint32(raw[80:84])
	if h.CiphertextLen < OpaqueTagSize {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: ciphertext_len %d < GCM tag size %d", ErrOpaqueFrameInvalid, h.CiphertextLen, OpaqueTagSize)
	}
	if int(h.CiphertextLen) > OpaqueMaxCiphertextBytes {
		return OpaqueFrameHeader{}, fmt.Errorf("%w: ciphertext_len %d exceeds max %d", ErrOpaqueFrameTooLarge, h.CiphertextLen, OpaqueMaxCiphertextBytes)
	}
	return h, nil
}

// OpaqueFrame is one self-contained encrypted chunk envelope ready to cross an
// untrusted HTTP relay, LAN drop, direct UDP socket, or shared folder.
type OpaqueFrame struct {
	Header     OpaqueFrameHeader
	Ciphertext []byte // encrypted payload || 16-byte AES-256-GCM tag
}

// MarshalBinary serializes the complete opaque frame (header || ciphertext || tag).
func (f OpaqueFrame) MarshalBinary() ([]byte, error) {
	if len(f.Ciphertext) < OpaqueTagSize {
		return nil, fmt.Errorf("%w: missing GCM tag", ErrOpaqueFrameInvalid)
	}
	if len(f.Ciphertext) > OpaqueMaxCiphertextBytes {
		return nil, fmt.Errorf("%w: ciphertext %d exceeds 4 MiB + tag limit", ErrOpaqueFrameTooLarge, len(f.Ciphertext))
	}
	hdr := f.Header
	hdr.Magic = OpaqueWireMagic
	hdr.Version = OpaqueWireVersion
	hdr.CiphertextLen = uint32(len(f.Ciphertext))
	out := make([]byte, OpaqueFrameHeaderSize+len(f.Ciphertext))
	copy(out[0:OpaqueFrameHeaderSize], hdr.MarshalBinary())
	copy(out[OpaqueFrameHeaderSize:], f.Ciphertext)
	return out, nil
}

// UnmarshalOpaqueFrame parses and bounds-checks a raw opaque wire frame.
func UnmarshalOpaqueFrame(raw []byte) (OpaqueFrame, error) {
	if len(raw) > OpaqueMaxWireFrameBytes {
		return OpaqueFrame{}, fmt.Errorf("%w: frame length %d exceeds max %d", ErrOpaqueFrameTooLarge, len(raw), OpaqueMaxWireFrameBytes)
	}
	h, err := UnmarshalOpaqueHeader(raw)
	if err != nil {
		return OpaqueFrame{}, err
	}
	wantLen := OpaqueFrameHeaderSize + int(h.CiphertextLen)
	if len(raw) != wantLen {
		return OpaqueFrame{}, fmt.Errorf("%w: frame length %d != expected %d", ErrOpaqueFrameInvalid, len(raw), wantLen)
	}
	ct := make([]byte, h.CiphertextLen)
	copy(ct, raw[OpaqueFrameHeaderSize:])
	return OpaqueFrame{Header: h, Ciphertext: ct}, nil
}

func deriveOpaqueStreamKey(epochSecret []byte, opaqueRoomTag [32]byte, epoch uint64, objectTag [16]byte) ([]byte, error) {
	info := fmt.Sprintf("willow-frame-v1|stream|%s|%d|%s", hex.EncodeToString(opaqueRoomTag[:]), epoch, hex.EncodeToString(objectTag[:]))
	return HKDFDerive32(epochSecret, opaqueRoomTag[:], []byte(info))
}

// OpaqueSealOptions configures chunking and padding for SealOpaqueStream.
type OpaqueSealOptions struct {
	// ChunkSize overrides the per-chunk plaintext byte cap (default and max: OpaqueMaxChunkBytes = 4 MiB).
	ChunkSize int
	// PadSmallChunks enables 4 KiB / 64 KiB bucket padding for small chunks (default: true).
	PadSmallChunks *bool
	// ObjectTag optionally fixes the 16-byte opaque stream identifier (random if zero).
	ObjectTag [16]byte
}

// SealOpaqueStream encrypts arbitrary plaintext into one or more Willow opaque
// binary frames (each <= 4 MiB payload) under the group's current epoch key.
func SealOpaqueStream(group *CausalKeyGroup, plaintext []byte, opts *OpaqueSealOptions) ([]OpaqueFrame, error) {
	if group == nil {
		return nil, fmt.Errorf("%w: causal key group required", ErrOpaqueFrameInvalid)
	}
	if _, active := group.Members[group.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: revoked device cannot seal opaque frames", ErrE2EERevokedDevice)
	}
	sec, err := group.EpochSecret(group.Epoch)
	if err != nil {
		return nil, err
	}
	roomTag := ComputeOpaqueRoomTag(sec, group.RoomID, group.Epoch)

	chunkSize := OpaqueMaxChunkBytes
	padSmall := true
	var objTag [16]byte
	if opts != nil {
		if opts.ChunkSize > 0 {
			if opts.ChunkSize > OpaqueMaxChunkBytes {
				return nil, fmt.Errorf("%w: requested chunk size %d > 4 MiB", ErrOpaqueFrameTooLarge, opts.ChunkSize)
			}
			chunkSize = opts.ChunkSize
		}
		if opts.PadSmallChunks != nil {
			padSmall = *opts.PadSmallChunks
		}
		objTag = opts.ObjectTag
	}
	var zeroObj [16]byte
	if objTag == zeroObj {
		rnd, err := randomBytes(16)
		if err != nil {
			return nil, err
		}
		copy(objTag[:], rnd)
	}

	baseNonceRaw, err := randomBytes(OpaqueNonceSize)
	if err != nil {
		return nil, err
	}
	var baseNonce [OpaqueNonceSize]byte
	copy(baseNonce[:], baseNonceRaw)

	streamKey, err := deriveOpaqueStreamKey(sec, roomTag, group.Epoch, objTag)
	if err != nil {
		return nil, err
	}

	// Always emit at least 1 chunk (even for empty 0-byte payload).
	totalChunks := 1
	if len(plaintext) > 0 {
		totalChunks = (len(plaintext) + chunkSize - 1) / chunkSize
	}

	frames := make([]OpaqueFrame, 0, totalChunks)
	for i := 0; i < totalChunks; i++ {
		start := i * chunkSize
		end := start + chunkSize
		if end > len(plaintext) {
			end = len(plaintext)
		}
		var chunkPlain []byte
		if start < len(plaintext) {
			chunkPlain = plaintext[start:end]
		}
		isFinal := i == totalChunks-1
		var flags uint8
		if isFinal {
			flags |= OpaqueFlagFinal
		}

		payloadToEncrypt := chunkPlain
		if padSmall && len(chunkPlain)+4 <= OpaqueBucketLarge && OpaqueBucketLarge <= OpaqueMaxChunkBytes {
			padded, _ := PadOpaqueBucket(chunkPlain)
			payloadToEncrypt = padded
			flags |= OpaqueFlagPadded
		}

		nonce := DeriveChunkNonce(baseNonce, uint64(i))
		hdr := OpaqueFrameHeader{
			Magic:         OpaqueWireMagic,
			Version:       OpaqueWireVersion,
			Flags:         flags,
			OpaqueRoomTag: roomTag,
			Epoch:         group.Epoch,
			ObjectTag:     objTag,
			ChunkIndex:    uint32(i),
			Nonce:         nonce,
			CiphertextLen: uint32(len(payloadToEncrypt) + OpaqueTagSize),
		}
		aad := hdr.MarshalBinary()
		ct, err := aesGCMSeal(streamKey, nonce[:], payloadToEncrypt, aad)
		if err != nil {
			return nil, err
		}
		frames = append(frames, OpaqueFrame{
			Header:     hdr,
			Ciphertext: ct,
		})
	}
	return frames, nil
}

// OpenOpaqueStream authenticates, decrypts, and reassembles an ordered slice of
// opaque frames under group. Fails closed on:
//   - empty frame slice, missing/duplicate/reordered chunks, or missing Final flag,
//   - cross-room / cross-epoch / cross-object chunk splicing,
//   - unauthorized/revoked epoch (device does not hold EpochSecret),
//   - any single-bit tamper in header, nonce, flags, ciphertext, or GCM tag.
func OpenOpaqueStream(group *CausalKeyGroup, frames []OpaqueFrame) ([]byte, error) {
	if group == nil {
		return nil, fmt.Errorf("%w: causal key group required", ErrOpaqueFrameInvalid)
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("%w: empty frame stream", ErrOpaqueStreamBroken)
	}

	first := frames[0].Header
	sec, err := group.EpochSecret(first.Epoch)
	if err != nil {
		return nil, err
	}
	wantRoomTag := ComputeOpaqueRoomTag(sec, group.RoomID, first.Epoch)
	if first.OpaqueRoomTag != wantRoomTag {
		return nil, fmt.Errorf("%w: opaque room tag mismatch for room %q epoch %d", ErrOpaqueAuthFailed, group.RoomID, first.Epoch)
	}
	streamKey, err := deriveOpaqueStreamKey(sec, first.OpaqueRoomTag, first.Epoch, first.ObjectTag)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	for i, f := range frames {
		h := f.Header
		if h.Magic != OpaqueWireMagic || h.Version != OpaqueWireVersion || h.Reserved != [2]byte{} {
			return nil, fmt.Errorf("%w: chunk %d malformed header", ErrOpaqueFrameInvalid, i)
		}
		if h.OpaqueRoomTag != first.OpaqueRoomTag || h.Epoch != first.Epoch || h.ObjectTag != first.ObjectTag {
			return nil, fmt.Errorf("%w: chunk %d spliced from different room/epoch/object", ErrOpaqueStreamBroken, i)
		}
		if h.ChunkIndex != uint32(i) {
			return nil, fmt.Errorf("%w: expected chunk index %d, got %d", ErrOpaqueStreamBroken, i, h.ChunkIndex)
		}
		wantFinal := i == len(frames)-1
		if h.IsFinal() != wantFinal {
			return nil, fmt.Errorf("%w: chunk %d final flag=%v, expected %v", ErrOpaqueStreamBroken, i, h.IsFinal(), wantFinal)
		}
		if int(h.CiphertextLen) != len(f.Ciphertext) || len(f.Ciphertext) < OpaqueTagSize || len(f.Ciphertext) > OpaqueMaxCiphertextBytes {
			return nil, fmt.Errorf("%w: chunk %d ciphertext length mismatch", ErrOpaqueFrameInvalid, i)
		}

		aad := h.MarshalBinary()
		plainChunk, err := aesGCMOpen(streamKey, h.Nonce[:], f.Ciphertext, aad)
		if err != nil {
			return nil, fmt.Errorf("%w: chunk %d: %v", ErrOpaqueAuthFailed, i, err)
		}
		if h.IsPadded() {
			plainChunk, err = UnpadOpaqueBucket(plainChunk)
			if err != nil {
				return nil, fmt.Errorf("%w: chunk %d unpad: %v", ErrOpaqueFrameInvalid, i, err)
			}
		}
		out.Write(plainChunk)
	}
	return out.Bytes(), nil
}

// SealRoomEventFrames encodes a Willow RoomEvent into opaque binary wire frames.
func SealRoomEventFrames(group *CausalKeyGroup, ev RoomEvent, opts *OpaqueSealOptions) ([]OpaqueFrame, error) {
	if ev.RoomID != group.RoomID {
		return nil, roomErrCoded("room_mismatch", "", "event room_id %q != group %q", ev.RoomID, group.RoomID)
	}
	canon, err := CanonicalJSON(ev.ToMap())
	if err != nil {
		return nil, err
	}
	return SealOpaqueStream(group, []byte(canon), opts)
}

// OpenRoomEventFrames decrypts, reassembles, and BFT-verifies a Willow RoomEvent
// from opaque binary wire frames.
func OpenRoomEventFrames(group *CausalKeyGroup, frames []OpaqueFrame) (RoomEvent, error) {
	plain, err := OpenOpaqueStream(group, frames)
	if err != nil {
		return RoomEvent{}, err
	}
	raw, err := decodeJSONUseNumber(plain)
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: decode decrypted event: %v", ErrOpaqueFrameInvalid, err)
	}
	return ParseRoomEvent(raw, group.RoomID, "")
}

// OpaqueTransport is a minimal 4-verb transport interface over opaque encrypted
// frames. Because every frame is authenticated and encrypted end-to-end, this
// boundary rides cleanly over dumb HTTP relays, direct UDP sockets, Tailscale,
// LAN sync, or shared folders.
type OpaqueTransport interface {
	Put(ctx context.Context, mailboxHex, key string, wireFrame []byte) error
	Get(ctx context.Context, mailboxHex, key string) ([]byte, error)
	List(ctx context.Context, mailboxHex string) ([]string, error)
	Delete(ctx context.Context, mailboxHex, key string) error
}

func validateRelayPathParams(mailboxHex, key string) error {
	if !opaqueMailboxHexRe.MatchString(mailboxHex) {
		return fmt.Errorf("%w: invalid opaque mailbox id %q", ErrOpaqueFrameInvalid, mailboxHex)
	}
	if key != "" && !opaqueObjectKeyRe.MatchString(key) {
		return fmt.Errorf("%w: invalid object key %q", ErrOpaqueFrameInvalid, key)
	}
	return nil
}

// MemoryOpaqueRelay is a data-blind, in-memory opaque relay that stores
// validated binary frames keyed solely by opaque 64-hex mailbox tags.
// It never holds room keys and cannot inspect room names, authors, or payloads.
type MemoryOpaqueRelay struct {
	mu      sync.RWMutex
	buckets map[string]map[string][]byte
}

// NewMemoryOpaqueRelay creates an empty data-blind opaque relay store.
func NewMemoryOpaqueRelay() *MemoryOpaqueRelay {
	return &MemoryOpaqueRelay{
		buckets: make(map[string]map[string][]byte),
	}
}

func (r *MemoryOpaqueRelay) Put(_ context.Context, mailboxHex, key string, wireFrame []byte) error {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return err
	}
	frame, err := UnmarshalOpaqueFrame(wireFrame)
	if err != nil {
		return err
	}
	if frame.Header.MailboxHex() != mailboxHex {
		return fmt.Errorf("%w: frame opaque room tag does not match mailbox %q", ErrOpaqueFrameInvalid, mailboxHex)
	}
	cp := make([]byte, len(wireFrame))
	copy(cp, wireFrame)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buckets[mailboxHex] == nil {
		r.buckets[mailboxHex] = make(map[string][]byte)
	}
	r.buckets[mailboxHex][key] = cp
	return nil
}

func (r *MemoryOpaqueRelay) Get(_ context.Context, mailboxHex, key string) ([]byte, error) {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.buckets[mailboxHex]
	if !ok {
		return nil, ErrOpaqueNotFound
	}
	raw, ok := b[key]
	if !ok {
		return nil, ErrOpaqueNotFound
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, nil
}

func (r *MemoryOpaqueRelay) List(_ context.Context, mailboxHex string) ([]string, error) {
	if err := validateRelayPathParams(mailboxHex, ""); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b := r.buckets[mailboxHex]
	keys := make([]string, 0, len(b))
	for k := range b {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

func (r *MemoryOpaqueRelay) Delete(_ context.Context, mailboxHex, key string) error {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if b, ok := r.buckets[mailboxHex]; ok {
		delete(b, key)
	}
	return nil
}

// RawStoredBytes returns a concatenated snapshot of all bytes held by the relay
// (useful in security tests to assert zero plaintext metadata leaks).
func (r *MemoryOpaqueRelay) RawStoredBytes() []byte {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var buf bytes.Buffer
	mboxes := make([]string, 0, len(r.buckets))
	for m := range r.buckets {
		mboxes = append(mboxes, m)
	}
	sort.Strings(mboxes)
	for _, m := range mboxes {
		buf.WriteString(m)
		keys := make([]string, 0, len(r.buckets[m]))
		for k := range r.buckets[m] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			buf.WriteString(k)
			buf.Write(r.buckets[m][k])
		}
	}
	return buf.Bytes()
}

// NewOpaqueRelayHTTPHandler exposes a data-blind opaque HTTP mailbox endpoint:
//   - PUT    /v1/mailbox/{mailboxHex}/objects/{key}
//   - GET    /v1/mailbox/{mailboxHex}/objects/{key}
//   - DELETE /v1/mailbox/{mailboxHex}/objects/{key}
//   - GET    /v1/mailbox/{mailboxHex}/objects
func NewOpaqueRelayHTTPHandler(relay *MemoryOpaqueRelay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/v1/mailbox/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.Split(rest, "/")
		if len(parts) < 2 || parts[1] != "objects" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		mailboxHex := parts[0]

		if len(parts) == 2 {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			keys, err := relay.List(r.Context(), mailboxHex)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSONResponse(w, http.StatusOK, map[string]any{"keys": keys})
			return
		}
		if len(parts) != 3 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		key := parts[2]

		switch r.Method {
		case http.MethodPut:
			raw, err := io.ReadAll(io.LimitReader(r.Body, OpaqueMaxWireFrameBytes+1))
			if err != nil {
				http.Error(w, "read body failed", http.StatusBadRequest)
				return
			}
			if len(raw) > OpaqueMaxWireFrameBytes {
				http.Error(w, "frame exceeds 4 MiB limit", http.StatusRequestEntityTooLarge)
				return
			}
			if err := relay.Put(r.Context(), mailboxHex, key, raw); err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrOpaqueFrameTooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				http.Error(w, err.Error(), status)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			raw, err := relay.Get(r.Context(), mailboxHex, key)
			if err != nil {
				if errors.Is(err, ErrOpaqueNotFound) {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		case http.MethodDelete:
			if err := relay.Delete(r.Context(), mailboxHex, key); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// OpaqueHTTPTransport implements OpaqueTransport against a data-blind HTTP relay.
type OpaqueHTTPTransport struct {
	BaseURL string
	Client  *http.Client
}

// NewOpaqueHTTPTransport constructs an HTTP client adapter for an opaque relay.
func NewOpaqueHTTPTransport(baseURL string, client *http.Client) (*OpaqueHTTPTransport, error) {
	norm, err := validateHTTPURL(baseURL)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = NewPersistentHTTPClient(0)
	}
	return &OpaqueHTTPTransport{BaseURL: norm, Client: client}, nil
}

func (c *OpaqueHTTPTransport) Put(ctx context.Context, mailboxHex, key string, wireFrame []byte) error {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return err
	}
	if len(wireFrame) > OpaqueMaxWireFrameBytes {
		return ErrOpaqueFrameTooLarge
	}
	u := fmt.Sprintf("%s/v1/mailbox/%s/objects/%s", c.BaseURL, mailboxHex, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(wireFrame))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("opaque relay PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *OpaqueHTTPTransport) Get(ctx context.Context, mailboxHex, key string) ([]byte, error) {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/v1/mailbox/%s/objects/%s", c.BaseURL, mailboxHex, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrOpaqueNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("opaque relay GET HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, OpaqueMaxWireFrameBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > OpaqueMaxWireFrameBytes {
		return nil, ErrOpaqueFrameTooLarge
	}
	return raw, nil
}

func (c *OpaqueHTTPTransport) List(ctx context.Context, mailboxHex string) ([]string, error) {
	if err := validateRelayPathParams(mailboxHex, ""); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/v1/mailbox/%s/objects", c.BaseURL, mailboxHex)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("opaque relay LIST HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var doc struct {
		Keys []string `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxHTTPBodyBytes)).Decode(&doc); err != nil {
		return nil, err
	}
	sort.Strings(doc.Keys)
	return doc.Keys, nil
}

func (c *OpaqueHTTPTransport) Delete(ctx context.Context, mailboxHex, key string) error {
	if err := validateRelayPathParams(mailboxHex, key); err != nil {
		return err
	}
	u := fmt.Sprintf("%s/v1/mailbox/%s/objects/%s", c.BaseURL, mailboxHex, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("opaque relay DELETE HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// PushOpaqueStream uploads all frames of a sealed stream to transport under
// opaque chunk keys "<objectHex>-<08d-chunkIndex>".
func PushOpaqueStream(ctx context.Context, tr OpaqueTransport, frames []OpaqueFrame) ([]string, error) {
	if len(frames) == 0 {
		return nil, fmt.Errorf("%w: no frames to push", ErrOpaqueStreamBroken)
	}
	keys := make([]string, 0, len(frames))
	for _, f := range frames {
		raw, err := f.MarshalBinary()
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s-%08d", f.Header.ObjectHex(), f.Header.ChunkIndex)
		if err := tr.Put(ctx, f.Header.MailboxHex(), key, raw); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// PullOpaqueStream fetches and parses all frames for keys from transport.
func PullOpaqueStream(ctx context.Context, tr OpaqueTransport, mailboxHex string, keys []string) ([]OpaqueFrame, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no keys to pull", ErrOpaqueStreamBroken)
	}
	sortedKeys := append([]string(nil), keys...)
	sort.Strings(sortedKeys)
	frames := make([]OpaqueFrame, 0, len(sortedKeys))
	for _, k := range sortedKeys {
		raw, err := tr.Get(ctx, mailboxHex, k)
		if err != nil {
			return nil, err
		}
		f, err := UnmarshalOpaqueFrame(raw)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
	}
	return frames, nil
}
