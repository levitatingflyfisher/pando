package willow

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

const (
	E2EEProtocolVersion = 1
	e2eeKeySize         = 32
	e2eeNonceSize       = 12
)

var (
	ErrE2EEUnauthorizedEpoch = errors.New("keyhive e2ee: device does not hold key for epoch")
	ErrE2EEDecryptFailed     = errors.New("keyhive e2ee: authenticated decryption failed")
	ErrE2EEInvalidTransition = errors.New("keyhive e2ee: invalid epoch transition")
	ErrE2EEInvalidBundle     = errors.New("keyhive e2ee: invalid device bundle")
	ErrE2EERevokedDevice     = errors.New("keyhive e2ee: device is revoked")
)

// HKDFExtract implements RFC 5869 HKDF-Extract using HMAC-SHA256 (pure Go stdlib).
func HKDFExtract(salt, ikm []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

// HKDFExpand implements RFC 5869 HKDF-Expand using HMAC-SHA256 (pure Go stdlib).
func HKDFExpand(prk, info []byte, length int) ([]byte, error) {
	if length <= 0 || length > 255*sha256.Size {
		return nil, fmt.Errorf("hkdf: invalid output length %d", length)
	}
	n := (length + sha256.Size - 1) / sha256.Size
	out := make([]byte, 0, n*sha256.Size)
	var prev []byte
	for i := 1; i <= n; i++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{byte(i)})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length], nil
}

// HKDFDerive32 performs RFC 5869 Extract-then-Expand to derive a 32-byte key.
func HKDFDerive32(ikm, salt, info []byte) ([]byte, error) {
	prk := HKDFExtract(salt, ikm)
	return HKDFExpand(prk, info, e2eeKeySize)
}

func randomBytes(n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func aesGCMSeal(key, nonce, plaintext, aad []byte) ([]byte, error) {
	if len(key) != e2eeKeySize {
		return nil, errors.New("aes-256-gcm: key must be 32 bytes")
	}
	if len(nonce) != e2eeNonceSize {
		return nil, errors.New("aes-256-gcm: nonce must be 12 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Seal(nil, nonce, plaintext, aad), nil
}

func aesGCMOpen(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	if len(key) != e2eeKeySize {
		return nil, fmt.Errorf("%w: key must be 32 bytes", ErrE2EEDecryptFailed)
	}
	if len(nonce) != e2eeNonceSize {
		return nil, fmt.Errorf("%w: nonce must be 12 bytes", ErrE2EEDecryptFailed)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrE2EEDecryptFailed, err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrE2EEDecryptFailed, err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrE2EEDecryptFailed, err)
	}
	return plain, nil
}

// DeviceBundle is the public, self-authenticated identity of one device
// combining its Ed25519 signing key and X25519 key-agreement public key.
type DeviceBundle struct {
	BoxPubHex   string `json:"box_pub_hex"`
	DeviceID    string `json:"device_id"`
	Label       string `json:"label,omitempty"`
	SelfSigHex  string `json:"self_sig_hex"`
	SignPubHex  string `json:"sign_pub_hex"`
}

func bundleSignBytes(deviceID, signPubHex, boxPubHex, label string) []byte {
	var buf bytes.Buffer
	buf.WriteString("pando-keyhive/v1/device-bundle")
	writeLenPrefixed(&buf, deviceID)
	writeLenPrefixed(&buf, signPubHex)
	writeLenPrefixed(&buf, boxPubHex)
	writeLenPrefixed(&buf, label)
	return buf.Bytes()
}

// Verify checks that DeviceBundle's Ed25519 key matches DeviceID, its X25519 key
// is valid, and its self-signature binds both keys together.
func (b DeviceBundle) Verify() error {
	if b.DeviceID == "" || b.DeviceID != b.SignPubHex {
		return fmt.Errorf("%w: device_id must equal sign_pub_hex", ErrE2EEInvalidBundle)
	}
	if _, err := DecodeEd25519PublicKeyHex(b.SignPubHex); err != nil {
		return fmt.Errorf("%w: %v", ErrE2EEInvalidBundle, err)
	}
	rawBox, err := hex.DecodeString(b.BoxPubHex)
	if err != nil || len(rawBox) != 32 {
		return fmt.Errorf("%w: invalid x25519 public key", ErrE2EEInvalidBundle)
	}
	if _, err := ecdh.X25519().NewPublicKey(rawBox); err != nil {
		return fmt.Errorf("%w: invalid x25519 curve key: %v", ErrE2EEInvalidBundle, err)
	}
	msg := bundleSignBytes(b.DeviceID, b.SignPubHex, b.BoxPubHex, b.Label)
	if err := verifyStrictEd25519(b.SignPubHex, msg, b.SelfSigHex); err != nil {
		return fmt.Errorf("%w: self-signature invalid: %v", ErrE2EEInvalidBundle, err)
	}
	return nil
}

// DeviceIdentity holds a device's private Ed25519 signing key and X25519 key-agreement key.
type DeviceIdentity struct {
	DeviceID string
	Label    string
	SignPub  ed25519.PublicKey
	SignPriv ed25519.PrivateKey
	BoxPub   *ecdh.PublicKey
	BoxPriv  *ecdh.PrivateKey
}

// NewDeviceIdentity generates a fresh Ed25519 + X25519 device identity.
func NewDeviceIdentity(label string) (*DeviceIdentity, error) {
	signPub, signPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	boxPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	deviceID := hex.EncodeToString(signPub)
	return &DeviceIdentity{
		DeviceID: deviceID,
		Label:    label,
		SignPub:  signPub,
		SignPriv: signPriv,
		BoxPub:   boxPriv.PublicKey(),
		BoxPriv:  boxPriv,
	}, nil
}

// Bundle returns the self-signed public DeviceBundle for this device.
func (d *DeviceIdentity) Bundle() DeviceBundle {
	signHex := hex.EncodeToString(d.SignPub)
	boxHex := hex.EncodeToString(d.BoxPub.Bytes())
	msg := bundleSignBytes(d.DeviceID, signHex, boxHex, d.Label)
	sig := ed25519.Sign(d.SignPriv, msg)
	return DeviceBundle{
		BoxPubHex:  boxHex,
		DeviceID:   d.DeviceID,
		Label:      d.Label,
		SelfSigHex: hex.EncodeToString(sig),
		SignPubHex: signHex,
	}
}

// WrappedEpochKey holds an epoch secret sealed to one recipient device via
// ephemeral X25519 ECDH + HKDF-SHA256 + AES-256-GCM.
type WrappedEpochKey struct {
	CiphertextB64 string `json:"ciphertext_b64"`
	EphemeralHex  string `json:"ephemeral_hex"`
	NonceB64      string `json:"nonce_b64"`
	RecipientID   string `json:"recipient_id"`
}

func wrapEpochSecret(roomID string, epoch uint64, recipient DeviceBundle, epochSecret []byte) (WrappedEpochKey, error) {
	if err := recipient.Verify(); err != nil {
		return WrappedEpochKey{}, err
	}
	rawRecipBox, err := hex.DecodeString(recipient.BoxPubHex)
	if err != nil {
		return WrappedEpochKey{}, err
	}
	recipPub, err := ecdh.X25519().NewPublicKey(rawRecipBox)
	if err != nil {
		return WrappedEpochKey{}, err
	}
	ephPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return WrappedEpochKey{}, err
	}
	shared, err := ephPriv.ECDH(recipPub)
	if err != nil {
		return WrappedEpochKey{}, err
	}
	ephPubHex := hex.EncodeToString(ephPriv.PublicKey().Bytes())
	info := fmt.Sprintf("pando-keyhive/v1/wrap|%s|%d|%s|%s", roomID, epoch, recipient.DeviceID, ephPubHex)
	wrapKey, err := HKDFDerive32(shared, []byte("pando-keyhive-wrap-v1"), []byte(info))
	if err != nil {
		return WrappedEpochKey{}, err
	}
	nonce, err := randomBytes(e2eeNonceSize)
	if err != nil {
		return WrappedEpochKey{}, err
	}
	ct, err := aesGCMSeal(wrapKey, nonce, epochSecret, []byte(info))
	if err != nil {
		return WrappedEpochKey{}, err
	}
	return WrappedEpochKey{
		CiphertextB64: base64.StdEncoding.EncodeToString(ct),
		EphemeralHex:  ephPubHex,
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		RecipientID:   recipient.DeviceID,
	}, nil
}

func unwrapEpochSecret(roomID string, epoch uint64, local *DeviceIdentity, wrapped WrappedEpochKey) ([]byte, error) {
	if wrapped.RecipientID != local.DeviceID {
		return nil, fmt.Errorf("%w: wrapped key is for %q, not %q", ErrE2EEUnauthorizedEpoch, wrapped.RecipientID, local.DeviceID)
	}
	ephRaw, err := hex.DecodeString(wrapped.EphemeralHex)
	if err != nil || len(ephRaw) != 32 {
		return nil, fmt.Errorf("%w: invalid ephemeral key", ErrE2EEDecryptFailed)
	}
	ephPub, err := ecdh.X25519().NewPublicKey(ephRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ephemeral key: %v", ErrE2EEDecryptFailed, err)
	}
	shared, err := local.BoxPriv.ECDH(ephPub)
	if err != nil {
		return nil, fmt.Errorf("%w: ecdh failed: %v", ErrE2EEDecryptFailed, err)
	}
	info := fmt.Sprintf("pando-keyhive/v1/wrap|%s|%d|%s|%s", roomID, epoch, local.DeviceID, wrapped.EphemeralHex)
	wrapKey, err := HKDFDerive32(shared, []byte("pando-keyhive-wrap-v1"), []byte(info))
	if err != nil {
		return nil, err
	}
	nonce, err := base64.StdEncoding.DecodeString(wrapped.NonceB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid wrap nonce", ErrE2EEDecryptFailed)
	}
	ct, err := base64.StdEncoding.DecodeString(wrapped.CiphertextB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid wrap ciphertext", ErrE2EEDecryptFailed)
	}
	secret, err := aesGCMOpen(wrapKey, nonce, ct, []byte(info))
	if err != nil {
		return nil, err
	}
	if len(secret) != e2eeKeySize {
		return nil, fmt.Errorf("%w: unwrapped secret length %d", ErrE2EEDecryptFailed, len(secret))
	}
	return secret, nil
}

// PredecessorKeyBundle encrypts historical epoch secrets under a newer epoch's
// root secret so newly added authorized members can optionally read causal history
// (Keyhive causal predecessor key distribution) without ever leaking forward keys.
type PredecessorKeyBundle struct {
	CiphertextB64 string `json:"ciphertext_b64"`
	NonceB64      string `json:"nonce_b64"`
}

func sealPredecessorKeys(roomID string, epoch uint64, epochSecret []byte, history map[uint64][]byte) (*PredecessorKeyBundle, error) {
	if len(history) == 0 {
		return nil, nil
	}
	hexMap := make(map[string]string, len(history))
	for ep, sec := range history {
		if ep >= epoch {
			continue
		}
		hexMap[strconv.FormatUint(ep, 10)] = hex.EncodeToString(sec)
	}
	if len(hexMap) == 0 {
		return nil, nil
	}
	canon, err := CanonicalJSON(hexMap)
	if err != nil {
		return nil, err
	}
	aad := []byte(fmt.Sprintf("pando-keyhive/v1/predecessors|%s|%d", roomID, epoch))
	predKey, err := HKDFDerive32(epochSecret, []byte("pando-keyhive-pred-v1"), aad)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(e2eeNonceSize)
	if err != nil {
		return nil, err
	}
	ct, err := aesGCMSeal(predKey, nonce, []byte(canon), aad)
	if err != nil {
		return nil, err
	}
	return &PredecessorKeyBundle{
		CiphertextB64: base64.StdEncoding.EncodeToString(ct),
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
	}, nil
}

func openPredecessorKeys(roomID string, epoch uint64, epochSecret []byte, bundle *PredecessorKeyBundle) (map[uint64][]byte, error) {
	if bundle == nil {
		return nil, nil
	}
	aad := []byte(fmt.Sprintf("pando-keyhive/v1/predecessors|%s|%d", roomID, epoch))
	predKey, err := HKDFDerive32(epochSecret, []byte("pando-keyhive-pred-v1"), aad)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.StdEncoding.DecodeString(bundle.NonceB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid predecessor nonce", ErrE2EEDecryptFailed)
	}
	ct, err := base64.StdEncoding.DecodeString(bundle.CiphertextB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid predecessor ciphertext", ErrE2EEDecryptFailed)
	}
	plain, err := aesGCMOpen(predKey, nonce, ct, aad)
	if err != nil {
		return nil, err
	}
	var hexMap map[string]string
	if err := json.Unmarshal(plain, &hexMap); err != nil {
		return nil, fmt.Errorf("%w: decode predecessor keys: %v", ErrE2EEDecryptFailed, err)
	}
	out := make(map[uint64][]byte, len(hexMap))
	for k, v := range hexMap {
		ep, err := strconv.ParseUint(k, 10, 64)
		if err != nil || ep == 0 || ep >= epoch {
			return nil, fmt.Errorf("%w: invalid predecessor epoch %q", ErrE2EEInvalidTransition, k)
		}
		sec, err := hex.DecodeString(v)
		if err != nil || len(sec) != e2eeKeySize {
			return nil, fmt.Errorf("%w: invalid predecessor secret for epoch %d", ErrE2EEInvalidTransition, ep)
		}
		out[ep] = sec
	}
	return out, nil
}

// EpochTransitionKind describes a signed causal membership or rekey operation.
type EpochTransitionKind string

const (
	TransitionGenesis EpochTransitionKind = "genesis"
	TransitionAdd     EpochTransitionKind = "add"
	TransitionRevoke  EpochTransitionKind = "revoke"
	TransitionRekey   EpochTransitionKind = "rekey"
)

// EpochTransition is one signed, hash-chained Keyhive membership/rekey event.
type EpochTransition struct {
	ActorDeviceID     string                `json:"actor_device_id"`
	AddedMember       *DeviceBundle         `json:"added_member,omitempty"`
	Epoch             uint64                `json:"epoch"`
	Kind              EpochTransitionKind   `json:"kind"`
	PredecessorKeys   *PredecessorKeyBundle `json:"predecessor_keys,omitempty"`
	PrevHash          string                `json:"prev_hash"`
	RevokedDeviceID   string                `json:"revoked_device_id,omitempty"`
	RoomID            string                `json:"room_id"`
	Signature         string                `json:"signature"`
	WrappedKeys       []WrappedEpochKey     `json:"wrapped_keys"`
}

func (t *EpochTransition) canonicalBodyBytes() ([]byte, error) {
	sortedWrapped := append([]WrappedEpochKey(nil), t.WrappedKeys...)
	sort.Slice(sortedWrapped, func(i, j int) bool {
		return sortedWrapped[i].RecipientID < sortedWrapped[j].RecipientID
	})
	doc := map[string]any{
		"actor_device_id":   t.ActorDeviceID,
		"epoch":             t.Epoch,
		"kind":              string(t.Kind),
		"prev_hash":         t.PrevHash,
		"revoked_device_id": t.RevokedDeviceID,
		"room_id":           t.RoomID,
		"wrapped_keys":      sortedWrapped,
	}
	if t.AddedMember != nil {
		doc["added_member"] = t.AddedMember
	}
	if t.PredecessorKeys != nil {
		doc["predecessor_keys"] = t.PredecessorKeys
	}
	canon, err := CanonicalJSON(doc)
	if err != nil {
		return nil, err
	}
	return []byte("pando-keyhive/v1/transition|" + canon), nil
}

// Hash returns the deterministic 64-hex SHA-256 hash of a signed EpochTransition.
func (t *EpochTransition) Hash() (string, error) {
	body, err := t.canonicalBodyBytes()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(body)
	h.Write([]byte("|"))
	h.Write([]byte(t.Signature))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CausalKeyGroup manages Keyhive-style epoch-ratcheted AES-256-GCM + HKDF-SHA256
// causal encryption for a Willow room on one device.
type CausalKeyGroup struct {
	RoomID       string
	LocalDevice  *DeviceIdentity
	Epoch        uint64
	LastHash     string
	Members      map[string]DeviceBundle
	Revoked      map[string]uint64
	epochSecrets map[uint64][]byte
	History      []*EpochTransition
}

// NewCausalKeyGroup initializes a new Keyhive causal encryption group at Epoch 1
// with creator as the initial member.
func NewCausalKeyGroup(roomID string, creator *DeviceIdentity) (*CausalKeyGroup, error) {
	if _, err := ValidateRoomName(roomID); err != nil {
		return nil, err
	}
	if creator == nil {
		return nil, fmt.Errorf("%w: creator identity required", ErrE2EEInvalidTransition)
	}
	bundle := creator.Bundle()
	if err := bundle.Verify(); err != nil {
		return nil, err
	}
	secret1, err := randomBytes(e2eeKeySize)
	if err != nil {
		return nil, err
	}
	wrapped, err := wrapEpochSecret(roomID, 1, bundle, secret1)
	if err != nil {
		return nil, err
	}
	tr := &EpochTransition{
		ActorDeviceID: creator.DeviceID,
		AddedMember:   &bundle,
		Epoch:         1,
		Kind:          TransitionGenesis,
		PrevHash:      strings.Repeat("0", 64),
		RoomID:        roomID,
		WrappedKeys:   []WrappedEpochKey{wrapped},
	}
	signBytes, err := tr.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	tr.Signature = hex.EncodeToString(ed25519.Sign(creator.SignPriv, signBytes))
	h, err := tr.Hash()
	if err != nil {
		return nil, err
	}

	return &CausalKeyGroup{
		RoomID:       roomID,
		LocalDevice:  creator,
		Epoch:        1,
		LastHash:     h,
		Members:      map[string]DeviceBundle{creator.DeviceID: bundle},
		Revoked:      make(map[string]uint64),
		epochSecrets: map[uint64][]byte{1: secret1},
		History:      []*EpochTransition{tr},
	}, nil
}

// JoinCausalKeyGroup replays a signed EpochTransition chain on localDevice,
// verifying every signature and hash link and unwrapping every authorized epoch key.
func JoinCausalKeyGroup(roomID string, localDevice *DeviceIdentity, history []*EpochTransition) (*CausalKeyGroup, error) {
	if _, err := ValidateRoomName(roomID); err != nil {
		return nil, err
	}
	if localDevice == nil || len(history) == 0 {
		return nil, fmt.Errorf("%w: local device and non-empty history required", ErrE2EEInvalidTransition)
	}
	genesis := history[0]
	if genesis.RoomID != roomID || genesis.Kind != TransitionGenesis || genesis.Epoch != 1 {
		return nil, fmt.Errorf("%w: invalid genesis transition", ErrE2EEInvalidTransition)
	}
	if genesis.PrevHash != strings.Repeat("0", 64) {
		return nil, fmt.Errorf("%w: genesis prev_hash must be 64 zeroes", ErrE2EEInvalidTransition)
	}
	if genesis.AddedMember == nil || genesis.AddedMember.DeviceID != genesis.ActorDeviceID {
		return nil, fmt.Errorf("%w: genesis added_member must match actor", ErrE2EEInvalidTransition)
	}
	if err := genesis.AddedMember.Verify(); err != nil {
		return nil, err
	}
	signBytes, err := genesis.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	if err := verifyStrictEd25519(genesis.ActorDeviceID, signBytes, genesis.Signature); err != nil {
		return nil, fmt.Errorf("%w: genesis signature invalid: %v", ErrE2EEInvalidTransition, err)
	}
	genHash, err := genesis.Hash()
	if err != nil {
		return nil, err
	}

	g := &CausalKeyGroup{
		RoomID:       roomID,
		LocalDevice:  localDevice,
		Epoch:        1,
		LastHash:     genHash,
		Members:      map[string]DeviceBundle{genesis.AddedMember.DeviceID: *genesis.AddedMember},
		Revoked:      make(map[string]uint64),
		epochSecrets: make(map[uint64][]byte),
		History:      []*EpochTransition{genesis},
	}
	g.tryUnwrapTransition(genesis)

	for _, tr := range history[1:] {
		if err := g.ApplyTransition(tr); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (g *CausalKeyGroup) tryUnwrapTransition(tr *EpochTransition) {
	if g.LocalDevice == nil {
		return
	}
	for _, wk := range tr.WrappedKeys {
		if wk.RecipientID != g.LocalDevice.DeviceID {
			continue
		}
		sec, err := unwrapEpochSecret(g.RoomID, tr.Epoch, g.LocalDevice, wk)
		if err != nil {
			return
		}
		g.epochSecrets[tr.Epoch] = sec
		if tr.PredecessorKeys != nil {
			if preds, perr := openPredecessorKeys(g.RoomID, tr.Epoch, sec, tr.PredecessorKeys); perr == nil {
				for ep, psec := range preds {
					if _, exists := g.epochSecrets[ep]; !exists {
						g.epochSecrets[ep] = psec
					}
				}
			}
		}
		return
	}
}

func (g *CausalKeyGroup) deriveNextEpochSecret(nextEpoch uint64, reason string, mixPrev bool) ([]byte, error) {
	fresh, err := randomBytes(e2eeKeySize)
	if err != nil {
		return nil, err
	}
	var ikm []byte
	if mixPrev {
		prev, ok := g.epochSecrets[g.Epoch]
		if !ok {
			return nil, fmt.Errorf("%w: local device lacks current epoch %d secret", ErrE2EEUnauthorizedEpoch, g.Epoch)
		}
		ikm = make([]byte, 0, len(prev)+len(fresh))
		ikm = append(ikm, prev...)
		ikm = append(ikm, fresh...)
	} else {
		// On revocation / PCS rekey, derive strictly from fresh CSPRNG entropy so
		// possession of any prior epoch secret provides zero advantage.
		ikm = fresh
	}
	info := fmt.Sprintf("pando-keyhive/v1/epoch|%s|%d|%s|%s", g.RoomID, nextEpoch, g.LastHash, reason)
	return HKDFDerive32(ikm, []byte(g.LastHash), []byte(info))
}

func (g *CausalKeyGroup) wrapForMembers(epoch uint64, members map[string]DeviceBundle, secret []byte) ([]WrappedEpochKey, error) {
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	wrapped := make([]WrappedEpochKey, 0, len(ids))
	for _, id := range ids {
		wk, err := wrapEpochSecret(g.RoomID, epoch, members[id], secret)
		if err != nil {
			return nil, err
		}
		wrapped = append(wrapped, wk)
	}
	return wrapped, nil
}

// AddMember admits a verified device into the group, ratchets to Epoch+1, and
// optionally grants encrypted access to historical epoch secrets.
func (g *CausalKeyGroup) AddMember(member DeviceBundle, grantHistory bool) (*EpochTransition, error) {
	if g.LocalDevice == nil {
		return nil, fmt.Errorf("%w: local device required", ErrE2EEInvalidTransition)
	}
	if _, active := g.Members[g.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: actor %q is not an active member", ErrE2EERevokedDevice, g.LocalDevice.DeviceID)
	}
	if err := member.Verify(); err != nil {
		return nil, err
	}
	if _, exists := g.Members[member.DeviceID]; exists {
		return nil, fmt.Errorf("%w: device %q is already a member", ErrE2EEInvalidTransition, member.DeviceID)
	}
	if _, revoked := g.Revoked[member.DeviceID]; revoked {
		return nil, fmt.Errorf("%w: revoked device %q must rotate keys before re-admission", ErrE2EERevokedDevice, member.DeviceID)
	}

	nextEpoch := g.Epoch + 1
	nextSecret, err := g.deriveNextEpochSecret(nextEpoch, "add:"+member.DeviceID, true)
	if err != nil {
		return nil, err
	}

	nextMembers := make(map[string]DeviceBundle, len(g.Members)+1)
	for k, v := range g.Members {
		nextMembers[k] = v
	}
	nextMembers[member.DeviceID] = member

	wrapped, err := g.wrapForMembers(nextEpoch, nextMembers, nextSecret)
	if err != nil {
		return nil, err
	}
	var predBundle *PredecessorKeyBundle
	if grantHistory {
		predBundle, err = sealPredecessorKeys(g.RoomID, nextEpoch, nextSecret, g.epochSecrets)
		if err != nil {
			return nil, err
		}
	}

	memberCopy := member
	tr := &EpochTransition{
		ActorDeviceID:   g.LocalDevice.DeviceID,
		AddedMember:     &memberCopy,
		Epoch:           nextEpoch,
		Kind:            TransitionAdd,
		PredecessorKeys: predBundle,
		PrevHash:        g.LastHash,
		RoomID:          g.RoomID,
		WrappedKeys:     wrapped,
	}
	signBytes, err := tr.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	tr.Signature = hex.EncodeToString(ed25519.Sign(g.LocalDevice.SignPriv, signBytes))

	if err := g.ApplyTransition(tr); err != nil {
		return nil, err
	}
	return tr, nil
}

// RevokeMember removes targetDeviceID from the group and immediately rekeys to
// Epoch+1 using fresh CSPRNG entropy inaccessible to the revoked device.
func (g *CausalKeyGroup) RevokeMember(targetDeviceID string) (*EpochTransition, error) {
	if g.LocalDevice == nil {
		return nil, fmt.Errorf("%w: local device required", ErrE2EEInvalidTransition)
	}
	if _, active := g.Members[g.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: actor %q is not an active member", ErrE2EERevokedDevice, g.LocalDevice.DeviceID)
	}
	if _, targetActive := g.Members[targetDeviceID]; !targetActive {
		return nil, fmt.Errorf("%w: target %q is not an active member", ErrE2EEInvalidTransition, targetDeviceID)
	}
	if len(g.Members) <= 1 {
		return nil, fmt.Errorf("%w: cannot revoke the sole remaining member", ErrE2EEInvalidTransition)
	}

	nextEpoch := g.Epoch + 1
	// Fresh independent entropy: revoked device holding epoch <= g.Epoch cannot derive nextSecret.
	nextSecret, err := g.deriveNextEpochSecret(nextEpoch, "revoke:"+targetDeviceID, false)
	if err != nil {
		return nil, err
	}

	nextMembers := make(map[string]DeviceBundle, len(g.Members)-1)
	for k, v := range g.Members {
		if k == targetDeviceID {
			continue
		}
		nextMembers[k] = v
	}

	wrapped, err := g.wrapForMembers(nextEpoch, nextMembers, nextSecret)
	if err != nil {
		return nil, err
	}

	tr := &EpochTransition{
		ActorDeviceID:   g.LocalDevice.DeviceID,
		Epoch:           nextEpoch,
		Kind:            TransitionRevoke,
		PrevHash:        g.LastHash,
		RevokedDeviceID: targetDeviceID,
		RoomID:          g.RoomID,
		WrappedKeys:     wrapped,
	}
	signBytes, err := tr.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	tr.Signature = hex.EncodeToString(ed25519.Sign(g.LocalDevice.SignPriv, signBytes))

	if err := g.ApplyTransition(tr); err != nil {
		return nil, err
	}
	return tr, nil
}

// Rekey performs an explicit post-compromise epoch rotation for all active members
// using fresh CSPRNG entropy.
func (g *CausalKeyGroup) Rekey() (*EpochTransition, error) {
	if g.LocalDevice == nil {
		return nil, fmt.Errorf("%w: local device required", ErrE2EEInvalidTransition)
	}
	if _, active := g.Members[g.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: actor %q is not an active member", ErrE2EERevokedDevice, g.LocalDevice.DeviceID)
	}

	nextEpoch := g.Epoch + 1
	nextSecret, err := g.deriveNextEpochSecret(nextEpoch, "rekey", false)
	if err != nil {
		return nil, err
	}
	wrapped, err := g.wrapForMembers(nextEpoch, g.Members, nextSecret)
	if err != nil {
		return nil, err
	}

	tr := &EpochTransition{
		ActorDeviceID: g.LocalDevice.DeviceID,
		Epoch:         nextEpoch,
		Kind:          TransitionRekey,
		PrevHash:      g.LastHash,
		RoomID:        g.RoomID,
		WrappedKeys:   wrapped,
	}
	signBytes, err := tr.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	tr.Signature = hex.EncodeToString(ed25519.Sign(g.LocalDevice.SignPriv, signBytes))

	if err := g.ApplyTransition(tr); err != nil {
		return nil, err
	}
	return tr, nil
}

// ApplyTransition verifies and applies the next signed EpochTransition in causal order.
func (g *CausalKeyGroup) ApplyTransition(tr *EpochTransition) error {
	if tr == nil {
		return fmt.Errorf("%w: nil transition", ErrE2EEInvalidTransition)
	}
	if tr.RoomID != g.RoomID {
		return fmt.Errorf("%w: room mismatch %q != %q", ErrE2EEInvalidTransition, tr.RoomID, g.RoomID)
	}
	if tr.Epoch != g.Epoch+1 {
		return fmt.Errorf("%w: expected epoch %d, got %d", ErrE2EEInvalidTransition, g.Epoch+1, tr.Epoch)
	}
	if tr.PrevHash != g.LastHash {
		return fmt.Errorf("%w: prev_hash mismatch", ErrE2EEInvalidTransition)
	}
	if _, active := g.Members[tr.ActorDeviceID]; !active {
		return fmt.Errorf("%w: actor %q is not an active member at epoch %d", ErrE2EEInvalidTransition, tr.ActorDeviceID, g.Epoch)
	}
	signBytes, err := tr.canonicalBodyBytes()
	if err != nil {
		return err
	}
	if err := verifyStrictEd25519(tr.ActorDeviceID, signBytes, tr.Signature); err != nil {
		return fmt.Errorf("%w: transition signature invalid: %v", ErrE2EEInvalidTransition, err)
	}

	switch tr.Kind {
	case TransitionAdd:
		if tr.AddedMember == nil {
			return fmt.Errorf("%w: add transition missing added_member", ErrE2EEInvalidTransition)
		}
		if err := tr.AddedMember.Verify(); err != nil {
			return err
		}
		if _, exists := g.Members[tr.AddedMember.DeviceID]; exists {
			return fmt.Errorf("%w: member %q already active", ErrE2EEInvalidTransition, tr.AddedMember.DeviceID)
		}
		if _, rev := g.Revoked[tr.AddedMember.DeviceID]; rev {
			return fmt.Errorf("%w: member %q was revoked", ErrE2EERevokedDevice, tr.AddedMember.DeviceID)
		}
		g.Members[tr.AddedMember.DeviceID] = *tr.AddedMember
	case TransitionRevoke:
		if tr.RevokedDeviceID == "" {
			return fmt.Errorf("%w: revoke transition missing revoked_device_id", ErrE2EEInvalidTransition)
		}
		if _, exists := g.Members[tr.RevokedDeviceID]; !exists {
			return fmt.Errorf("%w: revoked target %q not active", ErrE2EEInvalidTransition, tr.RevokedDeviceID)
		}
		// Ensure the revoked device was NOT wrapped a key in this transition.
		for _, wk := range tr.WrappedKeys {
			if wk.RecipientID == tr.RevokedDeviceID {
				return fmt.Errorf("%w: revoke transition must not wrap key for revoked device", ErrE2EEInvalidTransition)
			}
		}
		delete(g.Members, tr.RevokedDeviceID)
		g.Revoked[tr.RevokedDeviceID] = tr.Epoch
	case TransitionRekey:
		// No membership change; fresh epoch rotation.
	default:
		return fmt.Errorf("%w: unsupported transition kind %q", ErrE2EEInvalidTransition, tr.Kind)
	}

	trHash, err := tr.Hash()
	if err != nil {
		return err
	}
	g.Epoch = tr.Epoch
	g.LastHash = trHash
	g.History = append(g.History, tr)
	g.tryUnwrapTransition(tr)
	return nil
}

// EpochSecret returns a copy of the 32-byte root secret for epoch if this device holds it.
func (g *CausalKeyGroup) EpochSecret(epoch uint64) ([]byte, error) {
	sec, ok := g.epochSecrets[epoch]
	if !ok {
		return nil, fmt.Errorf("%w: epoch %d", ErrE2EEUnauthorizedEpoch, epoch)
	}
	out := make([]byte, len(sec))
	copy(out, sec)
	return out, nil
}

// OpaqueRoomTag derives a 32-byte keyed opaque channel/mailbox identifier for
// (roomID, epoch) so untrusted relays cannot observe plaintext room names.
func (g *CausalKeyGroup) OpaqueRoomTag(epoch uint64) ([32]byte, error) {
	sec, err := g.EpochSecret(epoch)
	if err != nil {
		return [32]byte{}, err
	}
	return ComputeOpaqueRoomTag(sec, g.RoomID, epoch), nil
}

// ComputeOpaqueRoomTag computes HMAC-SHA256(epochSecret, "willow-mailbox-v1|<roomID>|<epoch>").
func ComputeOpaqueRoomTag(epochSecret []byte, roomID string, epoch uint64) [32]byte {
	mac := hmac.New(sha256.New, epochSecret)
	mac.Write([]byte("willow-mailbox-v1|"))
	mac.Write([]byte(roomID))
	mac.Write([]byte("|"))
	var eb [8]byte
	binary.BigEndian.PutUint64(eb[:], epoch)
	mac.Write(eb[:])
	var tag [32]byte
	copy(tag[:], mac.Sum(nil))
	return tag
}

// CausalParentsDigest returns the deterministic 64-hex SHA-256 over sorted unique parent IDs.
func CausalParentsDigest(parents []string) string {
	clean := dedupSortStrings(parents)
	canon, _ := CanonicalJSON(clean)
	return SHA256Hex(canon)
}

// DeriveCausalKey derives a unique 32-byte AES-256-GCM key bound to
// (epochSecret, roomID, epoch, causalParents, objectID).
func DeriveCausalKey(epochSecret []byte, roomID string, epoch uint64, parentsDigestHex, objectID string) ([]byte, error) {
	salt, err := hex.DecodeString(parentsDigestHex)
	if err != nil || len(salt) != sha256.Size {
		return nil, errors.New("keyhive e2ee: parents_digest must be 64-char hex")
	}
	info := fmt.Sprintf("pando-keyhive/v1/causal-key|%s|%d|%s", roomID, epoch, objectID)
	return HKDFDerive32(epochSecret, salt, []byte(info))
}

// EncryptedWillowObject is an end-to-end encrypted Willow event or blob envelope
// carrying zero plaintext room name, author, summary, or payload metadata.
type EncryptedWillowObject struct {
	CiphertextB64 string `json:"ciphertext_b64"`
	Epoch         uint64 `json:"epoch"`
	NonceB64      string `json:"nonce_b64"`
	ObjectID      string `json:"object_id"`
	OpaqueRoomHex string `json:"opaque_room_hex"`
	ParentsDigest string `json:"parents_digest"`
	Version       int    `json:"version"`
}

func e2eeObjectAAD(version int, opaqueRoomHex string, epoch uint64, objectID, parentsDigest, kind string) []byte {
	return []byte(fmt.Sprintf("pando-keyhive/v%d/aead|%s|%s|%d|%s|%s", version, kind, opaqueRoomHex, epoch, objectID, parentsDigest))
}

// EncryptRoomEvent seals a Willow RoomEvent end-to-end under the group's current
// epoch secret and the event's causal parent digest.
func (g *CausalKeyGroup) EncryptRoomEvent(ev RoomEvent) (*EncryptedWillowObject, error) {
	if ev.RoomID != g.RoomID {
		return nil, roomErrCoded("room_mismatch", "", "event room_id %q != group %q", ev.RoomID, g.RoomID)
	}
	if _, active := g.Members[g.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: revoked device cannot encrypt for epoch %d", ErrE2EERevokedDevice, g.Epoch)
	}
	sec, err := g.EpochSecret(g.Epoch)
	if err != nil {
		return nil, err
	}
	roomTag := ComputeOpaqueRoomTag(sec, g.RoomID, g.Epoch)
	roomTagHex := hex.EncodeToString(roomTag[:])
	parentsDigest := CausalParentsDigest(ev.Parents)

	// Derive an opaque object ID from the event ID so the relay cannot correlate plaintext IDs if undesired,
	// while still giving deterministic key derivation.
	objMAC := hmac.New(sha256.New, sec)
	objMAC.Write([]byte("pando-keyhive/v1/event-id|"))
	objMAC.Write([]byte(ev.EventID))
	objectID := hex.EncodeToString(objMAC.Sum(nil))[:24]

	key, err := DeriveCausalKey(sec, g.RoomID, g.Epoch, parentsDigest, objectID)
	if err != nil {
		return nil, err
	}
	canon, err := CanonicalJSON(ev.ToMap())
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(e2eeNonceSize)
	if err != nil {
		return nil, err
	}
	aad := e2eeObjectAAD(E2EEProtocolVersion, roomTagHex, g.Epoch, objectID, parentsDigest, "event")
	ct, err := aesGCMSeal(key, nonce, []byte(canon), aad)
	if err != nil {
		return nil, err
	}
	return &EncryptedWillowObject{
		CiphertextB64: base64.StdEncoding.EncodeToString(ct),
		Epoch:         g.Epoch,
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		ObjectID:      objectID,
		OpaqueRoomHex: roomTagHex,
		ParentsDigest: parentsDigest,
		Version:       E2EEProtocolVersion,
	}, nil
}

// DecryptRoomEvent decrypts and BFT hash-verifies an EncryptedWillowObject.
// Fails closed if this device lacks the key for enc.Epoch (e.g., after revocation)
// or if any header/ciphertext/tag byte was tampered with.
func (g *CausalKeyGroup) DecryptRoomEvent(enc *EncryptedWillowObject) (RoomEvent, error) {
	if enc == nil {
		return RoomEvent{}, fmt.Errorf("%w: nil envelope", ErrE2EEDecryptFailed)
	}
	if enc.Version != E2EEProtocolVersion {
		return RoomEvent{}, fmt.Errorf("%w: unsupported version %d", ErrE2EEDecryptFailed, enc.Version)
	}
	sec, err := g.EpochSecret(enc.Epoch)
	if err != nil {
		return RoomEvent{}, err
	}
	wantTag := ComputeOpaqueRoomTag(sec, g.RoomID, enc.Epoch)
	if enc.OpaqueRoomHex != hex.EncodeToString(wantTag[:]) {
		return RoomEvent{}, fmt.Errorf("%w: opaque room tag mismatch", ErrE2EEDecryptFailed)
	}
	key, err := DeriveCausalKey(sec, g.RoomID, enc.Epoch, enc.ParentsDigest, enc.ObjectID)
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: %v", ErrE2EEDecryptFailed, err)
	}
	nonce, err := base64.StdEncoding.DecodeString(enc.NonceB64)
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: invalid nonce", ErrE2EEDecryptFailed)
	}
	ct, err := base64.StdEncoding.DecodeString(enc.CiphertextB64)
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: invalid ciphertext", ErrE2EEDecryptFailed)
	}
	aad := e2eeObjectAAD(enc.Version, enc.OpaqueRoomHex, enc.Epoch, enc.ObjectID, enc.ParentsDigest, "event")
	plain, err := aesGCMOpen(key, nonce, ct, aad)
	if err != nil {
		return RoomEvent{}, err
	}
	raw, err := decodeJSONUseNumber(plain)
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: decode decrypted event: %v", ErrE2EEDecryptFailed, err)
	}
	ev, err := ParseRoomEvent(raw, g.RoomID, "")
	if err != nil {
		return RoomEvent{}, fmt.Errorf("%w: verify decrypted event: %v", ErrE2EEDecryptFailed, err)
	}
	if CausalParentsDigest(ev.Parents) != enc.ParentsDigest {
		return RoomEvent{}, fmt.Errorf("%w: causal parents digest mismatch", ErrE2EEDecryptFailed)
	}
	return ev, nil
}

// EncryptBlob seals arbitrary Willow blob bytes end-to-end under the current epoch
// and causal parent hashes.
func (g *CausalKeyGroup) EncryptBlob(blobID string, causalParents []string, plaintext []byte) (*EncryptedWillowObject, error) {
	if strings.TrimSpace(blobID) == "" {
		return nil, errors.New("keyhive e2ee: blobID must be non-empty")
	}
	if _, active := g.Members[g.LocalDevice.DeviceID]; !active {
		return nil, fmt.Errorf("%w: revoked device cannot encrypt for epoch %d", ErrE2EERevokedDevice, g.Epoch)
	}
	sec, err := g.EpochSecret(g.Epoch)
	if err != nil {
		return nil, err
	}
	roomTag := ComputeOpaqueRoomTag(sec, g.RoomID, g.Epoch)
	roomTagHex := hex.EncodeToString(roomTag[:])
	parentsDigest := CausalParentsDigest(causalParents)

	key, err := DeriveCausalKey(sec, g.RoomID, g.Epoch, parentsDigest, blobID)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(e2eeNonceSize)
	if err != nil {
		return nil, err
	}
	aad := e2eeObjectAAD(E2EEProtocolVersion, roomTagHex, g.Epoch, blobID, parentsDigest, "blob")
	ct, err := aesGCMSeal(key, nonce, plaintext, aad)
	if err != nil {
		return nil, err
	}
	return &EncryptedWillowObject{
		CiphertextB64: base64.StdEncoding.EncodeToString(ct),
		Epoch:         g.Epoch,
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		ObjectID:      blobID,
		OpaqueRoomHex: roomTagHex,
		ParentsDigest: parentsDigest,
		Version:       E2EEProtocolVersion,
	}, nil
}

// DecryptBlob decrypts an EncryptedWillowObject produced by EncryptBlob.
func (g *CausalKeyGroup) DecryptBlob(enc *EncryptedWillowObject) ([]byte, error) {
	if enc == nil {
		return nil, fmt.Errorf("%w: nil envelope", ErrE2EEDecryptFailed)
	}
	if enc.Version != E2EEProtocolVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrE2EEDecryptFailed, enc.Version)
	}
	sec, err := g.EpochSecret(enc.Epoch)
	if err != nil {
		return nil, err
	}
	wantTag := ComputeOpaqueRoomTag(sec, g.RoomID, enc.Epoch)
	if enc.OpaqueRoomHex != hex.EncodeToString(wantTag[:]) {
		return nil, fmt.Errorf("%w: opaque room tag mismatch", ErrE2EEDecryptFailed)
	}
	key, err := DeriveCausalKey(sec, g.RoomID, enc.Epoch, enc.ParentsDigest, enc.ObjectID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrE2EEDecryptFailed, err)
	}
	nonce, err := base64.StdEncoding.DecodeString(enc.NonceB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid nonce", ErrE2EEDecryptFailed)
	}
	ct, err := base64.StdEncoding.DecodeString(enc.CiphertextB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrE2EEDecryptFailed)
	}
	aad := e2eeObjectAAD(enc.Version, enc.OpaqueRoomHex, enc.Epoch, enc.ObjectID, enc.ParentsDigest, "blob")
	return aesGCMOpen(key, nonce, ct, aad)
}
