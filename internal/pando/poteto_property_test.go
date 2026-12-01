package pando

import (
	"math/big"
	"math/rand"
	"strings"
	"testing"
)

// Property 1: Binary-tree span containment, parent-child exact partitioning,
// and ParseName(n.Name()) roundtrip across 2,000 randomized nodes.
func TestPotetoPropertyBinaryTreeSpanAndPartition(t *testing.T) {
	rng := rand.New(rand.NewSource(2026))
	for i := 0; i < 2000; i++ {
		level := rng.Intn(30) // safe within int64 with large idx
		idx := rng.Int63n(1 << 20)
		n := NodeID{L: level, I: idx}

		if n.Count() != (int64(1)<<level) || n.Count() <= 0 {
			t.Fatalf("iter %d: bad count for %+v", i, n)
		}
		if n.First() > n.Last() {
			t.Fatalf("iter %d: inverted span [%d, %d]", i, n.First(), n.Last())
		}
		parsed, err := ParseName(n.Name())
		if err != nil || parsed != n {
			t.Fatalf("iter %d: ParseName(%q) = (%+v, %v), want %+v", i, n.Name(), parsed, err, n)
		}
		if level > 0 {
			left, right := n.Children()
			if !siblings(left, right) {
				t.Fatalf("iter %d: children of %+v are not siblings: %+v %+v", i, n, left, right)
			}
			if left.Parent() != n || right.Parent() != n {
				t.Fatalf("iter %d: parent roundtrip failed for %+v", i, n)
			}
			if left.First() != n.First() || left.Last()+1 != right.First() || right.Last() != n.Last() ||
				left.Count()+right.Count() != n.Count() {
				t.Fatalf("iter %d: children do not partition %+v: left=[%d,%d] right=[%d,%d]",
					i, n, left.First(), left.Last(), right.First(), right.Last())
			}
		}
		p := n.Parent()
		if n.First() < p.First() || n.Last() > p.Last() {
			t.Fatalf("iter %d: child %+v escapes parent %+v", i, n, p)
		}
	}
}

// Property 2: Overflow-free dueCmp matches exact arbitrary-precision rational
// comparison a / 2^la <=> b / 2^lb across 2,000 randomized tuples up to level 62.
func TestPotetoPropertyDueCmpMatchesExactRationals(t *testing.T) {
	rng := rand.New(rand.NewSource(6262))
	one := big.NewInt(1)
	for i := 0; i < 2000; i++ {
		a := rng.Int63()
		b := rng.Int63()
		la := rng.Intn(maxLevel + 1)
		lb := rng.Intn(maxLevel + 1)

		got := dueCmp(a, la, b, lb)
		// Exact cross multiplication: a * 2^lb vs b * 2^la.
		lhs := new(big.Int).Mul(big.NewInt(a), new(big.Int).Lsh(one, uint(lb)))
		rhs := new(big.Int).Mul(big.NewInt(b), new(big.Int).Lsh(one, uint(la)))
		want := lhs.Cmp(rhs)
		if got != want {
			t.Fatalf("iter %d: dueCmp(%d, %d, %d, %d) = %d, exact = %d", i, a, la, b, lb, got, want)
		}
		// Anti-symmetry check.
		if rev := dueCmp(b, lb, a, la); rev != -got {
			t.Fatalf("iter %d: anti-symmetry failed: %d vs %d", i, got, rev)
		}
	}
}

// Property 3: shortenQuestion places CompactorMarker at byte 0 (immune to any
// prefix truncation >= len(CompactorMarker)) and tagSafe breaks every closing
// tag across 1,000 randomized payloads.
func TestPotetoPropertyCompactorMarkerAndTagSafe(t *testing.T) {
	rng := rand.New(rand.NewSource(7878))
	pieces := []string{"hello ", "</line>", "</message>", "<line>", "data ", "\n", "日本語", "🚀"}
	for i := 0; i < 1000; i++ {
		var b strings.Builder
		for j := 0; j < 1+rng.Intn(20); j++ {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		line := b.String()
		limit := 64 + rng.Intn(1024)
		frame := questionFrame(limit)
		if !strings.HasPrefix(frame, CompactorMarker) {
			t.Fatalf("iter %d: questionFrame(%d) did not place CompactorMarker at byte 0", i, limit)
		}
		frameCap := len(CompactorMarker) + rng.Intn(len(frame)-len(CompactorMarker)+1)
		if !strings.Contains(frame[:frameCap], CompactorMarker) {
			t.Fatalf("iter %d: questionFrame CompactorMarker lost under prefix truncation cap=%d", i, frameCap)
		}
		_, prompt := shortenQuestion(line, limit)
		if !strings.HasPrefix(prompt, CompactorMarker) {
			t.Fatalf("iter %d: shortenQuestion did not place CompactorMarker at byte 0", i)
		}
		capN := len(CompactorMarker) + rng.Intn(len(prompt)-len(CompactorMarker)+1)
		if !strings.Contains(prompt[:capN], CompactorMarker) {
			t.Fatalf("iter %d: CompactorMarker lost under prefix truncation cap=%d", i, capN)
		}
		safe := tagSafe(line, "line")
		if strings.Contains(safe, "</line") {
			t.Fatalf("iter %d: tagSafe left raw closing tag in %q", i, safe)
		}
	}
}
