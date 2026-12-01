package lexical

import (
	"encoding/hex"
	"math"
	"reflect"
	"testing"
)

// RFC 7693 appendix A: BLAKE2b-512("abc").
func TestBlake2bRFCVector(t *testing.T) {
	want := "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d1" +
		"7d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"
	if got := hex.EncodeToString(blake2b([]byte("abc"), 64)); got != want {
		t.Fatalf("got %s", got)
	}
}

func TestBlake2bShortDigestDeterministic(t *testing.T) {
	// Empty input 8-byte BLAKE2b digest (RFC 7693 parameter block with digest_len=8).
	a := hex.EncodeToString(blake2b([]byte(""), 8))
	b := hex.EncodeToString(blake2b([]byte(""), 8))
	if a != b || len(a) != 16 {
		t.Fatalf("expected deterministic 16-hex digest, got %q / %q", a, b)
	}
	if Hash("sqlite") == Hash("postgres") {
		t.Fatalf("unexpected hash collision for distinct tokens")
	}
}

func TestTokensAndEncode(t *testing.T) {
	got := Tokens("The SQLite_WAL index is for reversible memory!")
	want := []string{"sqlite_wal", "index", "reversible", "memory"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tokens = %q, want %q", got, want)
	}

	v1 := Encode("reversible memory binary summary tree")
	v2 := Encode("binary summary tree reversible memory")
	v3 := Encode("completely unrelated banana spaceship")

	if len(v1) != Dim {
		t.Fatalf("len(v1) = %d, want %d", len(v1), Dim)
	}
	dot := func(a, b []float64) float64 {
		var s float64
		for i := range a {
			s += a[i] * b[i]
		}
		return s
	}
	if sim := dot(v1, v2); math.Abs(sim-1.0) > 1e-9 {
		t.Fatalf("identical bag-of-words similarity = %v, want 1.0", sim)
	}
	if sim := dot(v1, v3); math.Abs(sim) > 0.25 {
		t.Fatalf("unrelated similarity = %v, expected low", sim)
	}
}
