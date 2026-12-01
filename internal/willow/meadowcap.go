package willow

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	// Willow path parameter bounds (instantiation parameters, fixed for interop).
	MaxWillowComponentBytes = 256
	MaxWillowComponentCount = 64
	MaxWillowPathBytes      = 4096

	// MaxDelegationDepth bounds Meadowcap chain length to prevent DoS verification loops.
	MaxDelegationDepth = 32

	// DefaultFutureClockSkewMS is the Willow ingestion safeguard window (10 minutes in ms).
	DefaultFutureClockSkewMS = int64(10 * 60 * 1000)

	// SubspaceAny represents the wildcard subspace in an owned namespace capability.
	SubspaceAny = "*"

	// TimeUnbounded represents an explicit unbounded upper timestamp.
	TimeUnbounded = int64(math.MaxInt64)

	// AccessMode values matching Willow Meadowcap read/write separation.
	AccessRead  AccessMode = "read"
	AccessWrite AccessMode = "write"

	// NamespaceKind values enforcing Meadowcap's no-mixture rule.
	NamespaceCommunal NamespaceKind = "communal"
	NamespaceOwned    NamespaceKind = "owned"
)

// AccessMode specifies whether a Meadowcap capability grants read or write authority.
type AccessMode string

// NamespaceKind distinguishes communal namespaces (each user owns their subspace)
// from owned namespaces (one namespace Ed25519 key owns and delegates areas).
type NamespaceKind string

var (
	ErrCapabilityInvalid     = errors.New("meadowcap: invalid capability")
	ErrCapabilityExpired     = errors.New("meadowcap: timestamp outside capability validity window")
	ErrCapabilityWidening    = errors.New("meadowcap: delegation widens parent capability area")
	ErrCapabilityAccess      = errors.New("meadowcap: capability access mode denied")
	ErrCapabilityOutOfScope  = errors.New("meadowcap: entry outside capability granted area")
	ErrCapabilityBadSig      = errors.New("meadowcap: invalid Ed25519 signature")
	ErrCapabilityMixture     = errors.New("meadowcap: namespace kind mismatch")
	ErrClockSkewFuture       = errors.New("willow: entry timestamp exceeds future clock safeguard")
)

// Small-order Ed25519 curve points (canonical & non-canonical encodings) rejected
// under strict Ed25519 key validation.
var ed25519SmallOrderPoints = map[[32]byte]struct{}{
	// Identity (0, 1) and variants
	{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}: {},
	{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x80}: {},
	// Order 2: (0, -1)
	{0xec, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}: {},
	{0xec, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}: {},
	// Order 4 points
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}: {},
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x80}: {},
	// Order 8 points
	{0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f, 0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a}: {},
	{0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f, 0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0xfa}: {},
	{0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0, 0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0, 0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39, 0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x05}: {},
	{0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0, 0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0, 0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39, 0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x85}: {},
	// Non-canonical y >= p (2^255 - 19) encodings of small-order points
	{0xed, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}: {},
	{0xed, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}: {},
	{0xee, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}: {},
	{0xee, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}: {},
}

// GenerateEd25519Keypair generates a fresh Ed25519 keypair for a Willow namespace or user.
func GenerateEd25519Keypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// DecodeEd25519PublicKeyHex strictly decodes a 64-char lowercase hex Ed25519 public key,
// rejecting malformed lengths, uppercase non-canonical hex, and small-order curve points.
func DecodeEd25519PublicKeyHex(pubHex string) (ed25519.PublicKey, error) {
	if len(pubHex) != ed25519.PublicKeySize*2 {
		return nil, fmt.Errorf("%w: public key hex must be %d chars", ErrCapabilityBadSig, ed25519.PublicKeySize*2)
	}
	if pubHex != strings.ToLower(pubHex) {
		return nil, fmt.Errorf("%w: public key hex must be lowercase", ErrCapabilityBadSig)
	}
	raw, err := hex.DecodeString(pubHex)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: invalid public key hex", ErrCapabilityBadSig)
	}
	var pt [32]byte
	copy(pt[:], raw)
	if _, small := ed25519SmallOrderPoints[pt]; small {
		return nil, fmt.Errorf("%w: small-order public key rejected", ErrCapabilityBadSig)
	}
	return ed25519.PublicKey(raw), nil
}

// DecodeEd25519SignatureHex strictly decodes a 128-char lowercase hex Ed25519 signature,
// rejecting malformed lengths and small-order R components.
func DecodeEd25519SignatureHex(sigHex string) ([]byte, error) {
	if len(sigHex) != ed25519.SignatureSize*2 {
		return nil, fmt.Errorf("%w: signature hex must be %d chars", ErrCapabilityBadSig, ed25519.SignatureSize*2)
	}
	if sigHex != strings.ToLower(sigHex) {
		return nil, fmt.Errorf("%w: signature hex must be lowercase", ErrCapabilityBadSig)
	}
	raw, err := hex.DecodeString(sigHex)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: invalid signature hex", ErrCapabilityBadSig)
	}
	var rPt [32]byte
	copy(rPt[:], raw[:32])
	if _, small := ed25519SmallOrderPoints[rPt]; small {
		return nil, fmt.Errorf("%w: small-order signature R rejected", ErrCapabilityBadSig)
	}
	return raw, nil
}

func verifyStrictEd25519(pubHex string, message []byte, sigHex string) error {
	pub, err := DecodeEd25519PublicKeyHex(pubHex)
	if err != nil {
		return err
	}
	sig, err := DecodeEd25519SignatureHex(sigHex)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, message, sig) {
		return fmt.Errorf("%w: signature verification failed", ErrCapabilityBadSig)
	}
	return nil
}

// NormalizeWillowPath parses and validates a hierarchical Willow path.
// The empty path "" or "/" normalizes to "" (the root prefix matching all paths).
// Non-empty paths normalize to "/comp1/comp2" with strict component validation.
func NormalizeWillowPath(raw string) (string, []string, error) {
	if raw == "" || raw == "/" {
		return "", nil, nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", nil, fmt.Errorf("%w: willow path %q must be empty or start with '/'", ErrCapabilityInvalid, raw)
	}
	if strings.HasSuffix(raw, "/") {
		return "", nil, fmt.Errorf("%w: willow path %q must not have trailing '/'", ErrCapabilityInvalid, raw)
	}
	if strings.ContainsRune(raw, 0) {
		return "", nil, fmt.Errorf("%w: willow path must not contain NUL bytes", ErrCapabilityInvalid)
	}
	if len(raw) > MaxWillowPathBytes {
		return "", nil, fmt.Errorf("%w: willow path exceeds %d bytes", ErrCapabilityInvalid, MaxWillowPathBytes)
	}
	parts := strings.Split(raw[1:], "/")
	if len(parts) > MaxWillowComponentCount {
		return "", nil, fmt.Errorf("%w: willow path exceeds %d components", ErrCapabilityInvalid, MaxWillowComponentCount)
	}
	for _, c := range parts {
		if c == "" || c == "." || c == ".." {
			return "", nil, fmt.Errorf("%w: invalid willow path component %q in %q", ErrCapabilityInvalid, c, raw)
		}
		if len(c) > MaxWillowComponentBytes {
			return "", nil, fmt.Errorf("%w: willow path component exceeds %d bytes", ErrCapabilityInvalid, MaxWillowComponentBytes)
		}
	}
	return "/" + strings.Join(parts, "/"), parts, nil
}

// WillowPathIsPrefix reports whether prefix is a component-wise prefix of target.
// Root "" is a prefix of every valid path. "/chat" is a prefix of "/chat" and "/chat/1",
// but NOT of "/chatter".
func WillowPathIsPrefix(prefix, target string) (bool, error) {
	_, pComps, err := NormalizeWillowPath(prefix)
	if err != nil {
		return false, err
	}
	_, tComps, err := NormalizeWillowPath(target)
	if err != nil {
		return false, err
	}
	if len(pComps) > len(tComps) {
		return false, nil
	}
	for i := range pComps {
		if pComps[i] != tComps[i] {
			return false, nil
		}
	}
	return true, nil
}

// CapabilityArea defines the Willow 3D area (subspace, path prefix, time interval)
// inside a single namespace.
type CapabilityArea struct {
	Namespace  string `json:"namespace"`
	Subspace   string `json:"subspace"`
	PathPrefix string `json:"path_prefix"`
	NotBefore  int64  `json:"not_before"`
	NotAfter   int64  `json:"not_after"`
}

// Validate checks structural invariants on a CapabilityArea (fail-closed).
func (a CapabilityArea) Validate() error {
	if strings.TrimSpace(a.Namespace) == "" {
		return fmt.Errorf("%w: namespace must be non-empty", ErrCapabilityInvalid)
	}
	if strings.TrimSpace(a.Subspace) == "" {
		return fmt.Errorf("%w: subspace must be non-empty (use %q for wildcard)", ErrCapabilityInvalid, SubspaceAny)
	}
	norm, _, err := NormalizeWillowPath(a.PathPrefix)
	if err != nil {
		return err
	}
	if norm != a.PathPrefix {
		return fmt.Errorf("%w: path_prefix %q is not normalized (expected %q)", ErrCapabilityInvalid, a.PathPrefix, norm)
	}
	if a.NotBefore < 0 {
		return fmt.Errorf("%w: not_before must be >= 0", ErrCapabilityInvalid)
	}
	if a.NotAfter < a.NotBefore {
		return fmt.Errorf("%w: not_after (%d) < not_before (%d)", ErrCapabilityInvalid, a.NotAfter, a.NotBefore)
	}
	return nil
}

// Includes reports whether child is a subset (narrowing or equal) of a across
// namespace, subspace, component-wise path prefix, and time range.
func (a CapabilityArea) Includes(child CapabilityArea) bool {
	if a.Validate() != nil || child.Validate() != nil {
		return false
	}
	if a.Namespace != child.Namespace {
		return false
	}
	if a.Subspace != SubspaceAny && a.Subspace != child.Subspace {
		return false
	}
	ok, err := WillowPathIsPrefix(a.PathPrefix, child.PathPrefix)
	if err != nil || !ok {
		return false
	}
	if child.NotBefore < a.NotBefore || child.NotAfter > a.NotAfter {
		return false
	}
	return true
}

// IsStrictSubsetOf reports whether a is strictly narrower than parent on at least
// one dimension (subspace, path prefix, not_before, or not_after) and widens none.
func (a CapabilityArea) IsStrictSubsetOf(parent CapabilityArea) bool {
	if !parent.Includes(a) {
		return false
	}
	return a.Subspace != parent.Subspace ||
		a.PathPrefix != parent.PathPrefix ||
		a.NotBefore > parent.NotBefore ||
		a.NotAfter < parent.NotAfter
}

// IncludesPoint checks whether a specific (namespace, subspace, path, ts) entry
// lies inside this CapabilityArea.
func (a CapabilityArea) IncludesPoint(namespace, subspace, path string, ts int64) error {
	if err := a.Validate(); err != nil {
		return err
	}
	if namespace != a.Namespace {
		return fmt.Errorf("%w: namespace %q != granted %q", ErrCapabilityOutOfScope, namespace, a.Namespace)
	}
	if strings.TrimSpace(subspace) == "" || subspace == SubspaceAny {
		return fmt.Errorf("%w: entry subspace must be concrete", ErrCapabilityOutOfScope)
	}
	if a.Subspace != SubspaceAny && a.Subspace != subspace {
		return fmt.Errorf("%w: subspace %q != granted %q", ErrCapabilityOutOfScope, subspace, a.Subspace)
	}
	ok, err := WillowPathIsPrefix(a.PathPrefix, path)
	if err != nil {
		return fmt.Errorf("%w: invalid entry path %q: %v", ErrCapabilityOutOfScope, path, err)
	}
	if !ok {
		return fmt.Errorf("%w: path %q not under prefix %q", ErrCapabilityOutOfScope, path, a.PathPrefix)
	}
	if ts < a.NotBefore || ts > a.NotAfter {
		return fmt.Errorf("%w: timestamp %d outside [%d, %d]", ErrCapabilityExpired, ts, a.NotBefore, a.NotAfter)
	}
	return nil
}

// Delegation represents one signed narrowing handover in a Meadowcap chain.
type Delegation struct {
	Area      CapabilityArea `json:"area"`
	NewUser   string         `json:"new_user"`
	Signature string         `json:"signature"`
}

// MeadowcapCapability is an Ed25519-signed Willow Meadowcap delegation chain.
type MeadowcapCapability struct {
	Access               AccessMode     `json:"access"`
	Delegations          []Delegation   `json:"delegations"`
	InitialArea          CapabilityArea `json:"initial_area"`
	InitialAuthorisation string         `json:"initial_authorisation,omitempty"`
	NamespaceKind        NamespaceKind  `json:"namespace_kind"`
	NamespaceKey         string         `json:"namespace_key,omitempty"`
	RootUser             string         `json:"root_user"`
}

// AuthorisationToken pairs a MeadowcapCapability with the receiver's Ed25519
// signature over the authorized entry/event bytes.
type AuthorisationToken struct {
	Capability MeadowcapCapability `json:"capability"`
	Signature  string              `json:"signature"`
}

// VerifyOptions controls optional strict verification checks.
type VerifyOptions struct {
	// ExpectedKind enforces Meadowcap's no-mixture rule if non-empty.
	ExpectedKind NamespaceKind
	// ExpectedNamespaceKey pins the namespace Ed25519 public key (hex) for owned namespaces.
	ExpectedNamespaceKey string
	// RequireStrictSubset rejects delegations whose area is identical to their parent.
	RequireStrictSubset bool
	// NowMS, when > 0, enforces the Willow future-timestamp safeguard (ts <= NowMS + MaxFutureSkewMS).
	NowMS int64
	// MaxFutureSkewMS sets the allowed future drift when NowMS > 0 (defaults to DefaultFutureClockSkewMS).
	MaxFutureSkewMS int64
}

func accessModeByte(kind NamespaceKind, access AccessMode) (byte, error) {
	switch kind {
	case NamespaceCommunal:
		switch access {
		case AccessRead:
			return 0x00, nil
		case AccessWrite:
			return 0x01, nil
		}
	case NamespaceOwned:
		switch access {
		case AccessRead:
			return 0x02, nil
		case AccessWrite:
			return 0x03, nil
		}
	}
	return 0, fmt.Errorf("%w: invalid namespace_kind=%q access=%q", ErrCapabilityInvalid, kind, access)
}

func writeLenPrefixed(buf *bytes.Buffer, s string) {
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(len(s)))
	buf.Write(lb[:])
	buf.WriteString(s)
}

func encodeAreaBytes(buf *bytes.Buffer, area CapabilityArea) {
	writeLenPrefixed(buf, area.Namespace)
	writeLenPrefixed(buf, area.Subspace)
	writeLenPrefixed(buf, area.PathPrefix)
	var tb [16]byte
	binary.BigEndian.PutUint64(tb[0:8], uint64(area.NotBefore))
	binary.BigEndian.PutUint64(tb[8:16], uint64(area.NotAfter))
	buf.Write(tb[:])
}

func initialHandoverBytes(kind NamespaceKind, access AccessMode, nsKeyHex, rootUserHex string, area CapabilityArea) ([]byte, error) {
	modeByte, err := accessModeByte(kind, access)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("pando-meadowcap/v1/initial")
	buf.WriteByte(modeByte)
	writeLenPrefixed(&buf, nsKeyHex)
	writeLenPrefixed(&buf, rootUserHex)
	encodeAreaBytes(&buf, area)
	return buf.Bytes(), nil
}

func delegationHandoverBytes(prevChainHash [32]byte, kind NamespaceKind, access AccessMode, newArea CapabilityArea, newUserHex string) ([]byte, error) {
	modeByte, err := accessModeByte(kind, access)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("pando-meadowcap/v1/delegate")
	buf.WriteByte(modeByte)
	buf.Write(prevChainHash[:])
	encodeAreaBytes(&buf, newArea)
	writeLenPrefixed(&buf, newUserHex)
	return buf.Bytes(), nil
}

// NewOwnedCapability creates and signs a root Meadowcap capability in an owned namespace.
// The namespace owner signs the initial authorisation granting rootUserHex access to initialArea.
func NewOwnedCapability(
	namespacePriv ed25519.PrivateKey,
	rootUserPub ed25519.PublicKey,
	access AccessMode,
	initialArea CapabilityArea,
) (MeadowcapCapability, error) {
	if len(namespacePriv) != ed25519.PrivateKeySize {
		return MeadowcapCapability{}, fmt.Errorf("%w: invalid namespace private key", ErrCapabilityInvalid)
	}
	nsPubHex := hex.EncodeToString(namespacePriv.Public().(ed25519.PublicKey))
	if _, err := DecodeEd25519PublicKeyHex(nsPubHex); err != nil {
		return MeadowcapCapability{}, err
	}
	rootHex := hex.EncodeToString(rootUserPub)
	if _, err := DecodeEd25519PublicKeyHex(rootHex); err != nil {
		return MeadowcapCapability{}, err
	}
	normPath, _, err := NormalizeWillowPath(initialArea.PathPrefix)
	if err != nil {
		return MeadowcapCapability{}, err
	}
	initialArea.PathPrefix = normPath
	if err := initialArea.Validate(); err != nil {
		return MeadowcapCapability{}, err
	}
	msg, err := initialHandoverBytes(NamespaceOwned, access, nsPubHex, rootHex, initialArea)
	if err != nil {
		return MeadowcapCapability{}, err
	}
	sig := ed25519.Sign(namespacePriv, msg)
	return MeadowcapCapability{
		Access:               access,
		Delegations:          []Delegation{},
		InitialArea:          initialArea,
		InitialAuthorisation: hex.EncodeToString(sig),
		NamespaceKind:        NamespaceOwned,
		NamespaceKey:         nsPubHex,
		RootUser:             rootHex,
	}, nil
}

// NewCommunalCapability creates a root capability in a communal namespace where the
// root user directly owns their own subspace (subspace == hex(rootUserPub)).
func NewCommunalCapability(
	namespace string,
	rootUserPub ed25519.PublicKey,
	access AccessMode,
	pathPrefix string,
	notBefore, notAfter int64,
) (MeadowcapCapability, error) {
	rootHex := hex.EncodeToString(rootUserPub)
	if _, err := DecodeEd25519PublicKeyHex(rootHex); err != nil {
		return MeadowcapCapability{}, err
	}
	normPath, _, err := NormalizeWillowPath(pathPrefix)
	if err != nil {
		return MeadowcapCapability{}, err
	}
	if _, err := accessModeByte(NamespaceCommunal, access); err != nil {
		return MeadowcapCapability{}, err
	}
	area := CapabilityArea{
		Namespace:  namespace,
		Subspace:   rootHex,
		PathPrefix: normPath,
		NotBefore:  notBefore,
		NotAfter:   notAfter,
	}
	if err := area.Validate(); err != nil {
		return MeadowcapCapability{}, err
	}
	return MeadowcapCapability{
		Access:        access,
		Delegations:   []Delegation{},
		InitialArea:   area,
		NamespaceKind: NamespaceCommunal,
		RootUser:      rootHex,
	}, nil
}

// GrantedArea returns the effective narrowed area of this capability.
func (c MeadowcapCapability) GrantedArea() CapabilityArea {
	if len(c.Delegations) == 0 {
		return c.InitialArea
	}
	return c.Delegations[len(c.Delegations)-1].Area
}

// Receiver returns the hex-encoded Ed25519 public key of the current capability holder.
func (c MeadowcapCapability) Receiver() string {
	if len(c.Delegations) == 0 {
		return c.RootUser
	}
	return c.Delegations[len(c.Delegations)-1].NewUser
}

// chainHash computes the running cryptographic digest binding the root authorisation
// and all existing delegations so steps cannot be spliced or reordered.
func (c MeadowcapCapability) chainHashUpTo(count int) ([32]byte, error) {
	initMsg, err := initialHandoverBytes(c.NamespaceKind, c.Access, c.NamespaceKey, c.RootUser, c.InitialArea)
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	h.Write(initMsg)
	if c.NamespaceKind == NamespaceOwned {
		sigBytes, err := DecodeEd25519SignatureHex(c.InitialAuthorisation)
		if err != nil {
			return [32]byte{}, err
		}
		h.Write(sigBytes)
	}
	var cur [32]byte
	copy(cur[:], h.Sum(nil))
	for i := 0; i < count; i++ {
		d := c.Delegations[i]
		sigBytes, err := DecodeEd25519SignatureHex(d.Signature)
		if err != nil {
			return [32]byte{}, err
		}
		stepH := sha256.New()
		stepH.Write(cur[:])
		stepH.Write(sigBytes)
		copy(cur[:], stepH.Sum(nil))
	}
	return cur, nil
}

// Delegate appends a signed narrowing delegation to newUserPub.
// Fail-closed: rejects invalid parent capabilities, wrong signer key, widening areas,
// or exceeding MaxDelegationDepth. If strictSubset is true, newArea must be strictly
// narrower than the current granted area.
func (c MeadowcapCapability) Delegate(
	currentReceiverPriv ed25519.PrivateKey,
	newUserPub ed25519.PublicKey,
	newArea CapabilityArea,
	strictSubset ...bool,
) (MeadowcapCapability, error) {
	if err := c.Verify(); err != nil {
		return MeadowcapCapability{}, err
	}
	if len(c.Delegations) >= MaxDelegationDepth {
		return MeadowcapCapability{}, fmt.Errorf("%w: delegation depth limit (%d) reached", ErrCapabilityInvalid, MaxDelegationDepth)
	}
	if len(currentReceiverPriv) != ed25519.PrivateKeySize {
		return MeadowcapCapability{}, fmt.Errorf("%w: invalid delegator private key", ErrCapabilityBadSig)
	}
	signerHex := hex.EncodeToString(currentReceiverPriv.Public().(ed25519.PublicKey))
	if signerHex != c.Receiver() {
		return MeadowcapCapability{}, fmt.Errorf("%w: delegator key does not match current capability receiver", ErrCapabilityBadSig)
	}
	newUserHex := hex.EncodeToString(newUserPub)
	if _, err := DecodeEd25519PublicKeyHex(newUserHex); err != nil {
		return MeadowcapCapability{}, err
	}
	normPath, _, err := NormalizeWillowPath(newArea.PathPrefix)
	if err != nil {
		return MeadowcapCapability{}, err
	}
	newArea.PathPrefix = normPath
	if err := newArea.Validate(); err != nil {
		return MeadowcapCapability{}, err
	}

	parentArea := c.GrantedArea()
	if !parentArea.Includes(newArea) {
		return MeadowcapCapability{}, fmt.Errorf("%w: child area %+v is not contained in parent %+v", ErrCapabilityWidening, newArea, parentArea)
	}
	if len(strictSubset) > 0 && strictSubset[0] && !newArea.IsStrictSubsetOf(parentArea) {
		return MeadowcapCapability{}, fmt.Errorf("%w: child area must be a strict subset of parent", ErrCapabilityWidening)
	}

	prevHash, err := c.chainHashUpTo(len(c.Delegations))
	if err != nil {
		return MeadowcapCapability{}, err
	}
	msg, err := delegationHandoverBytes(prevHash, c.NamespaceKind, c.Access, newArea, newUserHex)
	if err != nil {
		return MeadowcapCapability{}, err
	}
	sig := ed25519.Sign(currentReceiverPriv, msg)

	out := c
	out.Delegations = make([]Delegation, len(c.Delegations)+1)
	copy(out.Delegations, c.Delegations)
	out.Delegations[len(c.Delegations)] = Delegation{
		Area:      newArea,
		NewUser:   newUserHex,
		Signature: hex.EncodeToString(sig),
	}
	return out, nil
}

// Verify checks all structural, narrowing-only, no-mixture, and cryptographic Ed25519
// invariants on this Meadowcap capability chain (fail-closed).
func (c MeadowcapCapability) Verify() error {
	return c.VerifyWithOptions(VerifyOptions{})
}

// VerifyWithOptions verifies this Meadowcap capability chain with additional policy constraints.
func (c MeadowcapCapability) VerifyWithOptions(opts VerifyOptions) error {
	if opts.ExpectedKind != "" && c.NamespaceKind != opts.ExpectedKind {
		return fmt.Errorf("%w: got %q, expected %q", ErrCapabilityMixture, c.NamespaceKind, opts.ExpectedKind)
	}
	if _, err := accessModeByte(c.NamespaceKind, c.Access); err != nil {
		return err
	}
	if len(c.Delegations) > MaxDelegationDepth {
		return fmt.Errorf("%w: delegation chain length %d exceeds max %d", ErrCapabilityInvalid, len(c.Delegations), MaxDelegationDepth)
	}
	if err := c.InitialArea.Validate(); err != nil {
		return err
	}
	if _, err := DecodeEd25519PublicKeyHex(c.RootUser); err != nil {
		return fmt.Errorf("%w: invalid root_user: %v", ErrCapabilityBadSig, err)
	}

	switch c.NamespaceKind {
	case NamespaceCommunal:
		if c.NamespaceKey != "" || c.InitialAuthorisation != "" {
			return fmt.Errorf("%w: communal capability must not carry namespace_key or initial_authorisation", ErrCapabilityMixture)
		}
		if c.InitialArea.Subspace != c.RootUser {
			return fmt.Errorf("%w: communal capability initial subspace %q must equal root_user %q", ErrCapabilityOutOfScope, c.InitialArea.Subspace, c.RootUser)
		}
	case NamespaceOwned:
		if c.NamespaceKey == "" || c.InitialAuthorisation == "" {
			return fmt.Errorf("%w: owned capability requires namespace_key and initial_authorisation", ErrCapabilityMixture)
		}
		if opts.ExpectedNamespaceKey != "" && c.NamespaceKey != opts.ExpectedNamespaceKey {
			return fmt.Errorf("%w: namespace_key %q does not match trusted owner %q", ErrCapabilityMixture, c.NamespaceKey, opts.ExpectedNamespaceKey)
		}
		initMsg, err := initialHandoverBytes(NamespaceOwned, c.Access, c.NamespaceKey, c.RootUser, c.InitialArea)
		if err != nil {
			return err
		}
		if err := verifyStrictEd25519(c.NamespaceKey, initMsg, c.InitialAuthorisation); err != nil {
			return fmt.Errorf("initial authorisation failed: %w", err)
		}
	default:
		return fmt.Errorf("%w: unknown namespace_kind %q", ErrCapabilityInvalid, c.NamespaceKind)
	}

	prevArea := c.InitialArea
	prevUser := c.RootUser
	for i, d := range c.Delegations {
		if err := d.Area.Validate(); err != nil {
			return fmt.Errorf("delegation[%d]: %w", i, err)
		}
		if _, err := DecodeEd25519PublicKeyHex(d.NewUser); err != nil {
			return fmt.Errorf("delegation[%d] new_user: %w", i, err)
		}
		if !prevArea.Includes(d.Area) {
			return fmt.Errorf("delegation[%d]: %w", i, ErrCapabilityWidening)
		}
		if opts.RequireStrictSubset && !d.Area.IsStrictSubsetOf(prevArea) {
			return fmt.Errorf("delegation[%d]: %w (strict subset required)", i, ErrCapabilityWidening)
		}
		prevHash, err := c.chainHashUpTo(i)
		if err != nil {
			return fmt.Errorf("delegation[%d] chain hash: %w", i, err)
		}
		msg, err := delegationHandoverBytes(prevHash, c.NamespaceKind, c.Access, d.Area, d.NewUser)
		if err != nil {
			return fmt.Errorf("delegation[%d] handover: %w", i, err)
		}
		if err := verifyStrictEd25519(prevUser, msg, d.Signature); err != nil {
			return fmt.Errorf("delegation[%d] signature: %w", i, err)
		}
		prevArea = d.Area
		prevUser = d.NewUser
	}
	return nil
}

// EntrySignBytes produces the domain-separated canonical bytes signed by the
// Meadowcap capability receiver when authoring a Willow entry.
func EntrySignBytes(namespace, subspace, path string, timestamp int64, payloadDigest string, payloadLength uint64) ([]byte, error) {
	normPath, _, err := NormalizeWillowPath(path)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("pando-meadowcap/v1/entry")
	writeLenPrefixed(&buf, namespace)
	writeLenPrefixed(&buf, subspace)
	writeLenPrefixed(&buf, normPath)
	var tb [16]byte
	binary.BigEndian.PutUint64(tb[0:8], uint64(timestamp))
	binary.BigEndian.PutUint64(tb[8:16], payloadLength)
	buf.Write(tb[:])
	writeLenPrefixed(&buf, payloadDigest)
	return buf.Bytes(), nil
}

// SignAuthorisationToken signs a Willow entry with the capability receiver's private key.
func SignAuthorisationToken(
	cap MeadowcapCapability,
	receiverPriv ed25519.PrivateKey,
	namespace, subspace, path string,
	timestamp int64,
	payloadDigest string,
	payloadLength uint64,
) (AuthorisationToken, error) {
	if err := cap.Verify(); err != nil {
		return AuthorisationToken{}, err
	}
	if cap.Access != AccessWrite {
		return AuthorisationToken{}, fmt.Errorf("%w: write capability required", ErrCapabilityAccess)
	}
	if len(receiverPriv) != ed25519.PrivateKeySize {
		return AuthorisationToken{}, fmt.Errorf("%w: invalid receiver private key", ErrCapabilityBadSig)
	}
	signerHex := hex.EncodeToString(receiverPriv.Public().(ed25519.PublicKey))
	if signerHex != cap.Receiver() {
		return AuthorisationToken{}, fmt.Errorf("%w: signer key does not match capability receiver", ErrCapabilityBadSig)
	}
	if err := cap.GrantedArea().IncludesPoint(namespace, subspace, path, timestamp); err != nil {
		return AuthorisationToken{}, err
	}
	msg, err := EntrySignBytes(namespace, subspace, path, timestamp, payloadDigest, payloadLength)
	if err != nil {
		return AuthorisationToken{}, err
	}
	sig := ed25519.Sign(receiverPriv, msg)
	return AuthorisationToken{
		Capability: cap,
		Signature:  hex.EncodeToString(sig),
	}, nil
}

// VerifyAuthorisedWrite implements Willow Meadowcap's meadowcap_is_authorised_write:
// 1. token.Capability is valid (under opts),
// 2. token.Capability.Access == AccessWrite,
// 3. token.Capability.GrantedArea() includes (namespace, subspace, path, timestamp),
// 4. Optional future-timestamp clock safeguard holds,
// 5. Ed25519 signature by token.Capability.Receiver() verifies over EntrySignBytes.
func VerifyAuthorisedWrite(
	namespace, subspace, path string,
	timestamp int64,
	payloadDigest string,
	payloadLength uint64,
	token AuthorisationToken,
	opts VerifyOptions,
) error {
	if err := token.Capability.VerifyWithOptions(opts); err != nil {
		return err
	}
	if token.Capability.Access != AccessWrite {
		return fmt.Errorf("%w: write access required, got %q", ErrCapabilityAccess, token.Capability.Access)
	}
	if err := token.Capability.GrantedArea().IncludesPoint(namespace, subspace, path, timestamp); err != nil {
		return err
	}
	if opts.NowMS > 0 {
		skew := opts.MaxFutureSkewMS
		if skew <= 0 {
			skew = DefaultFutureClockSkewMS
		}
		if timestamp > opts.NowMS+skew {
			return fmt.Errorf("%w: timestamp %d > now(%d)+skew(%d)", ErrClockSkewFuture, timestamp, opts.NowMS, skew)
		}
	}
	msg, err := EntrySignBytes(namespace, subspace, path, timestamp, payloadDigest, payloadLength)
	if err != nil {
		return err
	}
	return verifyStrictEd25519(token.Capability.Receiver(), msg, token.Signature)
}

// VerifyAuthorisedRead verifies that cap grants valid read access to (namespace, subspace, path, atTS).
func VerifyAuthorisedRead(namespace, subspace, path string, atTS int64, cap MeadowcapCapability, opts VerifyOptions) error {
	if err := cap.VerifyWithOptions(opts); err != nil {
		return err
	}
	if cap.Access != AccessRead {
		return fmt.Errorf("%w: read access required, got %q", ErrCapabilityAccess, cap.Access)
	}
	return cap.GrantedArea().IncludesPoint(namespace, subspace, path, atTS)
}

// CapabilityPolicy attaches fail-closed Meadowcap enforcement to a WillowRoom or PrefixStore.
type CapabilityPolicy struct {
	NamespaceKind        NamespaceKind
	ExpectedNamespaceKey string
	RequireStrictSubset  bool
	NowMSFunc            func() int64
	MaxFutureSkewMS      int64
}

func (p *CapabilityPolicy) verifyOpts() VerifyOptions {
	opts := VerifyOptions{
		ExpectedKind:         p.NamespaceKind,
		ExpectedNamespaceKey: p.ExpectedNamespaceKey,
		RequireStrictSubset:  p.RequireStrictSubset,
		MaxFutureSkewMS:      p.MaxFutureSkewMS,
	}
	if p.NowMSFunc != nil {
		opts.NowMS = p.NowMSFunc()
	}
	return opts
}

// roomEventPayloadDigest computes a deterministic digest over a RoomEvent's
// unsigned payload fields (excluding "meadowcap" itself so signing does not cycle).
func roomEventUnsignedDigest(ev RoomEvent) (string, uint64, error) {
	unsignedPayload := cloneMap(ev.Payload)
	delete(unsignedPayload, "meadowcap")
	canon, err := CanonicalJSON(map[string]any{
		"room_id": ev.RoomID,
		"author":  ev.Author,
		"kind":    ev.Kind,
		"payload": unsignedPayload,
		"parents": dedupSortStrings(ev.Parents),
		"hlc_ms":  ev.HLCMS,
	})
	if err != nil {
		return "", 0, err
	}
	return SHA256Hex(canon), uint64(len(canon)), nil
}

// SignRoomEvent attaches a Meadowcap write AuthorisationToken to a RoomEvent at
// the given Willow path (stored in payload["willow_path"] and payload["meadowcap"])
// and recomputes its content-addressed EventID.
func SignRoomEvent(
	roomID, author, kind string,
	payload map[string]any,
	parents []string,
	hlcMS int64,
	willowPath string,
	cap MeadowcapCapability,
	receiverPriv ed25519.PrivateKey,
) (RoomEvent, error) {
	normPath, _, err := NormalizeWillowPath(willowPath)
	if err != nil {
		return RoomEvent{}, err
	}
	pCopy := cloneMap(payload)
	delete(pCopy, "meadowcap")
	pCopy["willow_path"] = normPath

	baseEv, err := NewRoomEvent(roomID, author, kind, pCopy, parents, hlcMS)
	if err != nil {
		return RoomEvent{}, err
	}
	digest, plen, err := roomEventUnsignedDigest(baseEv)
	if err != nil {
		return RoomEvent{}, err
	}
	token, err := SignAuthorisationToken(cap, receiverPriv, roomID, author, normPath, hlcMS, digest, plen)
	if err != nil {
		return RoomEvent{}, err
	}
	rawToken, err := json.Marshal(token)
	if err != nil {
		return RoomEvent{}, err
	}
	var tokenMap map[string]any
	if err := json.Unmarshal(rawToken, &tokenMap); err != nil {
		return RoomEvent{}, err
	}
	pCopy["meadowcap"] = tokenMap
	return NewRoomEvent(roomID, author, kind, pCopy, parents, hlcMS)
}

// VerifyRoomEvent enforces fail-closed Meadowcap write verification on a RoomEvent.
func (p *CapabilityPolicy) VerifyRoomEvent(ev RoomEvent) error {
	if p == nil {
		return nil
	}
	rawCap, ok := ev.Payload["meadowcap"]
	if !ok || rawCap == nil {
		return fmt.Errorf("%w: missing meadowcap authorisation token", ErrCapabilityInvalid)
	}
	rawBytes, err := json.Marshal(rawCap)
	if err != nil {
		return fmt.Errorf("%w: encode meadowcap token: %v", ErrCapabilityInvalid, err)
	}
	var token AuthorisationToken
	if err := json.Unmarshal(rawBytes, &token); err != nil {
		return fmt.Errorf("%w: decode meadowcap token: %v", ErrCapabilityInvalid, err)
	}
	pathStr, _ := ev.Payload["willow_path"].(string)
	digest, plen, err := roomEventUnsignedDigest(ev)
	if err != nil {
		return err
	}
	return VerifyAuthorisedWrite(ev.RoomID, ev.Author, pathStr, ev.HLCMS, digest, plen, token, p.verifyOpts())
}
