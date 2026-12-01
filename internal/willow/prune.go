package willow

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var (
	ErrPruneNamespaceMismatch = errors.New("willow prune: namespace mismatch")
	ErrPruneInvalidEntry      = errors.New("willow prune: invalid entry")
)

// WillowEntry is a single entry in a Willow prefix-pruning namespace store.
// A newer entry at (Subspace, PathPrefix, Timestamp) deterministically prunes
// all strictly older entries in the same subspace whose paths fall under PathPrefix.
type WillowEntry struct {
	Namespace     string              `json:"namespace"`
	Subspace      string              `json:"subspace"`
	Path          string              `json:"path"`
	Timestamp     int64               `json:"timestamp"`
	PayloadLength uint64              `json:"payload_length"`
	PayloadDigest string              `json:"payload_digest"`
	Payload       []byte              `json:"payload,omitempty"`
	Tombstone     bool                `json:"tombstone,omitempty"`
	Auth          *AuthorisationToken `json:"auth,omitempty"`
}

// ComputePayloadDigest returns the lowercase 64-hex SHA-256 digest of payload bytes.
func ComputePayloadDigest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// NewWillowEntry constructs a validated WillowEntry with normalized path and payload digest.
func NewWillowEntry(namespace, subspace, path string, timestamp int64, payload []byte) (WillowEntry, error) {
	if strings.TrimSpace(namespace) == "" {
		return WillowEntry{}, fmt.Errorf("%w: namespace must be non-empty", ErrPruneInvalidEntry)
	}
	if strings.TrimSpace(subspace) == "" || subspace == SubspaceAny {
		return WillowEntry{}, fmt.Errorf("%w: subspace must be a concrete identifier", ErrPruneInvalidEntry)
	}
	normPath, _, err := NormalizeWillowPath(path)
	if err != nil {
		return WillowEntry{}, fmt.Errorf("%w: %v", ErrPruneInvalidEntry, err)
	}
	if timestamp < 0 {
		return WillowEntry{}, fmt.Errorf("%w: timestamp must be >= 0", ErrPruneInvalidEntry)
	}
	pCopy := make([]byte, len(payload))
	copy(pCopy, payload)
	return WillowEntry{
		Namespace:     namespace,
		Subspace:      subspace,
		Path:          normPath,
		Timestamp:     timestamp,
		PayloadLength: uint64(len(pCopy)),
		PayloadDigest: ComputePayloadDigest(pCopy),
		Payload:       pCopy,
		Tombstone:     false,
	}, nil
}

// NewPruneTombstone constructs a deterministic Willow prefix-pruning tombstone at
// (namespace, subspace, pathPrefix, timestamp). Its payload is empty and Tombstone=true.
func NewPruneTombstone(namespace, subspace, pathPrefix string, timestamp int64) (WillowEntry, error) {
	ev, err := NewWillowEntry(namespace, subspace, pathPrefix, timestamp, nil)
	if err != nil {
		return WillowEntry{}, err
	}
	ev.Tombstone = true
	return ev, nil
}

// Sign attaches a Meadowcap write AuthorisationToken to a copy of this WillowEntry.
func (e WillowEntry) Sign(cap MeadowcapCapability, receiverPriv ed25519.PrivateKey) (WillowEntry, error) {
	if err := e.Validate(); err != nil {
		return WillowEntry{}, err
	}
	tok, err := SignAuthorisationToken(
		cap,
		receiverPriv,
		e.Namespace,
		e.Subspace,
		e.Path,
		e.Timestamp,
		e.PayloadDigest,
		e.PayloadLength,
	)
	if err != nil {
		return WillowEntry{}, err
	}
	out := e.Clone()
	out.Auth = &tok
	return out, nil
}

// Clone returns a deep copy of the WillowEntry.
func (e WillowEntry) Clone() WillowEntry {
	out := e
	if e.Payload != nil {
		out.Payload = make([]byte, len(e.Payload))
		copy(out.Payload, e.Payload)
	}
	if e.Auth != nil {
		tok := *e.Auth
		if len(tok.Capability.Delegations) > 0 {
			tok.Capability.Delegations = append([]Delegation(nil), tok.Capability.Delegations...)
		}
		out.Auth = &tok
	}
	return out
}

// Validate checks structural and payload-digest integrity of a WillowEntry.
func (e WillowEntry) Validate() error {
	if strings.TrimSpace(e.Namespace) == "" {
		return fmt.Errorf("%w: namespace must be non-empty", ErrPruneInvalidEntry)
	}
	if strings.TrimSpace(e.Subspace) == "" || e.Subspace == SubspaceAny {
		return fmt.Errorf("%w: subspace must be concrete", ErrPruneInvalidEntry)
	}
	normPath, _, err := NormalizeWillowPath(e.Path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPruneInvalidEntry, err)
	}
	if normPath != e.Path {
		return fmt.Errorf("%w: path %q is not normalized (expected %q)", ErrPruneInvalidEntry, e.Path, normPath)
	}
	if e.Timestamp < 0 {
		return fmt.Errorf("%w: timestamp must be >= 0", ErrPruneInvalidEntry)
	}
	if len(e.PayloadDigest) != 64 || e.PayloadDigest != strings.ToLower(e.PayloadDigest) {
		return fmt.Errorf("%w: payload_digest must be 64 lowercase hex chars", ErrPruneInvalidEntry)
	}
	if _, err := hex.DecodeString(e.PayloadDigest); err != nil {
		return fmt.Errorf("%w: invalid payload_digest hex", ErrPruneInvalidEntry)
	}
	if e.Payload != nil {
		if uint64(len(e.Payload)) != e.PayloadLength {
			return fmt.Errorf("%w: payload length %d != declared %d", ErrPruneInvalidEntry, len(e.Payload), e.PayloadLength)
		}
		if ComputePayloadDigest(e.Payload) != e.PayloadDigest {
			return fmt.Errorf("%w: payload digest mismatch", ErrPruneInvalidEntry)
		}
	}
	if e.Tombstone && e.PayloadLength != 0 {
		return fmt.Errorf("%w: prune tombstone must have empty payload", ErrPruneInvalidEntry)
	}
	return nil
}

// EntryKey uniquely identifies a WillowEntry's (Subspace, Path) slot in a namespace.
type EntryKey struct {
	Subspace string
	Path     string
}

// Key returns the (Subspace, Path) slot key of this entry.
func (e WillowEntry) Key() EntryKey {
	return EntryKey{Subspace: e.Subspace, Path: e.Path}
}

// EntryEqual reports whether two entries represent the exact same Willow metadata identity.
func EntryEqual(a, b WillowEntry) bool {
	return a.Namespace == b.Namespace &&
		a.Subspace == b.Subspace &&
		a.Path == b.Path &&
		a.Timestamp == b.Timestamp &&
		a.PayloadDigest == b.PayloadDigest &&
		a.PayloadLength == b.PayloadLength &&
		a.Tombstone == b.Tombstone
}

// EntryNewerThan implements the exact Willow newer-than total order:
// Timestamp > PayloadDigest > PayloadLength > Tombstone.
func EntryNewerThan(a, b WillowEntry) bool {
	if a.Timestamp != b.Timestamp {
		return a.Timestamp > b.Timestamp
	}
	if a.PayloadDigest != b.PayloadDigest {
		return a.PayloadDigest > b.PayloadDigest
	}
	if a.PayloadLength != b.PayloadLength {
		return a.PayloadLength > b.PayloadLength
	}
	return a.Tombstone && !b.Tombstone
}

// EntryPrunes reports whether entry a deterministically prunes entry b according to
// Willow's prefix-pruning join rule:
//   - same namespace and same subspace
//   - a.Path is a component-wise prefix of b.Path
//   - if a.Path == b.Path: EntryNewerThan(a, b)
//   - if a.Path is a strict prefix of b.Path: a.Timestamp > b.Timestamp
//
// This relation is a strict partial order (irreflexive, asymmetric, transitive),
// guaranteeing associative, commutative, and idempotent CRDT store convergence.
func EntryPrunes(a, b WillowEntry) bool {
	if a.Namespace != b.Namespace || a.Subspace != b.Subspace {
		return false
	}
	isPref, err := WillowPathIsPrefix(a.Path, b.Path)
	if err != nil || !isPref {
		return false
	}
	if a.Path == b.Path {
		return EntryNewerThan(a, b)
	}
	return a.Timestamp > b.Timestamp
}

// PrefixStore is a deterministic Willow prefix-pruning state-based CRDT store
// for one namespace. Stores form a join semi-lattice under Join / MergeFrom.
type PrefixStore struct {
	Namespace string
	Policy    *CapabilityPolicy
	entries   map[EntryKey]WillowEntry
}

// NewPrefixStore creates an empty Willow PrefixStore for namespace.
// If policy is non-nil, Insert enforces fail-closed Meadowcap write verification.
func NewPrefixStore(namespace string, policy *CapabilityPolicy) (*PrefixStore, error) {
	if strings.TrimSpace(namespace) == "" {
		return nil, fmt.Errorf("%w: namespace must be non-empty", ErrPruneInvalidEntry)
	}
	return &PrefixStore{
		Namespace: namespace,
		Policy:    policy,
		entries:   make(map[EntryKey]WillowEntry),
	}, nil
}

// Insert ingests one WillowEntry into the store, pruning any older entries under
// entry.Path in the same subspace and dropping entry if already dominated by a
// newer existing prefix entry. Returns (stored, prunedCount, err).
func (s *PrefixStore) Insert(entry WillowEntry) (bool, int, error) {
	if err := entry.Validate(); err != nil {
		return false, 0, err
	}
	if entry.Namespace != s.Namespace {
		return false, 0, fmt.Errorf("%w: entry namespace %q != store %q", ErrPruneNamespaceMismatch, entry.Namespace, s.Namespace)
	}
	if s.Policy != nil {
		if entry.Auth == nil {
			return false, 0, fmt.Errorf("%w: missing meadowcap authorisation token", ErrCapabilityInvalid)
		}
		if err := VerifyAuthorisedWrite(
			entry.Namespace,
			entry.Subspace,
			entry.Path,
			entry.Timestamp,
			entry.PayloadDigest,
			entry.PayloadLength,
			*entry.Auth,
			s.Policy.verifyOpts(),
		); err != nil {
			return false, 0, err
		}
	}

	// Check if any existing entry dominates or equals the incoming entry.
	for _, existing := range s.entries {
		if existing.Subspace != entry.Subspace {
			continue
		}
		if EntryEqual(existing, entry) || EntryPrunes(existing, entry) {
			return false, 0, nil
		}
	}

	// Prune all existing entries dominated by the incoming entry.
	pruned := 0
	for k, existing := range s.entries {
		if existing.Subspace != entry.Subspace {
			continue
		}
		if EntryPrunes(entry, existing) {
			delete(s.entries, k)
			pruned++
		}
	}

	s.entries[entry.Key()] = entry.Clone()
	return true, pruned, nil
}

// PrunePrefix creates and inserts a deterministic prune tombstone at
// (subspace, pathPrefix, ts), pruning all strictly older entries under pathPrefix
// in that subspace. Returns the tombstone entry and the number of pruned entries.
func (s *PrefixStore) PrunePrefix(subspace, pathPrefix string, ts int64) (WillowEntry, int, error) {
	tomb, err := NewPruneTombstone(s.Namespace, subspace, pathPrefix, ts)
	if err != nil {
		return WillowEntry{}, 0, err
	}
	_, pruned, err := s.Insert(tomb)
	if err != nil {
		return WillowEntry{}, 0, err
	}
	return tomb, pruned, nil
}

// MergeFrom joins all entries from other into s in-place (associative, commutative, idempotent).
func (s *PrefixStore) MergeFrom(other *PrefixStore) (int, error) {
	if other == nil {
		return 0, nil
	}
	if other.Namespace != s.Namespace {
		return 0, fmt.Errorf("%w: cannot join namespace %q into %q", ErrPruneNamespaceMismatch, other.Namespace, s.Namespace)
	}
	accepted := 0
	for _, e := range other.Entries() {
		ok, _, err := s.Insert(e)
		if err != nil {
			return accepted, err
		}
		if ok {
			accepted++
		}
	}
	return accepted, nil
}

// Join returns a new PrefixStore representing the CRDT least-upper-bound of s and other.
func (s *PrefixStore) Join(other *PrefixStore) (*PrefixStore, error) {
	if other == nil {
		return s.Clone(), nil
	}
	if other.Namespace != s.Namespace {
		return nil, fmt.Errorf("%w: cannot join namespace %q and %q", ErrPruneNamespaceMismatch, s.Namespace, other.Namespace)
	}
	merged, err := NewPrefixStore(s.Namespace, s.Policy)
	if err != nil {
		return nil, err
	}
	if _, err := merged.MergeFrom(s); err != nil {
		return nil, err
	}
	if _, err := merged.MergeFrom(other); err != nil {
		return nil, err
	}
	return merged, nil
}

// Clone returns an independent deep copy of the PrefixStore.
func (s *PrefixStore) Clone() *PrefixStore {
	out := &PrefixStore{
		Namespace: s.Namespace,
		Policy:    s.Policy,
		entries:   make(map[EntryKey]WillowEntry, len(s.entries)),
	}
	for k, v := range s.entries {
		out.entries[k] = v.Clone()
	}
	return out
}

// Entries returns all surviving entries (including prune tombstones) in deterministic sorted order.
func (s *PrefixStore) Entries() []WillowEntry {
	out := make([]WillowEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Subspace != out[j].Subspace {
			return out[i].Subspace < out[j].Subspace
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Timestamp != out[j].Timestamp {
			return out[i].Timestamp < out[j].Timestamp
		}
		return out[i].PayloadDigest < out[j].PayloadDigest
	})
	return out
}

// LiveEntries returns all non-tombstone surviving entries in deterministic sorted order.
func (s *PrefixStore) LiveEntries() []WillowEntry {
	all := s.Entries()
	out := make([]WillowEntry, 0, len(all))
	for _, e := range all {
		if !e.Tombstone {
			out = append(out, e)
		}
	}
	return out
}

// QueryPrefix returns all surviving entries matching subspace (or all subspaces if
// subspace == SubspaceAny) whose path is under pathPrefix.
func (s *PrefixStore) QueryPrefix(subspace, pathPrefix string) ([]WillowEntry, error) {
	normPrefix, _, err := NormalizeWillowPath(pathPrefix)
	if err != nil {
		return nil, err
	}
	all := s.Entries()
	out := make([]WillowEntry, 0)
	for _, e := range all {
		if subspace != SubspaceAny && e.Subspace != subspace {
			continue
		}
		ok, err := WillowPathIsPrefix(normPrefix, e.Path)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// Digest returns a deterministic, order-independent 64-char SHA-256 over the
// store's converged state (proving CRDT convergence across peers).
func (s *PrefixStore) Digest() string {
	entries := s.Entries()
	rows := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, map[string]any{
			"namespace":      e.Namespace,
			"subspace":       e.Subspace,
			"path":           e.Path,
			"timestamp":      e.Timestamp,
			"payload_digest": e.PayloadDigest,
			"payload_length": e.PayloadLength,
			"tombstone":      e.Tombstone,
		})
	}
	canon, _ := CanonicalJSON(map[string]any{
		"namespace": s.Namespace,
		"entries":   rows,
	})
	return SHA256Hex(canon)
}
