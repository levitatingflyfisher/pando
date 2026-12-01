package willow

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mustEd25519(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}
	return pub, priv
}

func TestMeadowcapDelegationNarrowingAndFailClosed(t *testing.T) {
	_, nsPriv := mustEd25519(t)
	alicePub, alicePriv := mustEd25519(t)
	bobPub, bobPriv := mustEd25519(t)
	carolPub, carolPriv := mustEd25519(t)
	malloryPub, malloryPriv := mustEd25519(t)

	nsPubHex := hex.EncodeToString(nsPriv.Public().(ed25519.PublicKey))
	aliceHex := hex.EncodeToString(alicePub)
	bobHex := hex.EncodeToString(bobPub)

	// Root owned capability: namespace="family-room", subspace="*", path="/org", time=[1000, 5000], write.
	rootArea := CapabilityArea{
		Namespace:  "family-room",
		Subspace:   SubspaceAny,
		PathPrefix: "/org",
		NotBefore:  1000,
		NotAfter:   5000,
	}
	rootCap, err := NewOwnedCapability(nsPriv, alicePub, AccessWrite, rootArea)
	if err != nil {
		t.Fatalf("NewOwnedCapability: %v", err)
	}
	if err := rootCap.VerifyWithOptions(VerifyOptions{
		ExpectedKind:         NamespaceOwned,
		ExpectedNamespaceKey: nsPubHex,
	}); err != nil {
		t.Fatalf("rootCap verify failed: %v", err)
	}

	// Narrow 1: Alice -> Bob (narrow path to /org/eng, narrow time to [1500, 4000], narrow subspace to bobHex).
	bobArea := CapabilityArea{
		Namespace:  "family-room",
		Subspace:   bobHex,
		PathPrefix: "/org/eng",
		NotBefore:  1500,
		NotAfter:   4000,
	}
	bobCap, err := rootCap.Delegate(alicePriv, bobPub, bobArea, true)
	if err != nil {
		t.Fatalf("Alice -> Bob delegate: %v", err)
	}

	// Narrow 2: Bob -> Carol (narrow path to /org/eng/backend, narrow time to [2000, 3000]).
	carolArea := CapabilityArea{
		Namespace:  "family-room",
		Subspace:   bobHex,
		PathPrefix: "/org/eng/backend",
		NotBefore:  2000,
		NotAfter:   3000,
	}
	carolCap, err := bobCap.Delegate(bobPriv, carolPub, carolArea, true)
	if err != nil {
		t.Fatalf("Bob -> Carol delegate: %v", err)
	}

	// Verify strict-subset verification passes for the entire 2-hop chain.
	strictOpts := VerifyOptions{
		ExpectedKind:         NamespaceOwned,
		ExpectedNamespaceKey: nsPubHex,
		RequireStrictSubset:  true,
		NowMS:                2500,
		MaxFutureSkewMS:      DefaultFutureClockSkewMS,
	}
	if err := carolCap.VerifyWithOptions(strictOpts); err != nil {
		t.Fatalf("carolCap strict verify failed: %v", err)
	}

	// Authorized write inside Carol's narrowed area succeeds.
	payload := []byte("hello backend")
	digest := ComputePayloadDigest(payload)
	tok, err := SignAuthorisationToken(carolCap, carolPriv, "family-room", bobHex, "/org/eng/backend/msg1", 2500, digest, uint64(len(payload)))
	if err != nil {
		t.Fatalf("SignAuthorisationToken: %v", err)
	}
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/backend/msg1", 2500, digest, uint64(len(payload)), tok, strictOpts); err != nil {
		t.Fatalf("VerifyAuthorisedWrite valid: %v", err)
	}

	// Component-boundary path prefix trap: "/org/eng/backend" must NOT include "/org/eng/backend2".
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/backend2/msg", 2500, digest, uint64(len(payload)), tok, strictOpts); !errors.Is(err, ErrCapabilityOutOfScope) {
		t.Fatalf("expected ErrCapabilityOutOfScope for /org/eng/backend2, got %v", err)
	}

	// Out-of-prefix parent path "/org/eng/other" rejected.
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/other", 2500, digest, uint64(len(payload)), tok, strictOpts); !errors.Is(err, ErrCapabilityOutOfScope) {
		t.Fatalf("expected ErrCapabilityOutOfScope for sibling path, got %v", err)
	}

	// Wrong subspace rejected.
	if err := VerifyAuthorisedWrite("family-room", aliceHex, "/org/eng/backend/msg1", 2500, digest, uint64(len(payload)), tok, strictOpts); !errors.Is(err, ErrCapabilityOutOfScope) {
		t.Fatalf("expected ErrCapabilityOutOfScope for wrong subspace, got %v", err)
	}

	// Expired timestamp (3001 > 3000) and not-yet-valid timestamp (1999 < 2000) rejected.
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/backend/msg1", 3001, digest, uint64(len(payload)), tok, strictOpts); !errors.Is(err, ErrCapabilityExpired) {
		t.Fatalf("expected ErrCapabilityExpired for ts=3001, got %v", err)
	}
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/backend/msg1", 1999, digest, uint64(len(payload)), tok, strictOpts); !errors.Is(err, ErrCapabilityExpired) {
		t.Fatalf("expected ErrCapabilityExpired for ts=1999, got %v", err)
	}

	// Future clock skew safeguard: timestamp valid in capability but > now + skew is rejected.
	skewOpts := strictOpts
	skewOpts.NowMS = 2000
	skewOpts.MaxFutureSkewMS = 100 // allows up to 2100
	if err := VerifyAuthorisedWrite("family-room", bobHex, "/org/eng/backend/msg1", 2500, digest, uint64(len(payload)), tok, skewOpts); !errors.Is(err, ErrClockSkewFuture) {
		t.Fatalf("expected ErrClockSkewFuture, got %v", err)
	}

	// All widening delegation attempts must fail closed.
	wideningCases := []struct {
		name string
		area CapabilityArea
	}{
		{"wider_namespace", CapabilityArea{Namespace: "other-room", Subspace: bobHex, PathPrefix: "/org/eng", NotBefore: 2000, NotAfter: 3000}},
		{"wider_subspace_wildcard", CapabilityArea{Namespace: "family-room", Subspace: SubspaceAny, PathPrefix: "/org/eng/backend", NotBefore: 2000, NotAfter: 3000}},
		{"different_subspace", CapabilityArea{Namespace: "family-room", Subspace: aliceHex, PathPrefix: "/org/eng/backend", NotBefore: 2000, NotAfter: 3000}},
		{"shorter_path_prefix", CapabilityArea{Namespace: "family-room", Subspace: bobHex, PathPrefix: "/org", NotBefore: 2000, NotAfter: 3000}},
		{"string_prefix_trap", CapabilityArea{Namespace: "family-room", Subspace: bobHex, PathPrefix: "/org/engineering", NotBefore: 2000, NotAfter: 3000}},
		{"earlier_not_before", CapabilityArea{Namespace: "family-room", Subspace: bobHex, PathPrefix: "/org/eng/backend", NotBefore: 1499, NotAfter: 3000}},
		{"later_not_after", CapabilityArea{Namespace: "family-room", Subspace: bobHex, PathPrefix: "/org/eng/backend", NotBefore: 2000, NotAfter: 4001}},
		{"inverted_time_range", CapabilityArea{Namespace: "family-room", Subspace: bobHex, PathPrefix: "/org/eng/backend", NotBefore: 3001, NotAfter: 3000}},
	}
	for _, tc := range wideningCases {
		if _, err := bobCap.Delegate(bobPriv, carolPub, tc.area); err == nil {
			t.Fatalf("widening case %s unexpectedly succeeded", tc.name)
		}
	}

	// Equal-area delegation rejected when strictSubset=true.
	if _, err := bobCap.Delegate(bobPriv, carolPub, bobArea, true); !errors.Is(err, ErrCapabilityWidening) {
		t.Fatalf("expected ErrCapabilityWidening for equal area with strictSubset=true, got %v", err)
	}

	// Wrong delegator private key (Mallory trying to delegate Bob's capability) rejected.
	if _, err := bobCap.Delegate(malloryPriv, malloryPub, carolArea); !errors.Is(err, ErrCapabilityBadSig) {
		t.Fatalf("expected ErrCapabilityBadSig for unauthorized delegator, got %v", err)
	}

	// Forgery checks: mutate signed capability fields after creation -> Verify fails closed.
	forgedAccess := carolCap
	forgedAccess.Access = AccessRead
	if err := forgedAccess.Verify(); err == nil {
		t.Fatalf("expected mutated access mode to fail verification")
	}

	forgedArea := carolCap
	forgedArea.Delegations = append([]Delegation(nil), carolCap.Delegations...)
	forgedArea.Delegations[1].Area.PathPrefix = "/org"
	if err := forgedArea.Verify(); err == nil {
		t.Fatalf("expected tampered delegation area to fail verification")
	}

	// Read-only capability cannot authorize writes, and write capability cannot authorize reads.
	readCap, err := NewOwnedCapability(nsPriv, alicePub, AccessRead, rootArea)
	if err != nil {
		t.Fatalf("NewOwnedCapability read: %v", err)
	}
	if err := VerifyAuthorisedRead("family-room", bobHex, "/org/eng", 2000, readCap, VerifyOptions{ExpectedKind: NamespaceOwned, ExpectedNamespaceKey: nsPubHex}); err != nil {
		t.Fatalf("VerifyAuthorisedRead valid: %v", err)
	}
	if err := VerifyAuthorisedRead("family-room", bobHex, "/org/eng", 2000, rootCap, VerifyOptions{ExpectedKind: NamespaceOwned}); !errors.Is(err, ErrCapabilityAccess) {
		t.Fatalf("write cap must not authorize read, got %v", err)
	}
	if _, err := SignAuthorisationToken(readCap, alicePriv, "family-room", bobHex, "/org/eng", 2000, digest, uint64(len(payload))); !errors.Is(err, ErrCapabilityAccess) {
		t.Fatalf("read cap must not sign write token, got %v", err)
	}

	// Communal namespace & no-mixture rule.
	commCap, err := NewCommunalCapability("public-chat", alicePub, AccessWrite, "/posts", 100, 900)
	if err != nil {
		t.Fatalf("NewCommunalCapability: %v", err)
	}
	if err := commCap.VerifyWithOptions(VerifyOptions{ExpectedKind: NamespaceCommunal}); err != nil {
		t.Fatalf("communal cap verify failed: %v", err)
	}
	if err := commCap.VerifyWithOptions(VerifyOptions{ExpectedKind: NamespaceOwned}); !errors.Is(err, ErrCapabilityMixture) {
		t.Fatalf("expected ErrCapabilityMixture for communal cap in owned namespace, got %v", err)
	}
	if err := rootCap.VerifyWithOptions(VerifyOptions{ExpectedKind: NamespaceCommunal}); !errors.Is(err, ErrCapabilityMixture) {
		t.Fatalf("expected ErrCapabilityMixture for owned cap in communal namespace, got %v", err)
	}

	// Small-order Ed25519 key rejection.
	identityKeyHex := "0100000000000000000000000000000000000000000000000000000000000000"
	if _, err := DecodeEd25519PublicKeyHex(identityKeyHex); !errors.Is(err, ErrCapabilityBadSig) {
		t.Fatalf("expected small-order identity public key to be rejected, got %v", err)
	}
}

func TestMeadowcapWillowRoomPolicyIntegration(t *testing.T) {
	_, nsPriv := mustEd25519(t)
	alicePub, alicePriv := mustEd25519(t)
	bobPub, bobPriv := mustEd25519(t)
	nsPubHex := hex.EncodeToString(nsPriv.Public().(ed25519.PublicKey))
	aliceHex := hex.EncodeToString(alicePub)
	bobHex := hex.EncodeToString(bobPub)

	rm, err := NewWillowRoom("secure-room")
	if err != nil {
		t.Fatalf("NewWillowRoom: %v", err)
	}
	rm.Policy = &CapabilityPolicy{
		NamespaceKind:        NamespaceOwned,
		ExpectedNamespaceKey: nsPubHex,
	}

	rootCap, err := NewOwnedCapability(nsPriv, alicePub, AccessWrite, CapabilityArea{
		Namespace:  "secure-room",
		Subspace:   SubspaceAny,
		PathPrefix: "/chat",
		NotBefore:  1000,
		NotAfter:   5000,
	})
	if err != nil {
		t.Fatalf("NewOwnedCapability: %v", err)
	}
	bobCap, err := rootCap.Delegate(alicePriv, bobPub, CapabilityArea{
		Namespace:  "secure-room",
		Subspace:   bobHex,
		PathPrefix: "/chat/general",
		NotBefore:  1500,
		NotAfter:   3000,
	}, true)
	if err != nil {
		t.Fatalf("Delegate: %v", err)
	}

	// 1. Valid signed RoomEvent ingested cleanly.
	ev1, err := SignRoomEvent("secure-room", aliceHex, "human", map[string]any{
		"text":    "Welcome to secure room",
		"summary": "Welcome",
	}, nil, 2000, "/chat/general/1", rootCap, alicePriv)
	if err != nil {
		t.Fatalf("SignRoomEvent ev1: %v", err)
	}
	if !rm.IngestEvent(ev1) {
		t.Fatalf("expected valid signed ev1 to be ingested, rejected=%v", rm.Rejected)
	}

	// 2. Delegated Bob signed event under /chat/general ingested cleanly.
	ev2, err := SignRoomEvent("secure-room", bobHex, "human", map[string]any{
		"text":    "Hi from Bob",
		"summary": "Bob greeting",
	}, []string{ev1.EventID}, 2100, "/chat/general/2", bobCap, bobPriv)
	if err != nil {
		t.Fatalf("SignRoomEvent ev2: %v", err)
	}
	if !rm.IngestEvent(ev2) {
		t.Fatalf("expected valid delegated ev2 to be ingested, rejected=%v", rm.Rejected)
	}

	// 3. Unsigned event rejected fail-closed.
	unsignedEv, err := NewRoomEvent("secure-room", bobHex, "human", map[string]any{
		"text":    "Unsigned spoof",
		"summary": "Spoof",
	}, []string{ev2.EventID}, 2200)
	if err != nil {
		t.Fatalf("NewRoomEvent unsigned: %v", err)
	}
	if rm.IngestEvent(unsignedEv) {
		t.Fatalf("unsigned event must be rejected under CapabilityPolicy")
	}
	if _, bad := rm.Rejected[unsignedEv.EventID]; !bad {
		t.Fatalf("unsigned event should be recorded in Rejected")
	}

	// 4. Tampered text reusing Bob's old meadowcap token rejected fail-closed.
	tamperedPayload := cloneMap(ev2.Payload)
	tamperedPayload["text"] = "Tampered message!"
	tamperedEv, err := NewRoomEvent("secure-room", bobHex, "human", tamperedPayload, []string{ev1.EventID}, 2100)
	if err != nil {
		t.Fatalf("NewRoomEvent tampered: %v", err)
	}
	if rm.IngestEvent(tamperedEv) {
		t.Fatalf("tampered event reusing valid token must be rejected")
	}
}

func TestWillowPrefixPruningAndCRDTConvergence(t *testing.T) {
	mustEntry := func(sub, path string, ts int64, body string) WillowEntry {
		t.Helper()
		e, err := NewWillowEntry("ns-1", sub, path, ts, []byte(body))
		if err != nil {
			t.Fatalf("NewWillowEntry(%s,%s,%d): %v", sub, path, ts, err)
		}
		return e
	}
	mustTomb := func(sub, path string, ts int64) WillowEntry {
		t.Helper()
		e, err := NewPruneTombstone("ns-1", sub, path, ts)
		if err != nil {
			t.Fatalf("NewPruneTombstone(%s,%s,%d): %v", sub, path, ts, err)
		}
		return e
	}

	// Build a rich dataset: overwrites, nested paths, prefix tombstones, newer writes
	// after tombstones, string-prefix traps (/spam vs /spammer), equal-timestamp ties,
	// and multiple subspaces.
	dataset := []WillowEntry{
		mustEntry("alice", "/chat/spam/1", 100, "old spam 1"),
		mustEntry("alice", "/chat/spam/nested/2", 150, "old nested spam 2"),
		mustEntry("alice", "/chat/spam/3", 250, "fresh post after prune"),
		mustTomb("alice", "/chat/spam", 200),
		mustEntry("alice", "/chat/spammer/keep", 100, "component boundary trap must survive"),
		mustEntry("bob", "/chat/spam/1", 100, "bob subspace must never be pruned by alice"),
		mustEntry("alice", "/docs/readme", 300, "version A"),
		mustEntry("alice", "/docs/readme", 300, "version B (tie-break by digest)"),
		mustEntry("alice", "/docs/readme", 299, "stale older version"),
		mustEntry("alice", "/tmp/a/b/c", 50, "temp file"),
		mustEntry("alice", "/tmp", 120, "newer non-tombstone prefix entry also prunes /tmp/a/b/c"),
	}

	// Deterministic reference replica.
	ref, err := NewPrefixStore("ns-1", nil)
	if err != nil {
		t.Fatalf("NewPrefixStore: %v", err)
	}
	for _, e := range dataset {
		if _, _, err := ref.Insert(e); err != nil {
			t.Fatalf("Insert ref: %v", err)
		}
	}

	// Verify exact surviving live entries.
	live := ref.LiveEntries()
	livePaths := make(map[string]string, len(live))
	for _, e := range live {
		livePaths[e.Subspace+":"+e.Path] = string(e.Payload)
	}
	if _, exists := livePaths["alice:/chat/spam/1"]; exists {
		t.Fatalf("alice:/chat/spam/1 (ts=100) should have been pruned by tombstone at ts=200")
	}
	if _, exists := livePaths["alice:/chat/spam/nested/2"]; exists {
		t.Fatalf("alice:/chat/spam/nested/2 (ts=150) should have been pruned by tombstone at ts=200")
	}
	if _, exists := livePaths["alice:/tmp/a/b/c"]; exists {
		t.Fatalf("alice:/tmp/a/b/c (ts=50) should have been pruned by /tmp (ts=120)")
	}
	if livePaths["alice:/chat/spam/3"] != "fresh post after prune" {
		t.Fatalf("alice:/chat/spam/3 (ts=250) must survive tombstone at ts=200")
	}
	if livePaths["alice:/chat/spammer/keep"] != "component boundary trap must survive" {
		t.Fatalf("alice:/chat/spammer/keep must survive /chat/spam prune")
	}
	if livePaths["bob:/chat/spam/1"] != "bob subspace must never be pruned by alice" {
		t.Fatalf("bob subspace entry must survive alice's prune")
	}
	if livePaths["alice:/tmp"] != "newer non-tombstone prefix entry also prunes /tmp/a/b/c" {
		t.Fatalf("alice:/tmp entry must survive")
	}

	// Test 25 random shuffled arrival orders -> every single replica MUST converge to identical Digest().
	refDigest := ref.Digest()
	rng := rand.New(rand.NewSource(42))
	for trial := 0; trial < 25; trial++ {
		perm := append([]WillowEntry(nil), dataset...)
		rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		// Also duplicate random entries to prove idempotence on arrival.
		perm = append(perm, perm[0], perm[len(perm)-1])

		replica, err := NewPrefixStore("ns-1", nil)
		if err != nil {
			t.Fatalf("NewPrefixStore trial %d: %v", trial, err)
		}
		for _, e := range perm {
			if _, _, err := replica.Insert(e); err != nil {
				t.Fatalf("Insert trial %d: %v", trial, err)
			}
		}
		if replica.Digest() != refDigest {
			t.Fatalf("trial %d diverged: got digest %s, want %s", trial, replica.Digest(), refDigest)
		}
	}

	// Verify CRDT semi-lattice Join laws: associativity, commutativity, idempotence.
	sA, _ := NewPrefixStore("ns-1", nil)
	sB, _ := NewPrefixStore("ns-1", nil)
	sC, _ := NewPrefixStore("ns-1", nil)
	for i, e := range dataset {
		switch i % 3 {
		case 0:
			_, _, _ = sA.Insert(e)
		case 1:
			_, _, _ = sB.Insert(e)
		default:
			_, _, _ = sC.Insert(e)
		}
	}

	ab, err := sA.Join(sB)
	if err != nil {
		t.Fatalf("Join(A,B): %v", err)
	}
	ba, err := sB.Join(sA)
	if err != nil {
		t.Fatalf("Join(B,A): %v", err)
	}
	if ab.Digest() != ba.Digest() {
		t.Fatalf("Join not commutative: AB=%s BA=%s", ab.Digest(), ba.Digest())
	}

	abThenC, _ := ab.Join(sC)
	bc, _ := sB.Join(sC)
	aThenBC, _ := sA.Join(bc)
	if abThenC.Digest() != aThenBC.Digest() || abThenC.Digest() != refDigest {
		t.Fatalf("Join not associative: (AB)C=%s A(BC)=%s ref=%s", abThenC.Digest(), aThenBC.Digest(), refDigest)
	}

	aa, _ := sA.Join(sA)
	if aa.Digest() != sA.Digest() {
		t.Fatalf("Join not idempotent: AA=%s A=%s", aa.Digest(), sA.Digest())
	}
}

func TestKeyhiveCausalE2EERevocationAndRekey(t *testing.T) {
	alice, err := NewDeviceIdentity("alice-laptop")
	if err != nil {
		t.Fatalf("alice identity: %v", err)
	}
	bob, err := NewDeviceIdentity("bob-phone")
	if err != nil {
		t.Fatalf("bob identity: %v", err)
	}
	carol, err := NewDeviceIdentity("carol-tablet")
	if err != nil {
		t.Fatalf("carol identity: %v", err)
	}
	mallory, err := NewDeviceIdentity("mallory")
	if err != nil {
		t.Fatalf("mallory identity: %v", err)
	}

	// Tampered DeviceBundle (swapped X25519 key) must fail self-signature verification.
	badBundle := bob.Bundle()
	badBundle.BoxPubHex = mallory.Bundle().BoxPubHex
	if err := badBundle.Verify(); !errors.Is(err, ErrE2EEInvalidBundle) {
		t.Fatalf("expected ErrE2EEInvalidBundle for swapped X25519 key, got %v", err)
	}

	// Epoch 1: Alice creates room and encrypts E1 & blob B1.
	aliceGroup, err := NewCausalKeyGroup("family-vault", alice)
	if err != nil {
		t.Fatalf("NewCausalKeyGroup: %v", err)
	}
	ev1, err := NewRoomEvent("family-vault", "alice", "human", map[string]any{
		"text":    "Epoch 1 secret: bank vault combo 42-13-99",
		"summary": "Epoch 1 note",
	}, nil, 1000)
	if err != nil {
		t.Fatalf("NewRoomEvent ev1: %v", err)
	}
	encEv1, err := aliceGroup.EncryptRoomEvent(ev1)
	if err != nil {
		t.Fatalf("EncryptRoomEvent ev1: %v", err)
	}
	encBlob1, err := aliceGroup.EncryptBlob("blob-1", nil, []byte("secret-photo-bytes-epoch-1"))
	if err != nil {
		t.Fatalf("EncryptBlob blob1: %v", err)
	}

	// Assert zero plaintext metadata leak in wire JSON of EncryptedWillowObject.
	encJSON, _ := json.Marshal(encEv1)
	for _, secretStr := range []string{"family-vault", "alice", "Epoch 1", "42-13-99"} {
		if strings.Contains(string(encJSON), secretStr) {
			t.Fatalf("EncryptedWillowObject leaked plaintext %q in JSON: %s", secretStr, string(encJSON))
		}
	}

	// Epoch 2: Alice adds Bob WITH historical causal predecessor keys.
	trAddBob, err := aliceGroup.AddMember(bob.Bundle(), true)
	if err != nil {
		t.Fatalf("AddMember(bob): %v", err)
	}
	bobGroup, err := JoinCausalKeyGroup("family-vault", bob, aliceGroup.History)
	if err != nil {
		t.Fatalf("JoinCausalKeyGroup(bob): %v", err)
	}

	// Bob decrypts Epoch 1 event & blob via causal predecessor keys!
	decEv1Bob, err := bobGroup.DecryptRoomEvent(encEv1)
	if err != nil || decEv1Bob.EventID != ev1.EventID {
		t.Fatalf("Bob failed to decrypt Epoch 1 event: err=%v", err)
	}
	decBlob1Bob, err := bobGroup.DecryptBlob(encBlob1)
	if err != nil || string(decBlob1Bob) != "secret-photo-bytes-epoch-1" {
		t.Fatalf("Bob failed to decrypt Epoch 1 blob: err=%v", err)
	}

	// Bob encrypts Epoch 2 event; Alice decrypts it.
	ev2, err := NewRoomEvent("family-vault", "bob", "human", map[string]any{
		"text":    "Epoch 2 from Bob",
		"summary": "Bob epoch 2",
	}, []string{ev1.EventID}, 2000)
	if err != nil {
		t.Fatalf("NewRoomEvent ev2: %v", err)
	}
	encEv2, err := bobGroup.EncryptRoomEvent(ev2)
	if err != nil {
		t.Fatalf("bob EncryptRoomEvent ev2: %v", err)
	}
	decEv2Alice, err := aliceGroup.DecryptRoomEvent(encEv2)
	if err != nil || decEv2Alice.EventID != ev2.EventID {
		t.Fatalf("Alice failed to decrypt Bob's Epoch 2 event: err=%v", err)
	}

	// Epoch 3: Alice adds Carol WITHOUT historical keys (forward-only).
	trAddCarol, err := aliceGroup.AddMember(carol.Bundle(), false)
	if err != nil {
		t.Fatalf("AddMember(carol): %v", err)
	}
	if err := bobGroup.ApplyTransition(trAddCarol); err != nil {
		t.Fatalf("bob ApplyTransition(add carol): %v", err)
	}
	carolGroup, err := JoinCausalKeyGroup("family-vault", carol, aliceGroup.History)
	if err != nil {
		t.Fatalf("JoinCausalKeyGroup(carol): %v", err)
	}
	// Carol cannot decrypt Epoch 1 or Epoch 2 because grantHistory=false.
	if _, err := carolGroup.DecryptRoomEvent(encEv1); !errors.Is(err, ErrE2EEUnauthorizedEpoch) {
		t.Fatalf("Carol must not decrypt pre-join Epoch 1, got %v", err)
	}

	// Epoch 4: Alice REVOKES Bob -> immediate fresh-entropy epoch rekey!
	trRevokeBob, err := aliceGroup.RevokeMember(bob.DeviceID)
	if err != nil {
		t.Fatalf("RevokeMember(bob): %v", err)
	}
	if trRevokeBob.Epoch != 4 || trAddBob.Epoch != 2 {
		t.Fatalf("unexpected epoch numbers: addBob=%d revokeBob=%d", trAddBob.Epoch, trRevokeBob.Epoch)
	}
	if err := carolGroup.ApplyTransition(trRevokeBob); err != nil {
		t.Fatalf("carol ApplyTransition(revoke bob): %v", err)
	}
	// Even when Bob receives and applies trRevokeBob, Bob gets NO epoch 4 key.
	if err := bobGroup.ApplyTransition(trRevokeBob); err != nil {
		t.Fatalf("bob ApplyTransition(revoke bob): %v", err)
	}

	// Alice encrypts Epoch 4 event & blob AFTER revoking Bob.
	ev4, err := NewRoomEvent("family-vault", "alice", "human", map[string]any{
		"text":    "Post-revocation Epoch 4 secret: new Wi-Fi password",
		"summary": "Post-revoke update",
	}, []string{ev2.EventID}, 4000)
	if err != nil {
		t.Fatalf("NewRoomEvent ev4: %v", err)
	}
	encEv4, err := aliceGroup.EncryptRoomEvent(ev4)
	if err != nil {
		t.Fatalf("Alice EncryptRoomEvent ev4: %v", err)
	}
	encBlob4, err := aliceGroup.EncryptBlob("blob-4", []string{ev2.EventID}, []byte("post-revocation-blob-data"))
	if err != nil {
		t.Fatalf("Alice EncryptBlob blob4: %v", err)
	}

	// Active member Carol decrypts Epoch 4 event & blob cleanly.
	decEv4Carol, err := carolGroup.DecryptRoomEvent(encEv4)
	if err != nil || decEv4Carol.EventID != ev4.EventID {
		t.Fatalf("Carol failed to decrypt post-revocation Epoch 4 event: err=%v", err)
	}
	decBlob4Carol, err := carolGroup.DecryptBlob(encBlob4)
	if err != nil || string(decBlob4Carol) != "post-revocation-blob-data" {
		t.Fatalf("Carol failed to decrypt post-revocation Epoch 4 blob: err=%v", err)
	}

	// Revoked device Bob CANNOT decrypt Epoch 4 event or blob!
	if _, err := bobGroup.DecryptRoomEvent(encEv4); !errors.Is(err, ErrE2EEUnauthorizedEpoch) {
		t.Fatalf("revoked Bob MUST fail to decrypt Epoch 4 event, got %v", err)
	}
	if _, err := bobGroup.DecryptBlob(encBlob4); !errors.Is(err, ErrE2EEUnauthorizedEpoch) {
		t.Fatalf("revoked Bob MUST fail to decrypt Epoch 4 blob, got %v", err)
	}
	// Revoked Bob cannot encrypt new Epoch 4 events or forge a transition.
	if _, err := bobGroup.EncryptRoomEvent(ev4); !errors.Is(err, ErrE2EERevokedDevice) {
		t.Fatalf("revoked Bob MUST fail to encrypt at Epoch 4, got %v", err)
	}
	if _, err := bobGroup.Rekey(); !errors.Is(err, ErrE2EERevokedDevice) {
		t.Fatalf("revoked Bob MUST fail to rekey, got %v", err)
	}

	// Even if Bob attempts to brute-substitute his old Epoch 3 secret as Epoch 4, AEAD fails closed!
	sec3, err := bobGroup.EpochSecret(3)
	if err != nil {
		t.Fatalf("Bob should still have old epoch 3 secret: %v", err)
	}
	forgedBobGroup := *bobGroup
	forgedBobGroup.epochSecrets = map[uint64][]byte{4: sec3}
	if _, err := forgedBobGroup.DecryptRoomEvent(encEv4); !errors.Is(err, ErrE2EEDecryptFailed) {
		t.Fatalf("old epoch secret MUST fail AEAD on post-rekey ciphertext, got %v", err)
	}

	// Explicit PCS Rekey advances to Epoch 5 across remaining active members.
	trRekey, err := carolGroup.Rekey()
	if err != nil {
		t.Fatalf("Carol Rekey: %v", err)
	}
	if err := aliceGroup.ApplyTransition(trRekey); err != nil {
		t.Fatalf("Alice ApplyTransition(rekey): %v", err)
	}
	if aliceGroup.Epoch != 5 || carolGroup.Epoch != 5 {
		t.Fatalf("expected epoch 5 after PCS rekey, got alice=%d carol=%d", aliceGroup.Epoch, carolGroup.Epoch)
	}

	// Ciphertext tamper rejection on EncryptedWillowObject.
	tampered := *encEv4
	ctBytes, _ := base64.StdEncoding.DecodeString(tampered.CiphertextB64)
	ctBytes[0] ^= 0x01
	tampered.CiphertextB64 = base64.StdEncoding.EncodeToString(ctBytes)
	if _, err := carolGroup.DecryptRoomEvent(&tampered); !errors.Is(err, ErrE2EEDecryptFailed) {
		t.Fatalf("expected ErrE2EEDecryptFailed for tampered ciphertext, got %v", err)
	}
}

func TestOpaqueWireChunked4MiBRoundTripTamperAndRelay(t *testing.T) {
	// 1. Direct opaque wire nonce, AAD, mailbox tag, and bucket helpers.
	var baseNonce [OpaqueNonceSize]byte
	for i := range baseNonce {
		baseNonce[i] = byte(i + 1)
	}
	n0 := DeriveChunkNonce(baseNonce, 0)
	if n0 != baseNonce {
		t.Fatalf("chunk 0 nonce must equal baseNonce")
	}
	n5 := DeriveChunkNonce(baseNonce, 5)
	if binary.BigEndian.Uint32(n5[8:12]) != (binary.BigEndian.Uint32(baseNonce[8:12]) ^ 5) {
		t.Fatalf("chunk 5 nonce XOR mismatch")
	}
	if string(WillowMediaChunkAAD("file-abc", 2, true)) != "willow-frame-v1|media|file-abc|chunk|2|final=1" {
		t.Fatalf("WillowMediaChunkAAD mismatch: %q", string(WillowMediaChunkAAD("file-abc", 2, true)))
	}
	secret32 := bytes.Repeat([]byte{0x42}, 32)
	wantMac := hmac.New(sha256.New, secret32)
	wantMac.Write([]byte("willow-mailbox-v1:7"))
	if got := DeriveOpaqueMailboxID(secret32, 7); got != hex.EncodeToString(wantMac.Sum(nil)) {
		t.Fatalf("DeriveOpaqueMailboxID mismatch: got=%s", got)
	}
	padded, bsize := PadOpaqueBucket([]byte("tiny"))
	if bsize != OpaqueBucketSmall || len(padded) != OpaqueBucketSmall {
		t.Fatalf("expected 4 KiB bucket, got %d", bsize)
	}
	unpadded, err := UnpadOpaqueBucket(padded)
	if err != nil || string(unpadded) != "tiny" {
		t.Fatalf("UnpadOpaqueBucket failed: %q err=%v", string(unpadded), err)
	}

	// 2. Setup Alice, Carol (active), and Bob (revoked at epoch 4).
	alice, _ := NewDeviceIdentity("alice")
	bob, _ := NewDeviceIdentity("bob")
	carol, _ := NewDeviceIdentity("carol")
	aliceGroup, err := NewCausalKeyGroup("private-room-secret", alice)
	if err != nil {
		t.Fatalf("NewCausalKeyGroup: %v", err)
	}
	_, _ = aliceGroup.AddMember(bob.Bundle(), true)
	_, _ = aliceGroup.AddMember(carol.Bundle(), true)
	bobGroup, _ := JoinCausalKeyGroup("private-room-secret", bob, aliceGroup.History)
	carolGroup, _ := JoinCausalKeyGroup("private-room-secret", carol, aliceGroup.History)
	trRevoke, err := aliceGroup.RevokeMember(bob.DeviceID)
	if err != nil {
		t.Fatalf("RevokeMember: %v", err)
	}
	_ = carolGroup.ApplyTransition(trRevoke)
	_ = bobGroup.ApplyTransition(trRevoke)

	// 3. Full 4 MiB+ chunked binary stream round-trip (9.5 MiB -> 3 chunks: 4 MiB, 4 MiB, 1.5 MiB).
	bigSize := 2*OpaqueMaxChunkBytes + OpaqueMaxChunkBytes/2 + 137
	bigPayload := make([]byte, bigSize)
	for i := range bigPayload {
		bigPayload[i] = byte((i*31 + 17) & 0xff)
	}
	frames, err := SealOpaqueStream(aliceGroup, bigPayload, nil)
	if err != nil {
		t.Fatalf("SealOpaqueStream 9.5 MiB: %v", err)
	}
	if len(frames) != 3 {
		t.Fatalf("expected 3 chunks for 9.5 MiB payload at 4 MiB max chunk, got %d", len(frames))
	}

	// Marshal -> Unmarshal every frame and assert strict <= OpaqueMaxWireFrameBytes cap.
	roundTripped := make([]OpaqueFrame, len(frames))
	for i, f := range frames {
		wire, err := f.MarshalBinary()
		if err != nil {
			t.Fatalf("MarshalBinary chunk %d: %v", i, err)
		}
		if len(wire) > OpaqueMaxWireFrameBytes {
			t.Fatalf("chunk %d wire size %d exceeds max %d", i, len(wire), OpaqueMaxWireFrameBytes)
		}
		if string(wire[0:4]) != "WLF1" {
			t.Fatalf("chunk %d unexpected magic %q", i, string(wire[0:4]))
		}
		parsed, err := UnmarshalOpaqueFrame(wire)
		if err != nil {
			t.Fatalf("UnmarshalOpaqueFrame chunk %d: %v", i, err)
		}
		roundTripped[i] = parsed
	}
	opened, err := OpenOpaqueStream(carolGroup, roundTripped)
	if err != nil {
		t.Fatalf("OpenOpaqueStream 9.5 MiB: %v", err)
	}
	if !bytes.Equal(opened, bigPayload) {
		t.Fatalf("9.5 MiB round-trip payload mismatch (len got=%d want=%d)", len(opened), len(bigPayload))
	}

	// Revoked Bob cannot open the 9.5 MiB stream!
	if _, err := OpenOpaqueStream(bobGroup, roundTripped); !errors.Is(err, ErrE2EEUnauthorizedEpoch) {
		t.Fatalf("revoked Bob must fail OpenOpaqueStream, got %v", err)
	}

	// 4. Exhaustive tamper, reorder, truncation, splice, and oversize rejection.
	// 4a. Truncation (drop final chunk).
	if _, err := OpenOpaqueStream(carolGroup, roundTripped[:2]); !errors.Is(err, ErrOpaqueStreamBroken) {
		t.Fatalf("truncated stream must fail with ErrOpaqueStreamBroken, got %v", err)
	}
	// 4b. Reorder chunks.
	reordered := []OpaqueFrame{roundTripped[1], roundTripped[0], roundTripped[2]}
	if _, err := OpenOpaqueStream(carolGroup, reordered); !errors.Is(err, ErrOpaqueStreamBroken) {
		t.Fatalf("reordered stream must fail with ErrOpaqueStreamBroken, got %v", err)
	}
	// 4c. Flip 1 bit in ciphertext of chunk 1.
	badCT := make([]OpaqueFrame, len(roundTripped))
	copy(badCT, roundTripped)
	badCT[1].Ciphertext = append([]byte(nil), roundTripped[1].Ciphertext...)
	badCT[1].Ciphertext[len(badCT[1].Ciphertext)/2] ^= 0x80
	if _, err := OpenOpaqueStream(carolGroup, badCT); !errors.Is(err, ErrOpaqueAuthFailed) {
		t.Fatalf("tampered ciphertext must fail with ErrOpaqueAuthFailed, got %v", err)
	}
	// 4d. Flip 1 bit in GCM tag of chunk 2.
	badTag := make([]OpaqueFrame, len(roundTripped))
	copy(badTag, roundTripped)
	badTag[2].Ciphertext = append([]byte(nil), roundTripped[2].Ciphertext...)
	badTag[2].Ciphertext[len(badTag[2].Ciphertext)-1] ^= 0x01
	if _, err := OpenOpaqueStream(carolGroup, badTag); !errors.Is(err, ErrOpaqueAuthFailed) {
		t.Fatalf("tampered GCM tag must fail with ErrOpaqueAuthFailed, got %v", err)
	}
	// 4e. Header AAD tamper: mutate Final flag on chunk 0 -> fails closed.
	badWire, _ := roundTripped[0].MarshalBinary()
	badWire[5] ^= OpaqueFlagFinal
	tamperedF0, err := UnmarshalOpaqueFrame(badWire)
	if err != nil {
		t.Fatalf("Unmarshal tampered flag frame: %v", err)
	}
	if _, err := OpenOpaqueStream(carolGroup, []OpaqueFrame{tamperedF0}); !errors.Is(err, ErrOpaqueAuthFailed) {
		t.Fatalf("tampered Final flag in header AAD must fail with ErrOpaqueAuthFailed, got %v", err)
	}
	// 4f. Reserved byte non-zero rejected on unmarshal.
	badRes, _ := roundTripped[0].MarshalBinary()
	badRes[6] = 0x01
	if _, err := UnmarshalOpaqueFrame(badRes); !errors.Is(err, ErrOpaqueFrameInvalid) {
		t.Fatalf("non-zero reserved byte must fail unmarshal, got %v", err)
	}
	// 4g. Oversize chunk > 4 MiB rejected.
	if _, err := SealOpaqueStream(aliceGroup, []byte("x"), &OpaqueSealOptions{ChunkSize: OpaqueMaxChunkBytes + 1}); !errors.Is(err, ErrOpaqueFrameTooLarge) {
		t.Fatalf("chunk size > 4 MiB must fail with ErrOpaqueFrameTooLarge, got %v", err)
	}

	// 5. End-to-End Opaque HTTP Relay round-trip with zero metadata leak!
	relay := NewMemoryOpaqueRelay()
	srv := httptest.NewServer(NewOpaqueRelayHTTPHandler(relay))
	defer srv.Close()

	client, err := NewOpaqueHTTPTransport(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewOpaqueHTTPTransport: %v", err)
	}

	secretEvent, err := NewRoomEvent("private-room-secret", "alice-personal-device", "human", map[string]any{
		"text":    "Sensitive private note: vault code 987654321",
		"summary": "Private vault note",
	}, nil, 5555)
	if err != nil {
		t.Fatalf("NewRoomEvent secretEvent: %v", err)
	}
	evFrames, err := SealRoomEventFrames(aliceGroup, secretEvent, nil)
	if err != nil {
		t.Fatalf("SealRoomEventFrames: %v", err)
	}

	ctx := context.Background()
	keys, err := PushOpaqueStream(ctx, client, evFrames)
	if err != nil {
		t.Fatalf("PushOpaqueStream: %v", err)
	}

	// Verify the dumb relay holds ZERO plaintext metadata!
	rawRelayDump := string(relay.RawStoredBytes())
	for _, sensitive := range []string{
		"private-room-secret",
		"alice-personal-device",
		"Private vault note",
		"987654321",
		secretEvent.EventID,
	} {
		if strings.Contains(rawRelayDump, sensitive) {
			t.Fatalf("dumb opaque relay leaked plaintext %q!", sensitive)
		}
	}

	// Carol lists and pulls from the opaque mailbox over HTTP, opens, and ingests into WillowRoom.
	roomTag, err := carolGroup.OpaqueRoomTag(carolGroup.Epoch)
	if err != nil {
		t.Fatalf("OpaqueRoomTag: %v", err)
	}
	mboxHex := hex.EncodeToString(roomTag[:])
	listed, err := client.List(ctx, mboxHex)
	if err != nil || len(listed) != len(keys) {
		t.Fatalf("List opaque mailbox: keys=%v err=%v", listed, err)
	}
	pulledFrames, err := PullOpaqueStream(ctx, client, mboxHex, listed)
	if err != nil {
		t.Fatalf("PullOpaqueStream: %v", err)
	}
	carolEv, err := OpenRoomEventFrames(carolGroup, pulledFrames)
	if err != nil {
		t.Fatalf("OpenRoomEventFrames: %v", err)
	}
	if carolEv.EventID != secretEvent.EventID {
		t.Fatalf("event ID mismatch after opaque relay sync: got=%s want=%s", carolEv.EventID, secretEvent.EventID)
	}
	carolRoom, _ := NewWillowRoom("private-room-secret")
	aliceRoom, _ := NewWillowRoom("private-room-secret")
	if !aliceRoom.IngestEvent(secretEvent) || !carolRoom.IngestEvent(carolEv) {
		t.Fatalf("failed to ingest synced event into WillowRoom")
	}
	if aliceRoom.Digest() != carolRoom.Digest() {
		t.Fatalf("WillowRoom digest mismatch after opaque relay sync")
	}

	// Oversized HTTP PUT (> OpaqueMaxWireFrameBytes) rejected with HTTP 413.
	oversized := make([]byte, OpaqueMaxWireFrameBytes+16)
	putReq, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/v1/mailbox/%s/objects/too-big", srv.URL, mboxHex), bytes.NewReader(oversized))
	putResp, err := srv.Client().Do(putReq)
	if err != nil {
		t.Fatalf("oversized PUT request error: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected HTTP 413 for oversized opaque frame, got %d", putResp.StatusCode)
	}
}

func TestMeadowcapSpliceDepthAndModerationPrune(t *testing.T) {
	_, nsPriv := mustEd25519(t)
	alicePub, alicePriv := mustEd25519(t)
	bobPub, bobPriv := mustEd25519(t)
	carolPub, _ := mustEd25519(t)
	nsPubHex := hex.EncodeToString(nsPriv.Public().(ed25519.PublicKey))
	aliceHex := hex.EncodeToString(alicePub)

	// Build two distinct root capabilities for Alice in the same namespace with different time windows.
	capA, err := NewOwnedCapability(nsPriv, alicePub, AccessWrite, CapabilityArea{
		Namespace: "mod-room", Subspace: SubspaceAny, PathPrefix: "/forum", NotBefore: 1000, NotAfter: 5000,
	})
	if err != nil {
		t.Fatalf("capA: %v", err)
	}
	capB, err := NewOwnedCapability(nsPriv, alicePub, AccessWrite, CapabilityArea{
		Namespace: "mod-room", Subspace: SubspaceAny, PathPrefix: "/forum", NotBefore: 1000, NotAfter: 4000,
	})
	if err != nil {
		t.Fatalf("capB: %v", err)
	}

	delA, err := capA.Delegate(alicePriv, bobPub, CapabilityArea{
		Namespace: "mod-room", Subspace: aliceHex, PathPrefix: "/forum/post", NotBefore: 1100, NotAfter: 3000,
	}, true)
	if err != nil {
		t.Fatalf("delA: %v", err)
	}

	// Splice attack: graft delA's delegation step onto capB -> must fail closed because chainHash differs!
	spliced := capB
	spliced.Delegations = append([]Delegation(nil), delA.Delegations...)
	if err := spliced.Verify(); !errors.Is(err, ErrCapabilityBadSig) {
		t.Fatalf("spliced delegation chain must fail with ErrCapabilityBadSig, got %v", err)
	}

	// Depth limit enforcement (> MaxDelegationDepth rejected).
	curCap := capA
	curPriv := alicePriv
	for i := 0; i < MaxDelegationDepth; i++ {
		nextPub, nextPriv := mustEd25519(t)
		curCap, err = curCap.Delegate(curPriv, nextPub, CapabilityArea{
			Namespace: "mod-room", Subspace: SubspaceAny, PathPrefix: "/forum", NotBefore: 1000 + int64(i+1), NotAfter: 5000,
		}, true)
		if err != nil {
			t.Fatalf("delegate depth %d: %v", i+1, err)
		}
		curPriv = nextPriv
	}
	if _, err := curCap.Delegate(curPriv, carolPub, CapabilityArea{
		Namespace: "mod-room", Subspace: SubspaceAny, PathPrefix: "/forum", NotBefore: 1050, NotAfter: 5000,
	}, true); !errors.Is(err, ErrCapabilityInvalid) {
		t.Fatalf("expected ErrCapabilityInvalid at MaxDelegationDepth+1, got %v", err)
	}

	// Willow Meadowcap §11 Moderation Move inside PrefixStore:
	// Owner grants Alfie (bob) a 1-week write cap [1000, 2000] on bob's subspace;
	// Alfie posts abusive comment at ts=1500; Owner prunes /forum/comments at ts=3000.
	bobHex := hex.EncodeToString(bobPub)
	policy := &CapabilityPolicy{
		NamespaceKind:        NamespaceOwned,
		ExpectedNamespaceKey: nsPubHex,
	}
	store, err := NewPrefixStore("mod-room", policy)
	if err != nil {
		t.Fatalf("NewPrefixStore: %v", err)
	}
	ownerCap, err := NewOwnedCapability(nsPriv, alicePub, AccessWrite, CapabilityArea{
		Namespace: "mod-room", Subspace: SubspaceAny, PathPrefix: "", NotBefore: 0, NotAfter: TimeUnbounded,
	})
	if err != nil {
		t.Fatalf("ownerCap: %v", err)
	}
	alfieCap, err := ownerCap.Delegate(alicePriv, bobPub, CapabilityArea{
		Namespace: "mod-room", Subspace: bobHex, PathPrefix: "/forum/comments", NotBefore: 1000, NotAfter: 2000,
	}, true)
	if err != nil {
		t.Fatalf("alfieCap: %v", err)
	}

	abusive, _ := NewWillowEntry("mod-room", bobHex, "/forum/comments/bad-1", 1500, []byte("abusive spam"))
	// Unsigned insert into policy-protected PrefixStore must fail closed!
	if _, _, err := store.Insert(abusive); !errors.Is(err, ErrCapabilityInvalid) {
		t.Fatalf("unsigned PrefixStore insert must fail closed, got %v", err)
	}
	signedAbusive, err := abusive.Sign(alfieCap, bobPriv)
	if err != nil {
		t.Fatalf("Sign abusive: %v", err)
	}
	if ok, _, err := store.Insert(signedAbusive); err != nil || !ok {
		t.Fatalf("valid Alfie insert failed: ok=%v err=%v", ok, err)
	}

	// Owner issues moderation prune tombstone at ts=3000 (> Alfie's cap expiry 2000).
	modTomb, _ := NewPruneTombstone("mod-room", bobHex, "/forum/comments", 3000)
	signedModTomb, err := modTomb.Sign(ownerCap, alicePriv)
	if err != nil {
		t.Fatalf("Sign modTomb: %v", err)
	}
	ok, pruned, err := store.Insert(signedModTomb)
	if err != nil || !ok || pruned != 1 {
		t.Fatalf("owner moderation prune failed: ok=%v pruned=%d err=%v", ok, pruned, err)
	}
	if len(store.LiveEntries()) != 0 {
		t.Fatalf("expected 0 live entries after moderation prune, got %d", len(store.LiveEntries()))
	}
	// Alfie tries to write at ts=3001 to override moderation -> blocked by expired capability!
	evade, _ := NewWillowEntry("mod-room", bobHex, "/forum/comments/evade", 3001, []byte("evasion"))
	if _, err := evade.Sign(alfieCap, bobPriv); !errors.Is(err, ErrCapabilityExpired) {
		t.Fatalf("expected ErrCapabilityExpired for Alfie evasion write, got %v", err)
	}
}

func TestKeyhiveForgedTransitionRejection(t *testing.T) {
	alice, _ := NewDeviceIdentity("alice")
	bob, _ := NewDeviceIdentity("bob")
	mallory, _ := NewDeviceIdentity("mallory")

	aliceGroup, err := NewCausalKeyGroup("audit-room", alice)
	if err != nil {
		t.Fatalf("NewCausalKeyGroup: %v", err)
	}
	trAddBob, err := aliceGroup.AddMember(bob.Bundle(), false)
	if err != nil {
		t.Fatalf("AddMember(bob): %v", err)
	}
	bobGroup, err := JoinCausalKeyGroup("audit-room", bob, aliceGroup.History)
	if err != nil {
		t.Fatalf("JoinCausalKeyGroup(bob): %v", err)
	}
	_ = trAddBob

	// 1. Mallory (non-member) forges a Rekey transition -> ApplyTransition fails closed.
	forged := &EpochTransition{
		ActorDeviceID: mallory.DeviceID,
		Epoch:         aliceGroup.Epoch + 1,
		Kind:          TransitionRekey,
		PrevHash:      aliceGroup.LastHash,
		RoomID:        "audit-room",
		WrappedKeys:   []WrappedEpochKey{},
	}
	sb, _ := forged.canonicalBodyBytes()
	forged.Signature = hex.EncodeToString(ed25519.Sign(mallory.SignPriv, sb))
	if err := aliceGroup.ApplyTransition(forged); !errors.Is(err, ErrE2EEInvalidTransition) {
		t.Fatalf("non-member forged transition must fail, got %v", err)
	}

	// 2. Tampered signature on a real transition -> fails closed.
	trRevoke, err := aliceGroup.RevokeMember(bob.DeviceID)
	if err != nil {
		t.Fatalf("RevokeMember: %v", err)
	}
	badSig := *trRevoke
	sigRaw, _ := hex.DecodeString(badSig.Signature)
	sigRaw[0] ^= 0xff
	badSig.Signature = hex.EncodeToString(sigRaw)
	if err := bobGroup.ApplyTransition(&badSig); !errors.Is(err, ErrE2EEInvalidTransition) {
		t.Fatalf("tampered transition signature must fail, got %v", err)
	}

	// 3. Wrong PrevHash / skipped epoch fails closed.
	wrongPrev := *trRevoke
	wrongPrev.PrevHash = strings.Repeat("a", 64)
	if err := bobGroup.ApplyTransition(&wrongPrev); !errors.Is(err, ErrE2EEInvalidTransition) {
		t.Fatalf("wrong prev_hash transition must fail, got %v", err)
	}

	// 4. Revoke transition that sneakily includes a wrapped key for the revoked device fails closed!
	sec, _ := randomBytes(32)
	sneakyWrap, _ := wrapEpochSecret("audit-room", bobGroup.Epoch+1, bob.Bundle(), sec)
	sneakyRevoke := &EpochTransition{
		ActorDeviceID:   alice.DeviceID,
		Epoch:           bobGroup.Epoch + 1,
		Kind:            TransitionRevoke,
		PrevHash:        bobGroup.LastHash,
		RevokedDeviceID: bob.DeviceID,
		RoomID:          "audit-room",
		WrappedKeys:     []WrappedEpochKey{sneakyWrap},
	}
	sb2, _ := sneakyRevoke.canonicalBodyBytes()
	sneakyRevoke.Signature = hex.EncodeToString(ed25519.Sign(alice.SignPriv, sb2))
	if err := bobGroup.ApplyTransition(sneakyRevoke); !errors.Is(err, ErrE2EEInvalidTransition) {
		t.Fatalf("revoke transition wrapping key for revoked device must fail closed, got %v", err)
	}
}

func TestOpaqueWireEmptyExact4MiBAndCrossObjectSplice(t *testing.T) {
	alice, _ := NewDeviceIdentity("alice")
	group, err := NewCausalKeyGroup("edge-room", alice)
	if err != nil {
		t.Fatalf("NewCausalKeyGroup: %v", err)
	}

	// 1. Empty 0-byte payload round-trip.
	emptyFrames, err := SealOpaqueStream(group, nil, nil)
	if err != nil || len(emptyFrames) != 1 || !emptyFrames[0].Header.IsFinal() {
		t.Fatalf("SealOpaqueStream empty failed: len=%d err=%v", len(emptyFrames), err)
	}
	emptyOut, err := OpenOpaqueStream(group, emptyFrames)
	if err != nil || len(emptyOut) != 0 {
		t.Fatalf("OpenOpaqueStream empty failed: len=%d err=%v", len(emptyOut), err)
	}

	// 2. Exact 4 MiB single-chunk round-trip.
	exact4MiB := bytes.Repeat([]byte{0xA5}, OpaqueMaxChunkBytes)
	exactFrames, err := SealOpaqueStream(group, exact4MiB, nil)
	if err != nil || len(exactFrames) != 1 || !exactFrames[0].Header.IsFinal() {
		t.Fatalf("SealOpaqueStream exact 4 MiB: len=%d err=%v", len(exactFrames), err)
	}
	wire4MiB, err := exactFrames[0].MarshalBinary()
	if err != nil || len(wire4MiB) != OpaqueMaxWireFrameBytes {
		t.Fatalf("exact 4 MiB wire length: got=%d want=%d err=%v", len(wire4MiB), OpaqueMaxWireFrameBytes, err)
	}
	parsed4MiB, err := UnmarshalOpaqueFrame(wire4MiB)
	if err != nil {
		t.Fatalf("UnmarshalOpaqueFrame exact 4 MiB: %v", err)
	}
	opened4MiB, err := OpenOpaqueStream(group, []OpaqueFrame{parsed4MiB})
	if err != nil || !bytes.Equal(opened4MiB, exact4MiB) {
		t.Fatalf("OpenOpaqueStream exact 4 MiB mismatch: err=%v", err)
	}

	// 3. Cross-object chunk splice rejection: chunk 0 from stream A + chunk 1 from stream B.
	streamA, err := SealOpaqueStream(group, bytes.Repeat([]byte("A"), 2000), &OpaqueSealOptions{ChunkSize: 1000})
	if err != nil || len(streamA) != 2 {
		t.Fatalf("streamA: len=%d err=%v", len(streamA), err)
	}
	streamB, err := SealOpaqueStream(group, bytes.Repeat([]byte("B"), 2000), &OpaqueSealOptions{ChunkSize: 1000})
	if err != nil || len(streamB) != 2 {
		t.Fatalf("streamB: len=%d err=%v", len(streamB), err)
	}
	spliced := []OpaqueFrame{streamA[0], streamB[1]}
	if _, err := OpenOpaqueStream(group, spliced); !errors.Is(err, ErrOpaqueStreamBroken) {
		t.Fatalf("cross-object spliced stream must fail with ErrOpaqueStreamBroken, got %v", err)
	}
}
